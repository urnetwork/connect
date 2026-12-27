package connect

// net_extender_borrow_manifest.go — the manifest a bundled borrow list carries
// (EXTENDER-UPDATE2 §3.1): the list version, when it was measured, for how long
// that holds, how often an extender verifies the names again, and the versions
// that select each staged or retiring name.
//
// The manifest is the first line of the list's own resource, behind a prefix
// that starts with `#`. A list and its manifest so cannot come from two
// releases, and the plain list decoder reads the line as a comment, so a build
// that predates the manifest reads the same names. The resource is part of the
// build, whose signature is what vouches for it; the mask is packaging.
//
// A list is measured only with a manifest this build understands and at least
// one measurement from an extender's own place, since what a central place
// reaches says little about an extender elsewhere. Anything else -- no manifest,
// a later format, a value that makes no sense -- keeps the names and is
// unmeasured (ExtenderBorrowList.Measured): the first phase can use it, and no
// client claims the capability of the second from it.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"
)

const (
	extenderBorrowManifestPrefix = "#ur-borrow-manifest "
	extenderBorrowManifestFormat = 1
	// The longest manifest line that is read.
	extenderBorrowManifestMaxByteCount = 64 * 1024
	// The largest list version, and the most versions a list is compatible with
	// each way. An extender walks the versions between them (coveredVersions).
	extenderBorrowManifestMaxVersion         = 1000 * 1000
	extenderBorrowManifestMaxCompatibleCount = 100
)

// The list versions whose clients select a name (ExtenderBorrowName).
type extenderBorrowManifestWindow struct {
	From  int `json:"from,omitempty"`
	Until int `json:"until,omitempty"`
}

type extenderBorrowManifest struct {
	Format            int       `json:"format"`
	Version           int       `json:"version"`
	MeasuredAt        time.Time `json:"measured_at"`
	MaxAgeSeconds     int64     `json:"max_age_seconds"`
	RevalidateSeconds int64     `json:"revalidate_seconds,omitempty"`
	CompatibleBack    int       `json:"compatible_back,omitempty"`
	CompatibleForward int       `json:"compatible_forward,omitempty"`
	RelayVantages     int       `json:"relay_vantages"`
	// the names that are not selectable in every version
	Windows map[string]extenderBorrowManifestWindow `json:"windows,omitempty"`
}

// Whether the manifest describes a list of these names.
func (self *extenderBorrowManifest) validate(names []string) error {
	switch {
	case self.Format != extenderBorrowManifestFormat:
		return fmt.Errorf("borrow manifest format %d is not %d", self.Format, extenderBorrowManifestFormat)
	case len(names) == 0:
		return errors.New("the borrow manifest's list has no name")
	case self.Version <= 0 || extenderBorrowManifestMaxVersion < self.Version:
		return errors.New("the borrow manifest has no usable list version")
	case self.MeasuredAt.IsZero():
		return errors.New("the borrow manifest has no measurement time")
	case self.MaxAgeSeconds <= 0 || int64(100*365*24*time.Hour/time.Second) < self.MaxAgeSeconds:
		return errors.New("the borrow manifest has no usable maximum measurement age")
	case self.RevalidateSeconds < 0 || self.MaxAgeSeconds < self.RevalidateSeconds:
		return errors.New("the borrow manifest's revalidation interval is outside its maximum age")
	case self.CompatibleBack < 0 || self.CompatibleForward < 0 || self.RelayVantages < 0:
		return errors.New("the borrow manifest has a negative count")
	case extenderBorrowManifestMaxCompatibleCount < self.CompatibleBack || extenderBorrowManifestMaxCompatibleCount < self.CompatibleForward:
		return errors.New("the borrow manifest is compatible with too many versions")
	}
	for name, window := range self.Windows {
		if !slices.Contains(names, name) {
			return errors.New("the borrow manifest has a window for a name outside the list")
		}
		if window.From < 0 || window.Until < 0 || (0 < window.Until && window.Until <= window.From) {
			return errors.New("the borrow manifest has a window that never opens")
		}
	}
	return nil
}

// The list of these names under a manifest, unmeasured with a nil one.
func newExtenderBorrowList(countryCode string, names []string, manifest *extenderBorrowManifest) *ExtenderBorrowList {
	borrowList := unversionedExtenderBorrowList(countryCode, names)
	if manifest == nil || manifest.RelayVantages == 0 {
		return borrowList
	}
	borrowList.Version = manifest.Version
	borrowList.Measured = true
	borrowList.MeasuredAt = manifest.MeasuredAt
	borrowList.MaxMeasurementAge = time.Duration(manifest.MaxAgeSeconds) * time.Second
	borrowList.RevalidationInterval = time.Duration(manifest.RevalidateSeconds) * time.Second
	borrowList.CompatibleVersionsBack = manifest.CompatibleBack
	borrowList.CompatibleVersionsForward = manifest.CompatibleForward
	for i := range borrowList.Names {
		window := manifest.Windows[borrowList.Names[i].Name]
		borrowList.Names[i].SelectableFromVersion = window.From
		borrowList.Names[i].SelectableUntilVersion = window.Until
	}
	return borrowList
}

// The names of the list resource at resourcePath and its manifest: no names when
// it is missing or damaged, and a nil manifest without a usable one.
func readExtenderBorrowResource(resources fs.FS, resourcePath string) ([]string, *extenderBorrowManifest) {
	names := []string{}
	if nameList, err := decodeSpoofDomainListFile(resources, resourcePath); err == nil {
		names = nameList.domains()
	}
	return names, readExtenderBorrowManifestFile(resources, resourcePath, names)
}

// The manifest of the list resource at resourcePath, whose names are names. Nil
// when it has none that this build understands.
func readExtenderBorrowManifestFile(resources fs.FS, resourcePath string, names []string) *extenderBorrowManifest {
	resource, err := fs.ReadFile(resources, resourcePath)
	if err != nil || len(resource) < extenderSpoofMaskByteCount {
		return nil
	}
	reader := &spoofResourceReader{
		resource:          bytes.NewReader(resource),
		resourceByteCount: int64(len(resource)),
	}
	copy(reader.mask[:], resource)
	reader.reset()
	gzipReader, err := gzip.NewReader(reader)
	if err != nil {
		return nil
	}
	defer gzipReader.Close()
	plainReader := bufio.NewReader(gzipReader)
	if prefix, _ := plainReader.Peek(len(extenderBorrowManifestPrefix)); string(prefix) != extenderBorrowManifestPrefix {
		return nil
	}
	line := []byte{}
	for {
		part, err := plainReader.ReadSlice('\n')
		if extenderBorrowManifestMaxByteCount < len(line)+len(part) {
			return nil
		}
		line = append(line, part...)
		if err == nil {
			break
		}
		if err != bufio.ErrBufferFull {
			return nil
		}
	}
	manifest := &extenderBorrowManifest{}
	if err := json.Unmarshal(line[len(extenderBorrowManifestPrefix):], manifest); err != nil {
		return nil
	}
	if err := manifest.validate(names); err != nil {
		return nil
	}
	return manifest
}

// EncodeExtenderBorrowListResource builds the resource of a measured list
// (BorrowResourcePath): its manifest, then its names. relayVantageCount is from
// how many extenders' own places the names were measured; with zero the list
// is bundled unmeasured. An error means the loader would not read the list back
// as it is given.
func EncodeExtenderBorrowListResource(borrowList *ExtenderBorrowList, relayVantageCount int) ([]byte, error) {
	names := []string{}
	manifest := &extenderBorrowManifest{
		Format:            extenderBorrowManifestFormat,
		Version:           borrowList.Version,
		MeasuredAt:        borrowList.MeasuredAt.UTC(),
		MaxAgeSeconds:     int64(borrowList.MaxMeasurementAge / time.Second),
		RevalidateSeconds: int64(borrowList.RevalidationInterval / time.Second),
		CompatibleBack:    borrowList.CompatibleVersionsBack,
		CompatibleForward: borrowList.CompatibleVersionsForward,
		RelayVantages:     relayVantageCount,
		Windows:           map[string]extenderBorrowManifestWindow{},
	}
	for _, borrowName := range borrowList.Names {
		name := normalizeExtenderBorrowName(borrowName.Name)
		if name == "" || strings.ContainsAny(name, "#/: \t\r\n") {
			return nil, fmt.Errorf("%q is not a borrow name", borrowName.Name)
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("%q is in the borrow list twice", name)
		}
		names = append(names, name)
		if borrowName.SelectableFromVersion != 0 || borrowName.SelectableUntilVersion != 0 {
			manifest.Windows[name] = extenderBorrowManifestWindow{
				From:  borrowName.SelectableFromVersion,
				Until: borrowName.SelectableUntilVersion,
			}
		}
	}
	if 0 < relayVantageCount && !borrowList.Measured {
		return nil, errors.New("the borrow list is not measured")
	}
	if time.Now().Before(borrowList.MeasuredAt) {
		return nil, errors.New("the borrow list was measured in the future")
	}
	if err := manifest.validate(names); err != nil {
		return nil, err
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	if extenderBorrowManifestMaxByteCount < len(extenderBorrowManifestPrefix)+len(manifestBytes)+1 {
		return nil, errors.New("the borrow manifest is too long")
	}
	return EncodeSpoofDomainsResource(append([]string{extenderBorrowManifestPrefix + string(manifestBytes)}, names...))
}

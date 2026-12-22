package connect

// Network updates of the blocker's data set (connect issue 80, "update new
// lists from the network"). The block-list release, which the owner runs by
// hand, publishes a newly generated data set as one signed file. While a
// blocker is enabled, its updater checks
// for a newer file about once a day, verifies it against a key compiled into
// connect, caches it in the app's storage directory and swaps it in. The
// embedded data set (ip_blocker_block.go) stays the fallback. The design, the
// publish channel and the key steps are in blocker/README.md.
//
// The file, format v1. Integers are big endian.
//
//	magic          8   "URBLKUP1"
//	version        8   the generation time, unix seconds
//	pepper         32
//	host count     4
//	v4 range count 4
//	v6 range count 4
//	host buckets   257 * 4, as blockerBlockedHostBuckets
//	host tails     host count * 5, as blockerBlockedHostData
//	v4 ranges      v4 range count * 8, as blockerBlockedPrefixData
//	v6 ranges      v6 range count * 32, as blockerBlockedPrefix6Data
//	signature      64  Ed25519 over every byte before it
//
// Every device fetches the same whole file, so a check names no host and the
// server learns nothing about what a device looks up.
//
// With no production key compiled in (blockerUpdatePublicKeyHex empty),
// DefaultBlockerUpdateSettings trusts no key and NewBlockerUpdater returns
// nil: nothing is fetched or read.

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

// The public half of the production signing key: the 32 byte Ed25519 public
// key as 64 hex characters (blocker/README.md, "Signing key"). The value is
// public; the private half stays with the block-list release.
const blockerUpdatePublicKeyHex = "33eac5c3d7e9f81b2f46e2e9015fa1f12e0fdcd2ba32938ef3ebbb0954d95b3f"

const blockerUpdateMagic = "URBLKUP1"

// magic, version, pepper and the three counts
const blockerUpdateHeaderLen = len(blockerUpdateMagic) + 8 + blockerPepperLen + 3*4

// the cached copy of the newest verified file, in the storage directory
const blockerUpdateCacheFileName = "blocker_update.bin"

// the time of the next check, unix seconds, in the storage directory
const blockerUpdateCheckFileName = "blocker_update_check"

var (
	errBlockerUpdateTooLarge  = errors.New("blocker update is over the size limit")
	errBlockerUpdateMalformed = errors.New("blocker update is malformed")
	errBlockerUpdateSignature = errors.New("blocker update signature does not verify under a trusted key")
)

// The keys a blocker update must verify under: the production key compiled
// into connect, or none until it is set. A malformed constant trusts nothing
// (TestBlockerUpdatePublicKeyHex fails it).
func BlockerUpdatePublicKeys() []ed25519.PublicKey {
	return parseBlockerUpdatePublicKeys(blockerUpdatePublicKeyHex)
}

func parseBlockerUpdatePublicKeys(publicKeyHex string) []ed25519.PublicKey {
	if publicKeyHex == "" {
		return nil
	}
	raw, err := hex.DecodeString(publicKeyHex)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil
	}
	return []ed25519.PublicKey{ed25519.PublicKey(raw)}
}

// One generated data set in its packed form, as the generator
// (blocker/main.go) writes it into ip_blocker_block.go.
type BlockerUpdateTables struct {
	// the generation time, unix seconds
	Version     int64
	Pepper      string
	HostBuckets string
	HostData    string
	PrefixData  string
	Prefix6Data string
}

// The update file without its signature.
// The tables must be valid and ordered, as the generator emits them.
func EncodeBlockerUpdatePayload(tables *BlockerUpdateTables) ([]byte, error) {
	if tables.Version <= 0 {
		return nil, fmt.Errorf("%w: the version must be a generation time", errBlockerUpdateMalformed)
	}
	if len(tables.HostData)%blockerHostTailLen != 0 || len(tables.PrefixData)%8 != 0 || len(tables.Prefix6Data)%32 != 0 {
		return nil, fmt.Errorf("%w: a table length is not a whole number of records", errBlockerUpdateMalformed)
	}
	checked, err := newBlockerTables(
		tables.Version,
		tables.Pepper,
		tables.HostData, len(tables.HostData)/blockerHostTailLen,
		tables.HostBuckets,
		tables.PrefixData, len(tables.PrefixData)/8,
		tables.Prefix6Data, len(tables.Prefix6Data)/32,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBlockerUpdateMalformed, err)
	}
	if err := checkBlockerTablesOrder(checked); err != nil {
		return nil, fmt.Errorf("%w: %w", errBlockerUpdateMalformed, err)
	}
	payload := make([]byte, 0, blockerUpdateHeaderLen+len(tables.HostBuckets)+len(tables.HostData)+len(tables.PrefixData)+len(tables.Prefix6Data)+ed25519.SignatureSize)
	payload = append(payload, blockerUpdateMagic...)
	payload = binary.BigEndian.AppendUint64(payload, uint64(tables.Version))
	payload = append(payload, tables.Pepper...)
	payload = binary.BigEndian.AppendUint32(payload, uint32(checked.hostCount))
	payload = binary.BigEndian.AppendUint32(payload, uint32(checked.prefixCount))
	payload = binary.BigEndian.AppendUint32(payload, uint32(checked.prefix6Count))
	payload = append(payload, tables.HostBuckets...)
	payload = append(payload, tables.HostData...)
	payload = append(payload, tables.PrefixData...)
	payload = append(payload, tables.Prefix6Data...)
	return payload, nil
}

// The signed update file: the payload followed by its Ed25519 signature. A
// payload that does not decode is never signed.
func SignBlockerUpdate(payload []byte, privateKey ed25519.PrivateKey) ([]byte, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("blocker update signing key is not an Ed25519 private key")
	}
	// decoded in place: the tables are dropped before this returns, so the
	// caller's slice is only read
	if _, err := decodeBlockerUpdatePayload(payload, true); err != nil {
		return nil, err
	}
	signature := ed25519.Sign(privateKey, payload)
	// one buffer of exactly the file, with no spare capacity for an owner to
	// keep alive
	signed := make([]byte, 0, len(payload)+len(signature))
	signed = append(signed, payload...)
	return append(signed, signature...), nil
}

// The data set of one verified update file.
type BlockerUpdate struct {
	tables *blockerTables
}

// The update's generation time, unix seconds.
func (self *BlockerUpdate) Version() int64 {
	return self.tables.version
}

// Verifies a signed update file and decodes its data set. It refuses a file
// over maxBytes before reading it, a signature that verifies under none of the
// keys, and any structural fault: the counts must account for every byte, the
// bucket index must be valid, and records must be in the order the lookups
// search them. The data set is a copy, so the caller keeps data and may change
// it afterwards.
func ParseBlockerUpdate(data []byte, publicKeys []ed25519.PublicKey, maxBytes int) (*BlockerUpdate, error) {
	return parseBlockerUpdate(data, publicKeys, maxBytes, false, 0)
}

// ParseBlockerUpdate that takes data when takeData is set: the data set then
// slices data in place, without a copy, and nothing may write data again. A
// verified data with more than maxSpareByteCount bytes of capacity past its
// length is copied once to its length first, so the data set does not keep
// that capacity alive.
func parseBlockerUpdate(
	data []byte,
	publicKeys []ed25519.PublicKey,
	maxBytes int,
	takeData bool,
	maxSpareByteCount int,
) (*BlockerUpdate, error) {
	if maxBytes < len(data) {
		return nil, errBlockerUpdateTooLarge
	}
	if len(data) < blockerUpdateHeaderLen+blockerHostBucketBytes+ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: %d bytes is too short", errBlockerUpdateMalformed, len(data))
	}
	if string(data[:len(blockerUpdateMagic)]) != blockerUpdateMagic {
		return nil, fmt.Errorf("%w: not a format v1 blocker update", errBlockerUpdateMalformed)
	}
	payload := data[:len(data)-ed25519.SignatureSize]
	signature := data[len(data)-ed25519.SignatureSize:]
	verified := false
	for _, publicKey := range publicKeys {
		if len(publicKey) == ed25519.PublicKeySize && ed25519.Verify(publicKey, payload, signature) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, errBlockerUpdateSignature
	}
	if takeData && max(0, maxSpareByteCount) < cap(data)-len(data) {
		data = slices.Clone(data)
		payload = data[:len(payload)]
	}
	tables, err := decodeBlockerUpdatePayload(payload, takeData)
	if err != nil {
		return nil, err
	}
	if takeData {
		// the strings keep the whole backing array alive, the signature and
		// any spare capacity included
		tables.heldByteCount = int64(cap(data))
	} else {
		tables.heldByteCount = int64(len(payload))
	}
	return &BlockerUpdate{tables: tables}, nil
}

// Decodes the data set of an unsigned payload. Without inPlace the tables
// slice one string copy of payload. With inPlace they slice payload itself,
// and nothing may write payload while the tables are in use.
func decodeBlockerUpdatePayload(payload []byte, inPlace bool) (*blockerTables, error) {
	if len(payload) < blockerUpdateHeaderLen+blockerHostBucketBytes {
		return nil, fmt.Errorf("%w: %d bytes is too short", errBlockerUpdateMalformed, len(payload))
	}
	if string(payload[:len(blockerUpdateMagic)]) != blockerUpdateMagic {
		return nil, fmt.Errorf("%w: not a format v1 blocker update", errBlockerUpdateMalformed)
	}
	o := len(blockerUpdateMagic)
	version := binary.BigEndian.Uint64(payload[o:])
	o += 8
	if version == 0 || uint64(1<<63-1) < version {
		return nil, fmt.Errorf("%w: the version must be a generation time", errBlockerUpdateMalformed)
	}
	pepperOffset := o
	o += blockerPepperLen
	hostCount := int64(binary.BigEndian.Uint32(payload[o:]))
	prefixCount := int64(binary.BigEndian.Uint32(payload[o+4:]))
	prefix6Count := int64(binary.BigEndian.Uint32(payload[o+8:]))
	o += 12
	wantLen := int64(blockerUpdateHeaderLen+blockerHostBucketBytes) +
		hostCount*blockerHostTailLen + prefixCount*8 + prefix6Count*32
	if int64(len(payload)) != wantLen {
		return nil, fmt.Errorf("%w: the counts need %d bytes, the payload has %d", errBlockerUpdateMalformed, wantLen, len(payload))
	}

	var s string
	if inPlace {
		s = unsafe.String(unsafe.SliceData(payload), len(payload))
	} else {
		s = string(payload)
	}
	bucketsOffset := o
	hostOffset := bucketsOffset + blockerHostBucketBytes
	prefixOffset := hostOffset + int(hostCount)*blockerHostTailLen
	prefix6Offset := prefixOffset + int(prefixCount)*8
	tables, err := newBlockerTables(
		int64(version),
		s[pepperOffset:pepperOffset+blockerPepperLen],
		s[hostOffset:prefixOffset], int(hostCount),
		s[bucketsOffset:hostOffset],
		s[prefixOffset:prefix6Offset], int(prefixCount),
		s[prefix6Offset:], int(prefix6Count),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBlockerUpdateMalformed, err)
	}
	if err := checkBlockerTablesOrder(tables); err != nil {
		return nil, fmt.Errorf("%w: %w", errBlockerUpdateMalformed, err)
	}
	return tables, nil
}

// Fetches the published update file. currentVersion is the version the blocker
// holds, so the server can answer 304 when it has nothing newer. An
// `HttpStatusError` of 404 (nothing published) or 304 is a completed check,
// not a failure.
//
// The returned bytes become the updater's: an applied data set slices them in
// place for as long as the blocker holds it, so the function must return a
// slice that nothing writes afterwards, such as a fresh response body (the
// sdk's api transport reads each body into a new slice).
type BlockerUpdateFetchFunction func(ctx context.Context, currentVersion int64) ([]byte, error)

type BlockerUpdateSettings struct {
	// The keys an update must verify under. The default is the production key
	// compiled into connect; empty disables updates (NewBlockerUpdater returns
	// nil), which is the state until that key is committed.
	PublicKeys []ed25519.PublicKey
	// The time from one completed check to the next: daily, as the owner
	// decided (2026-11-28). Non-positive disables updates.
	CheckInterval time.Duration
	// Each check is put off by a uniform random time up to this, so devices
	// spread their checks over the day. Non-positive adds none.
	CheckJitter time.Duration
	// A device with no check scheduled, or one overdue, checks after a uniform
	// random time up to this, so devices that start together do not fetch
	// together. Non-positive checks at once.
	StartJitter time.Duration
	// The first retry after a failed check waits this, doubling with each
	// further failure up to CheckInterval. Non-positive retries at
	// CheckInterval.
	RetryTimeout time.Duration
	// The bound of one fetch.
	FetchTimeout time.Duration
	// The largest file accepted, downloaded or cached: about twice the 1 MiB
	// budget of the embedded tables (blocker/main.go -max-bytes). It is the
	// same on every platform and not scaled by the memory budget: a phone
	// must accept every file the release can publish, and the applied file
	// is counted (BlockerUpdater.HeldByteCount).
	MaxFileBytes int
	// A fetched or read file whose buffer has more than this many bytes of
	// capacity past its length is copied once to its length before the data
	// set slices it, so an applied update does not keep the spare capacity
	// alive while the blocker holds it. A body read to a Content-Length, or a
	// cache read sized from the file, has none. Non-positive copies any file
	// with spare capacity.
	MaxSpareByteCount int
	// A file whose version is further than this past the device's clock is
	// refused, so one stamped by a wrong clock cannot become a floor that
	// refuses every later update.
	MaxFutureSkew time.Duration
	// nil logs to `DefaultLogger()`
	Log Logger
}

func DefaultBlockerUpdateSettings() *BlockerUpdateSettings {
	return &BlockerUpdateSettings{
		PublicKeys:    BlockerUpdatePublicKeys(),
		CheckInterval: 24 * time.Hour,
		CheckJitter:   4 * time.Hour,
		StartJitter:   15 * time.Minute,
		RetryTimeout:  1 * time.Hour,
		FetchTimeout:  2 * time.Minute,
		MaxFileBytes:  2 * 1024 * 1024,
		// a few pages: past the rounding of one large allocation, and small
		// beside a file of the embedded data set's 0.9 MB
		MaxSpareByteCount: 64 * 1024,
		MaxFutureSkew:     48 * time.Hour,
	}
}

// Keeps an enabled blocker's data set current from the network.
//
// It follows the blocker's own enabled state, whoever sets it. While the
// blocker is disabled it fetches nothing, reads nothing, and the blocker
// holds only its embedded data set. On enable it applies the cached file if
// that verifies and is newer than the embedded data set, then checks on its
// schedule: about daily, with jitter, the next check time kept in the storage
// directory so restarts do not add checks. A check fetches the file, verifies
// it, refuses any version not newer than the one the blocker holds (no
// rollback), writes the cache, and only then swaps the data set in. On any
// error the blocker keeps its current data set; a 404 is quiet.
//
// Memory: the cache is read into one buffer sized from the file, and the
// fetched body is the updater's (BlockerUpdateFetchFunction). An applied data
// set slices that one buffer in place, which the cache write reads as it is,
// so an update holds one copy of its file. HeldByteCount reports it for the
// owner's memory accounting.
//
// One updater per blocker. Its state is owned by its run goroutine;
// HeldByteCount is safe for concurrent use.
type BlockerUpdater struct {
	ctx    context.Context
	cancel context.CancelFunc

	blocker    *dataBlocker
	fetch      BlockerUpdateFetchFunction
	storageDir string
	settings   *BlockerUpdateSettings
	log        Logger

	// the data set the blocker had at construction, the embedded one: the
	// version floor, and what a disabled blocker holds
	baseTables *blockerTables

	now          func() time.Time
	randDuration func(limit time.Duration) time.Duration
	// test barriers: run after each check with its result, and before each
	// wait with the enabled state the wait is for
	checked func(err error)
	waiting func(enabled bool)

	done chan struct{}

	// the blocker holds a data set this updater applied
	applied bool
	// the cache and the schedule were read since the last enable
	loaded        bool
	nextCheckTime time.Time
	failures      int
}

// Starts updating the blocker from the network while it is enabled. It returns
// nil, and nothing runs, when updates cannot: the settings trust no key (the
// production key is not committed yet), checks are disabled, there is no
// storage directory, or the blocker is not one of `NewBlockerWithDefaults`.
// The updater stops when ctx ends or on Close.
func NewBlockerUpdater(
	ctx context.Context,
	blocker Blocker,
	fetch BlockerUpdateFetchFunction,
	storageDir string,
	settings *BlockerUpdateSettings,
) *BlockerUpdater {
	updater := newBlockerUpdaterWithoutRun(ctx, blocker, fetch, storageDir, settings)
	if updater != nil {
		go HandleError(updater.run, updater.cancel)
	}
	return updater
}

func newBlockerUpdaterWithoutRun(
	ctx context.Context,
	blocker Blocker,
	fetch BlockerUpdateFetchFunction,
	storageDir string,
	settings *BlockerUpdateSettings,
) *BlockerUpdater {
	if settings == nil || len(settings.PublicKeys) == 0 || settings.CheckInterval <= 0 || storageDir == "" || fetch == nil {
		return nil
	}
	dataBlocker, ok := blocker.(*dataBlocker)
	if !ok || dataBlocker == nil {
		return nil
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	return &BlockerUpdater{
		ctx:        cancelCtx,
		cancel:     cancel,
		blocker:    dataBlocker,
		fetch:      fetch,
		storageDir: storageDir,
		settings:   settings,
		log:        loggerOrDefault(settings.Log),
		baseTables: dataBlocker.tables.Load(),
		now:        time.Now,
		randDuration: func(limit time.Duration) time.Duration {
			if limit <= 0 {
				return 0
			}
			return time.Duration(mathrand.Int64N(int64(limit)))
		},
		done: make(chan struct{}),
	}
}

// Stops the updater. The blocker keeps the data set it holds.
func (self *BlockerUpdater) Close() {
	if self == nil {
		return
	}
	self.cancel()
}

// Closes when the updater has stopped.
func (self *BlockerUpdater) Done() <-chan struct{} {
	return self.done
}

// Puts the blocker back to its embedded data set once the updater has
// stopped, so that a blocker no one reads any more holds no downloaded file.
// For an owner that closes for good: Close alone leaves the blocker the data
// set it holds, which it would keep for as long as anything references the
// owner. The blocker's enabled state and the cached file stay. Waits for Done,
// so it is called after Close or the end of ctx, and by one caller.
func (self *BlockerUpdater) ReleaseUpdate() {
	if self == nil {
		return
	}
	<-self.done
	// the run goroutine, which owned this state, has ended
	self.release()
}

// The heap bytes of the data set the blocker holds: an applied update's file,
// or 0 while the blocker holds its embedded data set, which is read-only data
// of the binary. It is 0 again once a disable or ReleaseUpdate releases the
// update.
func (self *BlockerUpdater) HeldByteCount() ByteCount {
	if self == nil {
		return 0
	}
	return ByteCount(self.blocker.tables.Load().heldByteCount)
}

func (self *BlockerUpdater) run() {
	defer close(self.done)
	for {
		enabled, enabledUpdate := self.blocker.enabledValue.Get()
		if !enabled {
			self.release()
			if self.waiting != nil {
				self.waiting(false)
			}
			select {
			case <-self.ctx.Done():
				return
			case <-enabledUpdate:
			}
			continue
		}
		if !self.loaded {
			self.loaded = true
			self.loadCache()
			self.nextCheckTime = self.loadNextCheckTime()
		}
		if wait := self.nextCheckTime.Sub(self.now()); 0 < wait {
			if self.waiting != nil {
				self.waiting(true)
			}
			select {
			case <-self.ctx.Done():
				return
			case <-enabledUpdate:
				continue
			case <-time.After(wait):
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case <-enabledUpdate:
			// toggled while the check came due: decide again
			continue
		default:
		}
		err := self.check()
		self.scheduleNextCheck(err)
		if self.checked != nil {
			self.checked(err)
		}
	}
}

// Drops an applied update when the blocker is disabled, or no one reads it any
// more (ReleaseUpdate), so it holds no downloaded data. The cache stays for the
// next enable.
func (self *BlockerUpdater) release() {
	if self.applied {
		self.blocker.tables.Store(self.baseTables)
		self.applied = false
	}
	self.loaded = false
}

// The newest version the blocker holds or embeds. An update must be newer.
func (self *BlockerUpdater) floorVersion() int64 {
	return max(self.baseTables.version, self.blocker.version())
}

// Verifies and decodes a file the updater owns, a cache read or a fetched
// body, which the data set then slices in place.
func (self *BlockerUpdater) parse(data []byte) (*BlockerUpdate, error) {
	return parseBlockerUpdate(data, self.settings.PublicKeys, self.settings.MaxFileBytes, true, self.settings.MaxSpareByteCount)
}

// Refuses an update that is not newer than the floor (rollback) or that is
// stamped too far past this device's clock.
func (self *BlockerUpdater) acceptable(update *BlockerUpdate, floor int64) error {
	if update.Version() <= floor {
		return fmt.Errorf("blocker update version %d is not newer than %d", update.Version(), floor)
	}
	if limit := self.now().Add(self.settings.MaxFutureSkew).Unix(); limit < update.Version() {
		return fmt.Errorf("blocker update version %d is past this clock's limit %d", update.Version(), limit)
	}
	return nil
}

// Applies the cached file when it verifies and is newer than the data set the
// blocker holds. A cached file that does not verify, is over the size limit,
// or is not newer than the embedded data set (an app update brought newer
// data) is removed, and the embedded data set stays.
func (self *BlockerUpdater) loadCache() {
	path := filepath.Join(self.storageDir, blockerUpdateCacheFileName)
	var update *BlockerUpdate
	data, err := readFileWithLimit(path, self.settings.MaxFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil && !errors.Is(err, errBlockerUpdateTooLarge) {
		// unreadable now, which may pass: keep the file for the next enable
		self.log.Infof("[blocker]cached update unreadable = %s\n", err)
		return
	}
	if err == nil {
		update, err = self.parse(data)
	}
	if err != nil {
		self.log.Infof("[blocker]cached update dropped = %s\n", err)
	} else if err = self.acceptable(update, self.baseTables.version); err != nil {
		// after an app update brings newer data this is expected
		if self.log.V(1).Enabled() {
			self.log.Infof("[blocker]cached update dropped = %s\n", err)
		}
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			self.log.Infof("[blocker]cached update remove = %s\n", removeErr)
		}
		return
	}
	if update.Version() <= self.blocker.version() {
		return
	}
	self.blocker.tables.Store(update.tables)
	self.applied = true
	if self.log.V(1).Enabled() {
		self.log.Infof("[blocker]applied cached update version %d\n", update.Version())
	}
}

// Fetches, verifies, caches and then swaps in one update. A nil error is a
// completed check, with or without a newer data set.
func (self *BlockerUpdater) check() error {
	floor := self.floorVersion()
	fetchCtx, fetchCancel := context.WithTimeout(self.ctx, self.settings.FetchTimeout)
	defer fetchCancel()
	data, err := self.fetch(fetchCtx, floor)
	if err != nil {
		var statusErr *HttpStatusError
		if errors.As(err, &statusErr) {
			switch statusErr.StatusCode {
			case http.StatusNotFound, http.StatusNotModified:
				// nothing is published, or nothing newer than the floor
				if self.log.V(2).Enabled() {
					self.log.Infof("[blocker]no newer update (%d)\n", statusErr.StatusCode)
				}
				return nil
			}
		}
		return fmt.Errorf("blocker update fetch: %w", err)
	}
	update, err := self.parse(data)
	if err != nil {
		return err
	}
	if update.Version() <= floor {
		// an older copy is refused (no rollback), and an equal one is what
		// the blocker already holds; neither is a failure to retry
		if self.log.V(1).Enabled() {
			self.log.Infof("[blocker]kept version %d over the served version %d\n", floor, update.Version())
		}
		return nil
	}
	if err := self.acceptable(update, floor); err != nil {
		return err
	}
	if err := writeFileAtomic(self.storageDir, blockerUpdateCacheFileName, data); err != nil {
		return fmt.Errorf("blocker update cache: %w", err)
	}
	self.blocker.tables.Store(update.tables)
	self.applied = true
	if self.log.V(1).Enabled() {
		self.log.Infof("[blocker]applied update version %d\n", update.Version())
	}
	return nil
}

// Reads the scheduled check. With none scheduled, or one overdue, the check
// comes after the start jitter. A time past the furthest schedule (the clock
// was set back) is brought in to it.
func (self *BlockerUpdater) loadNextCheckTime() time.Time {
	now := self.now()
	startTime := now.Add(self.randDuration(self.settings.StartJitter))
	data, err := readFileWithLimit(filepath.Join(self.storageDir, blockerUpdateCheckFileName), 64)
	if err != nil {
		return startTime
	}
	unixTime, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return startTime
	}
	nextCheckTime := time.Unix(unixTime, 0)
	if !nextCheckTime.After(now) {
		return startTime
	}
	if latest := now.Add(self.settings.CheckInterval + max(0, self.settings.CheckJitter)); latest.Before(nextCheckTime) {
		return latest
	}
	return nextCheckTime
}

// Schedules and keeps the next check: a completed check waits the interval
// plus jitter, and a failed one backs off from the retry timeout.
func (self *BlockerUpdater) scheduleNextCheck(err error) {
	now := self.now()
	if err == nil {
		self.failures = 0
		self.nextCheckTime = now.Add(self.settings.CheckInterval + self.randDuration(self.settings.CheckJitter))
	} else {
		self.failures += 1
		self.log.Infof("[blocker]update check failed (%d) = %s\n", self.failures, err)
		backoff := self.settings.CheckInterval
		if 0 < self.settings.RetryTimeout {
			backoff = self.settings.RetryTimeout
			for i := 1; i < self.failures && backoff < self.settings.CheckInterval; i += 1 {
				backoff *= 2
			}
			backoff = min(backoff, self.settings.CheckInterval)
		}
		self.nextCheckTime = now.Add(backoff + self.randDuration(backoff/4))
	}
	nextCheck := []byte(strconv.FormatInt(self.nextCheckTime.Unix(), 10) + "\n")
	if writeErr := writeFileAtomic(self.storageDir, blockerUpdateCheckFileName, nextCheck); writeErr != nil {
		if self.log.V(1).Enabled() {
			self.log.Infof("[blocker]update schedule save = %s\n", writeErr)
		}
	}
}

// Reads a file of at most limit bytes into one buffer sized from the file. A
// file over the limit fails before it is read; one that grows past the limit
// between the size and the read fails without reading past limit+1 bytes.
func readFileWithLimit(path string, limit int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if int64(limit) < info.Size() {
		return nil, errBlockerUpdateTooLarge
	}
	return readWithLimit(file, int(info.Size()), limit)
}

// Reads r to its end, at most limit bytes, into a buffer of size+1 bytes: the
// byte past the size sees the end without growing the buffer. A reader longer
// than size (a file that grew since its size was read) grows the buffer as
// append does, never reading past limit+1 bytes; a shorter one leaves spare
// capacity.
func readWithLimit(r io.Reader, size int, limit int) ([]byte, error) {
	data := make([]byte, 0, max(0, min(size, limit))+1)
	for {
		if limit < len(data) {
			return nil, errBlockerUpdateTooLarge
		}
		if len(data) == cap(data) {
			data = append(data, 0)[:len(data)]
		}
		// up to the buffer's end or one byte past the limit, whichever is first
		n, err := r.Read(data[len(data) : len(data)+min(cap(data)-len(data)-1, limit-len(data))+1])
		data = data[:len(data)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if limit < len(data) {
		return nil, errBlockerUpdateTooLarge
	}
	return data, nil
}

// Replaces dir/name with data through a synced temporary file in the same
// directory, so a reader sees the old file or the new one whole.
func writeFileAtomic(dir string, name string, data []byte) (returnErr error) {
	file, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() {
		if returnErr != nil {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, filepath.Join(dir, name))
}

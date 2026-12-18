package connect

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

// The re-activation slot of one extender identity (G3), and what a process saves
// so the next process of the identity can keep to it.
//
// A family that stands activated is posted again once a day. Before this, the
// tick was 24 hours from the last success and a new process posted every family
// at once, so a fleet whose hosts restart together -- the operator saw about 800
// extenders of two networks restart at 00:00Z every night (2026-12-18) -- posted
// together, minute after minute, into the one activation budget lock of each
// account, and the operator answered hundreds of them busy. Now each identity
// has a slot: an offset within ReactivateSpread drawn from its public key, so
// it is the same in every process of the identity and uniform across a fleet.
// The tick is the last moment at or before ActivateTimeout from the success
// whose phase within the spread is the offset, so it falls within the last
// spread before the record would expire and then at the same time each day. A
// new process posts a family whose record a recent process of the same
// identity saved, and that the operator still holds, at the first slot from
// its start rather than at once.
//
// Nothing else waits for the slot. A first activation, a family that was not
// activated or whose record expired, a host that was down long enough for the
// operator's uptime probes to drop it (SavedActivationsMaxAge), a process
// after one that ran less than an hour (SavedActivationsMinRunTime), so a
// restart loop still shows every run to the operator, a role the user turned
// on (the host passes no saved state then), a network change, a revocation, a
// moved address and every Reactivate still post at once.

// The extender activation a process saves for the next process of the same
// identity (ExtenderActivatorSettings.SaveActivations): each family the
// operator held a record for, and when the process last saved, which is how
// the next one tells a restart from a host that was down.
type ExtenderSavedActivations struct {
	// the hex extender public key the records are for; a process of another
	// identity ignores them
	PublicKeyHex string `json:"public_key_hex"`
	// when the process that saved this was last running, and when it started
	// (ExtenderRun.StartTime)
	SaveTime     time.Time                  `json:"save_time"`
	RunStartTime time.Time                  `json:"run_start_time"`
	Families     []*ExtenderSavedActivation `json:"families,omitempty"`
}

// One family the operator held a record for.
type ExtenderSavedActivation struct {
	IpVersion int    `json:"ip_version"`
	Ip        string `json:"ip"`
	// the last activation of the family, and when the operator's record of it
	// expires
	ActivateTime time.Time `json:"activate_time"`
	ExpireTime   time.Time `json:"expire_time"`
}

// The phase of this identity's slot within `spread`: the first 8 bytes of a
// sha-256 of the public key, modulo the spread. A public key is public, and the
// offset says no more than the activations themselves show the operator. Zero
// for no spread or no key.
func extenderReactivateOffset(publicKey []byte, spread time.Duration) time.Duration {
	if spread <= 0 || len(publicKey) == 0 {
		return 0
	}
	hash := sha256.New()
	hash.Write([]byte("urnetwork extender reactivate slot"))
	hash.Write(publicKey)
	sum := hash.Sum(nil)
	return time.Duration(binary.BigEndian.Uint64(sum[:8]) % uint64(spread))
}

// The phase of `t` within `spread`, on the wall clock, so it is the same in
// every process.
func extenderReactivatePhase(t time.Time, spread time.Duration) time.Duration {
	return time.Duration(((t.UnixNano() % int64(spread)) + int64(spread)) % int64(spread))
}

// The latest moment at or before `t` whose phase within `spread` is `offset`.
func extenderReactivateSlotAtOrBefore(t time.Time, offset time.Duration, spread time.Duration) time.Time {
	back := (extenderReactivatePhase(t, spread) - offset + spread) % spread
	return t.Add(-back)
}

// The earliest moment at or after `t` whose phase within `spread` is `offset`.
func extenderReactivateSlotAtOrAfter(t time.Time, offset time.Duration, spread time.Duration) time.Time {
	wait := (offset - extenderReactivatePhase(t, spread) + spread) % spread
	return t.Add(wait)
}

// Whether the spread applies: it must be shorter than the tick, or the slot at
// or before the tick could be now.
func (self *ExtenderActivator) reactivateSpread() (time.Duration, bool) {
	spread := self.settings.ReactivateSpread
	return spread, 0 < spread && spread < self.settings.ActivateTimeout
}

// When a family that activated, or that waits out the day, at `now` is posted
// next (G3): at this identity's slot within the last spread before
// ActivateTimeout, or at ActivateTimeout when the spread does not apply.
func (self *ExtenderActivator) tickTime(now time.Time) time.Time {
	tickTime := now.Add(self.settings.ActivateTimeout)
	spread, ok := self.reactivateSpread()
	if !ok {
		return tickTime
	}
	return extenderReactivateSlotAtOrBefore(tickTime, self.reactivateOffset, spread)
}

// When a new process posts a family a recent process of this identity saved
// (continueFromSaved): at the first slot from `now`, and never after the
// operator's record expires.
func (self *ExtenderActivator) savedPostTime(now time.Time, expireTime time.Time) time.Time {
	spread, ok := self.reactivateSpread()
	if !ok {
		return now
	}
	postTime := extenderReactivateSlotAtOrAfter(now, self.reactivateOffset, spread)
	if expireTime.Before(postTime) {
		return expireTime
	}
	return postTime
}

// Continues a new process from what a recent process of this identity saved
// (ExtenderActivatorSettings.SavedActivations): each family it saved that this
// activator runs and whose record the operator still holds stands activated in
// the status, as the operator publishes it, and is posted at the identity's
// slot (savedPostTime). Anything else is due at once, as at every start: state
// of another identity, a save older than SavedActivationsMaxAge or from the
// future, one of a process that ran less than SavedActivationsMinRunTime, a
// family with no record, and the fallback mode, whose one post a cycle names
// its family only in the answer.
func (self *ExtenderActivator) continueFromSaved(saved *ExtenderSavedActivations) {
	if self.fallback || len(self.settings.PublicKey) == 0 ||
		saved.PublicKeyHex != hex.EncodeToString(self.settings.PublicKey) {
		return
	}
	now := self.settings.Now()
	age := now.Sub(saved.SaveTime)
	if age < 0 || self.settings.SavedActivationsMaxAge < age {
		return
	}
	if saved.RunStartTime.IsZero() || saved.SaveTime.Sub(saved.RunStartTime) < self.settings.SavedActivationsMinRunTime {
		// a host in a restart loop posts every run at once, as before, so the
		// operator sees each run (EXTENDER-ACTIVATION.md §7)
		return
	}
	restored := false
	for _, savedFamily := range saved.Families {
		if savedFamily == nil || !now.Before(savedFamily.ExpireTime) {
			continue
		}
		family, ok := self.families[savedFamily.IpVersion]
		if !ok {
			continue
		}
		schedule, ok := self.schedules[savedFamily.IpVersion]
		if !ok {
			continue
		}
		ip, err := netip.ParseAddr(savedFamily.Ip)
		if err != nil {
			continue
		}
		family.Activated = true
		family.Ip = ip.Unmap()
		family.LastActivationTime = savedFamily.ActivateTime
		family.ExpireTime = savedFamily.ExpireTime
		schedule.nextActivateTime = self.savedPostTime(now, savedFamily.ExpireTime)
		restored = true
	}
	if restored {
		self.stateLock.Lock()
		self.changedWithLock()
		self.stateLock.Unlock()
		self.log.Infof(
			"[extender]activate continues from the saved activations of %s ago; the next post is at the slot\n",
			age.Round(time.Second),
		)
	}
}

// What the next process of this identity continues from: each family that
// stands activated with a record that expires.
func (self *ExtenderActivator) savedActivations(now time.Time) *ExtenderSavedActivations {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	saved := &ExtenderSavedActivations{
		PublicKeyHex: hex.EncodeToString(self.settings.PublicKey),
		SaveTime:     now.UTC(),
		RunStartTime: self.settings.Run.StartTime.UTC(),
	}
	for _, ipVersion := range []int{4, 6} {
		family, ok := self.families[ipVersion]
		if !ok || !family.Activated || !family.Ip.IsValid() || family.ExpireTime.IsZero() {
			continue
		}
		saved.Families = append(saved.Families, &ExtenderSavedActivation{
			IpVersion:    ipVersion,
			Ip:           family.Ip.String(),
			ActivateTime: family.LastActivationTime.UTC(),
			ExpireTime:   family.ExpireTime.UTC(),
		})
	}
	return saved
}

// Hands what the next process continues from to the host, when the families
// changed since the last save or the last save is SaveActivationsInterval old,
// or always when `final`, as the loop ends. Runs on the loop goroutine.
func (self *ExtenderActivator) saveActivations(now time.Time, final bool) {
	if self.settings.SaveActivations == nil {
		return
	}
	saved := self.savedActivations(now)
	families, _ := json.Marshal(saved.Families)
	if !final &&
		string(families) == self.savedFamilies &&
		now.Sub(self.saveTime) < self.settings.SaveActivationsInterval {
		return
	}
	self.savedFamilies = string(families)
	self.saveTime = now
	self.settings.SaveActivations(saved)
}

// Reads saved activations from `path`. A file that does not exist is no saved
// state and no error.
func ReadExtenderSavedActivationsFile(path string) (*ExtenderSavedActivations, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	saved := &ExtenderSavedActivations{}
	if err := json.Unmarshal(data, saved); err != nil {
		return nil, fmt.Errorf("saved extender activations %s: %w", path, err)
	}
	return saved, nil
}

// Writes saved activations to `path`, 0600, through a temporary file in the
// same directory, so a reader never sees half a file.
func WriteExtenderSavedActivationsFile(path string, saved *ExtenderSavedActivations) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tempPath, 0600)
	}
	if err == nil {
		err = os.Rename(tempPath, path)
	}
	if err != nil {
		os.Remove(tempPath)
		return err
	}
	return nil
}

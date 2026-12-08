package connect

// The backup in the profile of a window that is not the user's Fixed IP.

import (
	"testing"
	"time"
)

// The backup is Fixed IP's alone (stickyBackup), so on any other window it is
// no part of the profile: another backup there was a profile change, and the
// window forgot what a change forgets (its recent exits) for a setting that
// changes nothing it does. On the user's Fixed IP a new backup is still a
// change.
func TestBackupOnAWindowThatIsNotFixedIpIsNoProfileChange(t *testing.T) {
	backupId := NewId()
	otherBackupId := NewId()
	withBackup := func(profile *PerformanceProfile, backupId Id) *PerformanceProfile {
		profile.FixedIpBackup = &ProviderSpec{LocationId: &backupId}
		return profile
	}
	for _, windowType := range []WindowType{WindowTypeQuality, WindowTypeSpeed} {
		profile := withBackup(unfixedTestProfile(windowType), backupId)
		if !performanceProfilesEqual(profile, withBackup(unfixedTestProfile(windowType), otherBackupId)) {
			t.Errorf("%s without Fixed IP: another backup is a profile change", windowType.RankMode())
		}
		if !performanceProfilesEqual(profile, unfixedTestProfile(windowType)) {
			t.Errorf("%s without Fixed IP: no backup is a profile change", windowType.RankMode())
		}
		if performanceProfilesEqual(withBackup(fixedIpTestProfile(windowType), backupId), withBackup(fixedIpTestProfile(windowType), otherBackupId)) {
			t.Errorf("%s Fixed IP: another backup is no profile change", windowType.RankMode())
		}
	}

	// the window keeps what a change would forget
	window := stickyRedialTestWindow(&stickyRedialTestGenerator{}, withBackup(unfixedTestProfile(WindowTypeQuality), backupId))
	timeout := window.recentExitMemoryTimeout()
	window.recentExits.Remember(recentExit{
		destination: RequireMultiHopId(NewId()),
		lostTime:    time.Now(),
		reason:      recentExitTransportLoss,
	}, 4, timeout)
	window.SetPerformanceProfile(withBackup(unfixedTestProfile(WindowTypeQuality), otherBackupId))
	if exits, _ := window.takeRecentExits(time.Now(), timeout); len(exits) != 1 {
		t.Fatalf("another backup without Fixed IP forgot the window's recent exits (%d left)", len(exits))
	}
}

package connect

import (
	"testing"
	"time"
)

// The clocks a window client judges its carrier, its tunnel and its exits by,
// across the two things that part a host's clocks: the wall clock set back, and
// a host that sleeps. The stamps were unix nanos. Set back by an hour they lay an
// hour ahead, and were not even rewritten until the clock had caught up: a dead
// carrier read as receiving, a dead tunnel as warm, and a dead exit was held, all
// for up to an hour. Judged by the monotonic clock alone, which stops while the
// host sleeps, what was last heard before the sleep would read as heard a moment
// ago at the wake.

const (
	hostClockTestTimeout     = 30 * time.Second
	hostClockTestWarmTimeout = 12 * time.Second
	hostClockTestRunBreak    = 10 * time.Second
)

// A window client on the host clock whose carrier came up and read now.
func hostClockTestClient(t *testing.T, hostClock *testHostClock) *Client {
	t.Helper()
	client := linkEvidenceTestClient(t, &linkEvidence{}, true)
	client.routeManager.carrierReceiveRunBreak = hostClockTestRunBreak
	client.routeManager.carrierUpSinceTime.Store(hostClock.Now())
	client.routeManager.noteCarrierReceiveAt(hostClock.Now())
	return client
}

// The host runs for d, and the carrier reads a heartbeat every second of it.
func hostClockTestReads(client *Client, hostClock *testHostClock, d time.Duration) {
	for elapsed := time.Duration(0); elapsed < d; elapsed += time.Second {
		hostClock.awake(time.Second)
		client.routeManager.noteCarrierReceiveAt(hostClock.Now())
	}
}

// A carrier that dies just before the wall clock is set back goes silent at the
// run break, counted from its last read.
func TestCarrierGoesSilentOnTimeAfterTheWallClockIsSetBack(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	hostClockTestReads(client, hostClock, 5*time.Second)
	lastRead := hostClock.Now()
	hostClock.setBack(time.Hour)

	hostClock.awake(hostClockTestRunBreak)
	if silent, _ := client.routeManager.carrierSilent(hostClock.Now()); silent {
		t.Error("silent before the run break")
	}
	hostClock.awake(time.Second)
	silent, silentSince := client.routeManager.carrierSilent(hostClock.Now())
	if !silent {
		t.Fatal("a dead carrier is not silent past the run break: its last read lies in the future")
	}
	if !silentSince.time().Equal(lastRead) {
		t.Errorf("silent since %s after the last read, want the read", silentSince.time().Sub(lastRead))
	}
	if receiving, _ := client.routeManager.carrierReceiving(hostClock.Now()); receiving {
		t.Error("a dead carrier reads as receiving")
	}
}

// A carrier that reads on through a wall clock set back keeps its run: its reads
// are stamped, and it is never silent.
func TestCarrierReadsOnAcrossAWallClockSetBack(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	firstRead := hostClock.Now()
	hostClock.setBack(time.Hour)
	hostClockTestReads(client, hostClock, time.Minute)

	now := hostClock.Now()
	if received := client.routeManager.carrierReceivedTime.Load().time(); !received.Equal(now) {
		t.Errorf("the last read is stamped %s ago, want now", now.Sub(received))
	}
	if silent, _ := client.routeManager.carrierSilent(now); silent {
		t.Error("a carrier that reads is silent")
	}
	receiving, receivingSince := client.routeManager.carrierReceiving(now)
	if !receiving || !receivingSince.Equal(firstRead) {
		t.Errorf("receiving %t since %s after its first read, want since the first read", receiving, receivingSince.Sub(firstRead))
	}
}

// A connection the host slept on may be gone: it is silent at the wake until it
// reads, and the read starts a new run.
func TestCarrierIsSilentAtTheWakeUntilItReads(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	hostClock.awake(time.Second)
	hostClock.sleep(time.Hour)
	hostClock.awake(time.Second)

	if receiving, _ := client.routeManager.carrierReceiving(hostClock.Now()); receiving {
		t.Error("a read before the sleep shows a carrier that receives now")
	}
	if silent, _ := client.routeManager.carrierSilent(hostClock.Now()); !silent {
		t.Error("not silent, though it read nothing for an hour")
	}
	client.routeManager.noteCarrierReceiveAt(hostClock.Now())
	wakeRead := hostClock.Now()
	if silent, _ := client.routeManager.carrierSilent(wakeRead); silent {
		t.Error("silent after it read")
	}
	receiving, receivingSince := client.routeManager.carrierReceiving(wakeRead)
	if !receiving || !receivingSince.Equal(wakeRead) {
		t.Errorf("receiving %t, its run %s old, want a run that starts at the read after the wake", receiving, wakeRead.Sub(receivingSince))
	}
}

// An exit that is gone leaves at its short bound on a carrier that reads, though
// the carrier came up before the wall clock was set back and the exit was last
// heard after it: the timer counts from no earlier than the carrier's start, which
// lay an hour ahead.
func TestExitTimerEndsADeadExitOnTimeAfterTheWallClockIsSetBack(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	hostClockTestReads(client, hostClock, time.Minute)
	hostClock.setBack(time.Hour)
	anchor := hostClock.Now()
	hostClockTestReads(client, hostClock, hostClockTestWarmTimeout)

	now := hostClock.Now()
	if deadline := client.exitTimerDeadline(anchor, hostClockTestTimeout, hostClockTestWarmTimeout, now); now.Before(deadline) {
		t.Errorf("the exit is held %s past its short bound", deadline.Sub(now))
	}
}

// A peer that is gone is not held by the stamp of its last arrival, nor by a
// refusal stamped before the wall clock was set back.
func TestPeerArrivalAndRefusalKeepTheirAgeAfterTheWallClockIsSetBack(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	peer := NewId()
	sendRoom := newCarrierSendRoom(client.routeManager)
	client.routeManager.carrierSendRooms.Store(&[]*carrierSendRoom{sendRoom})
	client.notePeerArrivalAt(peer, hostClock.Now())
	sendRoom.noteRefusedAt(hostClock.Now())
	stamped := hostClock.Now()
	hostClock.setBack(time.Hour)
	hostClock.awake(time.Minute)

	now := hostClock.Now()
	if arrived := client.peerArrivedAt(peer); now.Sub(arrived) != time.Minute {
		t.Errorf("the peer's last arrival is %s old, want 1m", now.Sub(arrived))
	}
	if refused := client.routeManager.carriersRefusedAt(); now.Sub(refused) != time.Minute {
		t.Errorf("the last refusal is %s old, want 1m", now.Sub(refused))
	}

	// the next ones are stamped, not taken for repeats of the last
	client.notePeerArrivalAt(peer, now)
	sendRoom.noteRefusedAt(now)
	if arrived := client.peerArrivedAt(peer); !arrived.Equal(now) {
		t.Errorf("an arrival after the set back is stamped %s after the one before it, want 1m", arrived.Sub(stamped))
	}
	if refused := client.routeManager.carriersRefusedAt(); !refused.Equal(now) {
		t.Errorf("a refusal after the set back is stamped %s after the one before it, want 1m", refused.Sub(stamped))
	}
}

// A sleep ends no exit and keeps none. An exit about to reach its short bound as
// the host falls asleep is held at the wake until the carrier reads, whose last
// read was only awake seconds ago, and then has its short bound to answer; one
// that stays quiet leaves at that bound, as awake time counts it.
func TestExitTimerAcrossAHostSleep(t *testing.T) {
	hostClock := newTestHostClock(t)
	client := hostClockTestClient(t, hostClock)
	anchor := hostClock.Now()
	hostClockTestReads(client, hostClock, hostClockTestWarmTimeout-time.Second)
	hostClock.sleep(time.Hour)
	hostClock.awake(2 * time.Second)

	now := hostClock.Now()
	if deadline := client.exitTimerDeadline(anchor, hostClockTestTimeout, hostClockTestWarmTimeout, now); !now.Before(deadline) {
		t.Fatal("the sleep ended a live exit before its carrier read again")
	}
	client.routeManager.noteCarrierReceiveAt(now)
	wakeRead := now
	if deadline := client.exitTimerDeadline(anchor, hostClockTestTimeout, hostClockTestWarmTimeout, now); !deadline.Equal(wakeRead.Add(hostClockTestWarmTimeout)) {
		t.Errorf("deadline %s after the carrier read again, want the short bound", deadline.Sub(wakeRead))
	}
	hostClockTestReads(client, hostClock, hostClockTestWarmTimeout)
	now = hostClock.Now()
	if deadline := client.exitTimerDeadline(anchor, hostClockTestTimeout, hostClockTestWarmTimeout, now); now.Before(deadline) {
		t.Errorf("an exit that stayed quiet is held %s past its short bound", deadline.Sub(now))
	}
}

// The tunnel's return traffic, by the same clocks: warm only while it arrives.
func TestUplinkWarmthFollowsNeitherASetBackNorASleep(t *testing.T) {
	hostClock := newTestHostClock(t)
	multiClient := uplinkGateTestParent(2)
	bar := uplinkFreshnessBar(multiClient.reliabilitySettings())
	multiClient.stampUplinkIngressAt(hostClock.Now())
	if evidence := multiClient.linkEvidence(hostClock.Now()); !evidence.warm {
		t.Fatal("setup: cold with traffic arriving now")
	}

	// the traffic stops, and the wall clock is set back
	hostClock.setBack(time.Hour)
	hostClock.awake(bar + time.Second)
	if evidence := multiClient.linkEvidence(hostClock.Now()); evidence.warm {
		t.Error("warm past the freshness bar: the last traffic lies in the future")
	}
	if stale, _ := multiClient.uplinkGate(hostClock.Now()); !stale {
		t.Error("the uplink gate does not see the silence")
	}

	// it comes back, which starts a new warm run
	multiClient.stampUplinkIngressAt(hostClock.Now())
	if evidence := multiClient.linkEvidence(hostClock.Now()); !evidence.warm || !evidence.warmSince.Equal(hostClock.Now()) {
		t.Errorf("warm %t since %s ago after the traffic came back, want since now", evidence.warm, hostClock.Now().Sub(evidence.warmSince))
	}

	// the host sleeps: what arrived before it says nothing about now
	hostClock.sleep(time.Hour)
	if evidence := multiClient.linkEvidence(hostClock.Now()); evidence.warm {
		t.Error("warm at the wake on traffic from before the sleep")
	}
}

// The window re-dials a carrier that died before the wall clock was set back at
// the silence timeout, not when the clock has caught up.
func TestCarrierSilenceIsRedialedOnTimeAfterTheWallClockIsSetBack(t *testing.T) {
	hostClock := newTestHostClock(t)
	channel, redial := carrierSilenceTestChannel(t)
	settings := channel.settings
	routeManager := channel.client.routeManager
	routeManager.carrierUpSinceTime.Store(hostClock.Now())
	routeManager.carrierReceivedTime.Store(hostClock.Now())
	hostClock.setBack(time.Hour)

	var watch carrierSilenceWatch
	for elapsed := settings.BlackholePollInterval; elapsed <= 2*settings.CarrierSilenceTimeout; elapsed += settings.BlackholePollInterval {
		hostClock.awake(settings.BlackholePollInterval)
		channel.watchCarrierSilence(hostClock.Now(), time.Time{}, &watch)
		if 0 < redial.redials.Load() {
			if elapsed < settings.CarrierSilenceTimeout || settings.CarrierSilenceTimeout+settings.BlackholePollInterval < elapsed {
				t.Errorf("re-dialed %s into the silence, want at %s", elapsed, settings.CarrierSilenceTimeout)
			}
			return
		}
	}
	t.Errorf("not re-dialed within %s of silence", 2*settings.CarrierSilenceTimeout)
}

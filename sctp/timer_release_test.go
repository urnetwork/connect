// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// The runtime can keep a stopped timer, and all its function reaches, long
// after its owner closed. The test holds a closed association's timers itself,
// so it does not depend on when the runtime drops them.
package sctp

import (
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/pion/transport/v5/test"
)

// A closed association goes although its timers are still held.
func TestClosedAssociationGoesBesideItsTimers(t *testing.T) {
	association, timers := func() (weak.Pointer[Association], []*time.Timer) {
		br := test.NewBridge()
		a0, a1, err := createNewAssociationPair(br, ackModeNoDelay, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := establishSessionPair(br, a0, a1, 1); err != nil {
			t.Fatal(err)
		}
		closeAssociationPair(br, a0, a1)

		return weak.Make(a0), []*time.Timer{
			a0.t1Init.timer,
			a0.t1Cookie.timer,
			a0.t2Shutdown.timer,
			a0.t3RTX.timer,
			a0.tReconfig.timer,
			a0.ackTimer.timer,
		}
	}()
	defer runtime.KeepAlive(timers)
	// the association's loops can take a moment to return
	for endTime := time.Now().Add(10 * time.Second); association.Value() != nil; time.Sleep(10 * time.Millisecond) {
		if endTime.Before(time.Now()) {
			t.Fatal("the timers of a closed association keep it live")
		}
		runtime.GC()
	}
}

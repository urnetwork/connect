package extender

// What an extender may cost a site its splice borrows (EXTENDER.md P3): how much
// a visitor can send through it, for how long, how often, and to which sites.
// Every site is a fake one in process, every name a synthetic .example one.

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Settings of a splicing extender of these names whose sites are dialed by dial.
func spliceBoundsSettings(seed []byte, names []string, dial connect.DialContextFunction, change func(settings *ExtenderSettings)) func(settings *ExtenderSettings) {
	return func(settings *ExtenderSettings) {
		settings.CamouflageEnabled = true
		settings.IdentityKeySeed = seed
		settings.ExtenderCamouflageSplice = true
		settings.CamouflageBorrowNames = names
		settings.CamouflageSpliceDialContext = dial
		if change != nil {
			change(settings)
		}
	}
}

// Sends one hello for serverName and then upload bytes, and returns once the
// extender has ended the connection.
func runSpliceVisitor(t *testing.T, fixture *extenderFixture, serverName string, uploadByteCount int) {
	t.Helper()
	conn, err := net.Dial("tcp", fixture.authority(fixture.tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write(rawUnauthenticatedHelloRecord(t, serverName)); err != nil {
		t.Fatal(err)
	}
	// a write past the bound fails once the extender has cut the connection
	conn.Write(bytes.Repeat([]byte("u"), uploadByteCount))
	io.Copy(io.Discard, conn)
}

// Opens a connection to the extender and sends a visitor's first bytes on it.
func openVisitor(t *testing.T, fixture *extenderFixture, firstBytes []byte) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", fixture.authority(fixture.tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write(firstBytes); err != nil {
		t.Fatal(err)
	}
	return conn
}

// Sends a visitor's first bytes and requires that the extender ends the
// connection without a byte of answer.
func requireNoAnswer(t *testing.T, fixture *extenderFixture, firstBytes []byte) {
	t.Helper()
	answerByteCount, err := io.Copy(io.Discard, openVisitor(t, fixture, firstBytes))
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("the connection was left open")
	}
	if answerByteCount != 0 {
		t.Fatalf("the visitor was answered with %d bytes", answerByteCount)
	}
}

// Records the names the splice dials and refuses every one.
type spliceDialRecorder struct {
	stateLock sync.Mutex
	names     []string
}

func (self *spliceDialRecorder) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	name, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.names = append(self.names, name)
	return nil, net.ErrClosed
}

func (self *spliceDialRecorder) dialedNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.names)
}

// A splice is for looking at the site's answer, not for using the site through
// the extender: what a visitor can send has its own bound, smaller than the one
// of what the site may answer.
func TestExtenderCamouflageSpliceBoundsWhatAVisitorSends(t *testing.T) {
	const maxClientByteCount = 8 * 1024
	received := make(chan int64, 1)
	site := newFakeBorrowSite(t, func(conn net.Conn) {
		defer conn.Close()
		n, _ := io.Copy(io.Discard, conn)
		received <- n
	})
	fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), []string{testBorrowName}, site.dialContext(), func(settings *ExtenderSettings) {
		settings.ExtenderCamouflageSpliceMaxClientByteCount = maxClientByteCount
	}))
	runSpliceVisitor(t, fixture, testBorrowName, 1024*1024)
	select {
	case n := <-received:
		if n == 0 || maxClientByteCount < n {
			t.Fatalf("the site received %d bytes of a visitor, the bound is %d", n, maxClientByteCount)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the splice did not end")
	}
}

// A splice that keeps moving bytes ends at its maximum duration, which the idle
// timeout does not extend.
func TestExtenderCamouflageSpliceEndsAtItsMaximumDuration(t *testing.T) {
	site := newFakeBorrowSite(t, func(conn net.Conn) {
		defer conn.Close()
		go io.Copy(io.Discard, conn)
		for {
			if _, err := conn.Write([]byte("x")); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), []string{testBorrowName}, site.dialContext(), func(settings *ExtenderSettings) {
		settings.ExtenderCamouflageSpliceMaxDuration = 200 * time.Millisecond
	}))
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runSpliceVisitor(t, fixture, testBorrowName, 0)
	}()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the splice outlived its maximum duration")
	}
}

// One site gets at most its hourly number of splices from one extender, and
// gets them again once the hour has passed.
func TestExtenderCamouflageSpliceBoundsASitesHour(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), []string{testBorrowName}, (&spliceDialRecorder{}).dial, func(settings *ExtenderSettings) {
		settings.ExtenderCamouflageSpliceMaxPerTargetPerHour = 2
		settings.CamouflageNow = func() time.Time { return now }
	}))
	camouflage := fixture.server.camouflage
	begin := func() bool {
		if !camouflage.beginSplice(testBorrowName) {
			return false
		}
		camouflage.endSplice(testBorrowName)
		return true
	}
	if !begin() || !begin() {
		t.Fatal("a splice within the hourly bound was refused")
	}
	if begin() {
		t.Fatal("a third splice of the hour was admitted")
	}
	now = now.Add(59 * time.Minute)
	if begin() {
		t.Fatal("a splice was admitted before the hour passed")
	}
	now = now.Add(2 * time.Minute)
	if !begin() {
		t.Fatal("a splice was refused after the hour passed")
	}
}

// A site at its bound takes no other site with it: the hello is refused and no
// other site is dialed for it.
func TestExtenderCamouflageSpliceOverASitesBoundReachesNoOtherSite(t *testing.T) {
	names := []string{"first.example", "second.example", "third.example"}
	recorder := &spliceDialRecorder{}
	fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), names, recorder.dial, func(settings *ExtenderSettings) {
		settings.ExtenderCamouflageSpliceMaxPerTarget = 1
	}))
	camouflage := fixture.server.camouflage
	if !camouflage.beginSplice("second.example") {
		t.Fatal("the first splice was refused")
	}
	defer camouflage.endSplice("second.example")
	runSpliceVisitor(t, fixture, "second.example", 0)
	if dialed := recorder.dialedNames(); len(dialed) != 0 {
		t.Fatalf("dialed %v for a site at its bound", dialed)
	}
}

// A hello over any of the bounds is ended without an answer.
func TestExtenderCamouflageSpliceOverABoundEndsWithoutAnAnswer(t *testing.T) {
	cases := map[string]func(settings *ExtenderSettings){
		"in all":      func(settings *ExtenderSettings) { settings.ExtenderCamouflageSpliceMaxCount = 1 },
		"to one site": func(settings *ExtenderSettings) { settings.ExtenderCamouflageSpliceMaxPerTarget = 1 },
		"in one hour": func(settings *ExtenderSettings) { settings.ExtenderCamouflageSpliceMaxPerTargetPerHour = 1 },
	}
	for label, bound := range cases {
		t.Run(label, func(t *testing.T) {
			recorder := &spliceDialRecorder{}
			fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), []string{"only.example"}, recorder.dial, bound))
			if !fixture.server.camouflage.beginSplice("only.example") {
				t.Fatal("the first splice was refused")
			}
			defer fixture.server.camouflage.endSplice("only.example")
			requireNoAnswer(t, fixture, rawUnauthenticatedHelloRecord(t, "only.example"))
			if dialed := recorder.dialedNames(); len(dialed) != 0 {
				t.Fatalf("dialed %v over a bound", dialed)
			}
		})
	}
}

// A hello that no site can take is ended without an answer while the splice is
// on, so it never meets the extender's own certificate, and it counts as the
// degraded state.
func TestExtenderCamouflageSpliceWithNoSiteEndsWithoutAnAnswer(t *testing.T) {
	cases := map[string][]string{
		"none reachable": {"first.example", "second.example"},
		"none verified":  nil,
	}
	for label, names := range cases {
		t.Run(label, func(t *testing.T) {
			recorder := &spliceDialRecorder{}
			fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), names, recorder.dial, nil))
			requireNoAnswer(t, fixture, rawUnauthenticatedHelloRecord(t, "first.example"))
			if dialed := recorder.dialedNames(); len(dialed) != len(names) {
				t.Fatalf("dialed %v, expected each of %v", dialed, names)
			}
			stats := fixture.server.CamouflageStats()
			if stats.SpliceFallbackTerminatedCount != 1 || stats.TerminatedCount != 0 {
				t.Fatalf("stats = %+v, expected one hello in the degraded state alone", stats)
			}
		})
	}
}

// Bytes the peek does not read as a hello are ended without an answer while the
// splice is on, and reach no site. tls.Server would answer both of these: it reads
// a hello past the peek's size bound and shows it the extender's own certificate.
// With the splice off it still does.
func TestExtenderCamouflageSpliceEndsUnreadableBytesWithoutAnAnswer(t *testing.T) {
	cases := map[string][]byte{
		"a hello over the size bound": rawUnauthenticatedHelloRecord(t, "only.example"),
		// a handshake record that holds an empty message of type 2
		"another handshake message": {22, 0x03, 0x01, 0, 4, 2, 0, 0, 0},
	}
	for label, firstBytes := range cases {
		t.Run(label, func(t *testing.T) {
			recorder := &spliceDialRecorder{}
			fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), []string{"only.example"}, recorder.dial, func(settings *ExtenderSettings) {
				settings.ExtenderCamouflageHelloMaxByteCount = 64
			}))
			requireNoAnswer(t, fixture, firstBytes)
			if dialed := recorder.dialedNames(); len(dialed) != 0 {
				t.Fatalf("dialed %v for bytes that are no hello", dialed)
			}
			if count := fixture.server.CamouflageStats().TerminatedCount; count != 1 {
				t.Fatalf("terminated count = %d, expected 1", count)
			}

			fixture.server.SetCamouflageSplice(false)
			if _, err := io.ReadFull(openVisitor(t, fixture, firstBytes), make([]byte, 1)); err != nil {
				t.Fatalf("the visitor was not answered with the splice off: %v", err)
			}
		})
	}
}

// With the splice off, or held back by its gate, an extender answers bytes it
// cannot read as a hello exactly as one without the camouflage (P3): switching
// the recognition on shows a prober nothing new.
func TestExtenderCamouflageWithoutTheSpliceAnswersUnreadableBytesAsWithoutIt(t *testing.T) {
	seed := mustSeed(t)
	recorder := &spliceDialRecorder{}
	bounded := func(change func(settings *ExtenderSettings)) *extenderFixture {
		return newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(seed, []string{"only.example"}, recorder.dial, func(settings *ExtenderSettings) {
			settings.ExtenderCamouflageHelloMaxByteCount = 64
			change(settings)
		}))
	}
	without := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.IdentityKeySeed = seed
	})
	postures := map[string]*extenderFixture{
		"splice off": bounded(func(settings *ExtenderSettings) {
			settings.ExtenderCamouflageSplice = false
		}),
		"splice held back by its gate": bounded(func(settings *ExtenderSettings) {
			settings.CamouflageSpliceGate = func() bool { return false }
		}),
	}

	answer := func(fixture *extenderFixture, firstBytes []byte) []byte {
		t.Helper()
		answerBytes, err := io.ReadAll(openVisitor(t, fixture, firstBytes))
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			t.Fatal("the connection was left open")
		}
		return answerBytes
	}
	// what a client that takes any certificate learns from its handshake
	handshake := func(fixture *extenderFixture) string {
		t.Helper()
		conn := tls.Client(openVisitor(t, fixture, nil), &tls.Config{
			ServerName:         "only.example",
			InsecureSkipVerify: true,
			NextProtos:         []string{"h2", "http/1.1"},
		})
		if err := conn.Handshake(); err != nil {
			t.Fatalf("the hello over the size bound was not answered: %v", err)
		}
		state := conn.ConnectionState()
		leaf := state.PeerCertificates[0]
		return fmt.Sprintf("%x %x %q %d %s %s %v", state.Version, state.CipherSuite, state.NegotiatedProtocol,
			len(state.PeerCertificates), leaf.Subject, leaf.Issuer, leaf.DNSNames)
	}

	cases := map[string][]byte{
		// a handshake record that holds an empty message of type 2
		"another handshake message": {22, 0x03, 0x01, 0, 4, 2, 0, 0, 0},
		"application data":          {23, 0x03, 0x01, 0, 0},
		"no tls at all":             []byte("GET /"),
	}
	for posture, fixture := range postures {
		for label, firstBytes := range cases {
			if got, want := answer(fixture, firstBytes), answer(without, firstBytes); !bytes.Equal(got, want) {
				t.Errorf("%s, %s: answered %x, without the camouflage %x", posture, label, got, want)
			}
		}
		if got, want := handshake(fixture), handshake(without); got != want {
			t.Errorf("%s, a hello over the size bound: %s, without the camouflage %s", posture, got, want)
		}
		if count := fixture.server.CamouflageStats().TerminatedCount; count != int64(len(cases)+1) {
			t.Errorf("%s: terminated count = %d, expected %d", posture, count, len(cases)+1)
		}
	}
	if dialed := recorder.dialedNames(); len(dialed) != 0 {
		t.Errorf("dialed %v with the splice off", dialed)
	}
}

// One hello dials at most a few sites when none can be reached, its own first.
func TestExtenderCamouflageSpliceTriesFewSitesForOneHello(t *testing.T) {
	names := []string{}
	for _, letter := range "abcdefghij" {
		names = append(names, string(letter)+".example")
	}
	recorder := &spliceDialRecorder{}
	fixture := newExtenderFixture(t, "127.0.0.1", spliceBoundsSettings(mustSeed(t), names, recorder.dial, nil))
	runSpliceVisitor(t, fixture, "e.example", 0)
	dialed := recorder.dialedNames()
	if len(dialed) != 3 || dialed[0] != "e.example" {
		t.Fatalf("dialed %v, expected the hello's own site first and three in all", dialed)
	}
}

// A hello that names no site of the list goes to the site this extender's own
// clients front it with, so the hellos of a whole fleet spread over the list.
func TestExtenderCamouflageUnlistedNamesSpreadOverTheList(t *testing.T) {
	names := []string{"first.example", "second.example", "third.example", "fourth.example"}
	firstTargets := map[string]bool{}
	for i := range 64 {
		// fixed seeds, so the spread is the same in every run
		seed := bytes.Repeat([]byte{byte(i + 1)}, 32)
		identityPublicKey, err := connect.ExtenderPublicKeyFromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		settings := DefaultExtenderSettings()
		settings.IdentityKeySeed = seed
		settings.CamouflageBorrowNames = names
		camouflage, err := newExtenderCamouflage(nil, settings)
		if err != nil {
			t.Fatal(err)
		}
		target := camouflage.spliceTargets("unlisted.example")[0]
		if want := connect.ExtenderCamouflageFrontName(identityPublicKey, names); target != want {
			t.Fatalf("an unlisted name went to %s, expected this extender's front name %s", target, want)
		}
		firstTargets[target] = true
	}
	if len(firstTargets) != len(names) {
		t.Fatalf("64 extenders sent unlisted names to %v, expected every site of the list", firstTargets)
	}
}

// A site that asked not to be borrowed is neither visited nor spliced to, while
// the bundled list still names it.
func TestExtenderCamouflageRoleLeavesAnExcludedSiteAlone(t *testing.T) {
	const excluded = "excluded.example"
	installTestRoleBorrowLists(t, newTestRoleBorrowList("kept.example", excluded))
	fixture := newTestRoleFixture(t, func(fixture *testRoleFixture, settings *ExtenderCamouflageRoleSettings) {
		settings.ExcludeNames = []string{" Excluded.example. "}
	}, nil)
	// the wait after the first pass: the pass has fed the server
	fixture.schedule.nextWait(t)
	calls := fixture.verifier.takeCalls()
	if len(calls) == 0 {
		t.Fatal("no name was verified")
	}
	for _, call := range calls {
		if strings.Contains(call, excluded) {
			t.Fatalf("the excluded site was visited: %v", calls)
		}
	}
	targets := fixture.server.server.camouflage.spliceTargets(excluded)
	if !slices.Equal(targets, []string{"kept.example"}) {
		t.Fatalf("splice targets = %v, expected the kept name alone", targets)
	}
}

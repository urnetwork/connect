// Memory bounds of the extender caches outside the directory store: the
// decoded spoof lists (net_extender_spoof.go), the seed acceptor's stored
// spaces (net_extender_seed_store.go), a reading strategy's dial holds
// (net_extender_strategy_evidence.go), the camouflage clock's observations
// (net_extender_camouflage_clock.go) and the network client's DNS
// publications (net_extender_dns_progress.go). Each is keyed by something a
// long-running client meets without end -- country codes, spaces, addresses,
// extender identities, manual host generations -- and each must stay under a
// bound that does not grow with them.
package connect

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Every input a country code can be, three times over: the 676 two-letter
// codes in lower case, upper case and padded, and 10,000 malformed codes.
// The decoded lists are cached by normalized code, so the cache holds at most
// the 676 codes, and only a code with a bundled list holds any names; a
// malformed code adds nothing, and the global list is decoded once.
func TestMemoryBoundExtenderSpoofListsByCountryCode(t *testing.T) {
	countryNames := map[string][]string{
		"aa": {"aa-one.example", "aa-two.example"},
		"zz": {"zz-one.example", "zz-two.example", "zz-three.example"},
	}
	resources := fstest.MapFS{}
	bundledNameCount := 0
	for countryCode, names := range countryNames {
		resource, err := EncodeSpoofDomainsResource(names)
		if err != nil {
			t.Fatal(err)
		}
		resources[SpoofResourcePath(countryCode)] = &fstest.MapFile{Data: resource}
		bundledNameCount += len(names)
	}
	defer setSpoofCountryResourcesForTest(resources)()
	defer setSpoofDomainsForTest([]string{"global-one.example", "global-two.example"})()

	countryCodes := []string{}
	for a := 'a'; a <= 'z'; a += 1 {
		for b := 'a'; b <= 'z'; b += 1 {
			countryCode := string([]rune{a, b})
			countryCodes = append(countryCodes, countryCode, strings.ToUpper(countryCode), " "+countryCode+" ")
		}
	}
	for i := range 10000 {
		countryCodes = append(countryCodes, fmt.Sprintf("%d", i), fmt.Sprintf("x%d", i), fmt.Sprintf("abc%d", i))
	}
	cached := func() (entryCount int, nameCount int, globalNameCount int) {
		spoofDomainsStateLock.Lock()
		defer spoofDomainsStateLock.Unlock()
		for _, names := range spoofCountryDomainsValues {
			nameCount += names.count()
		}
		return len(spoofCountryDomainsValues), nameCount, spoofDomainsValues.count()
	}
	for round := range 3 {
		for _, countryCode := range countryCodes {
			SpoofDomainsForCountry(countryCode)
		}
		entryCount, nameCount, globalNameCount := cached()
		if 26*26 < entryCount || nameCount != bundledNameCount || globalNameCount != 2 {
			t.Fatalf("round %d over %d codes: %d cached codes holding %d names and a global list of %d, want at most %d codes holding the %d bundled names and a global list of 2",
				round, len(countryCodes), entryCount, nameCount, globalNameCount, 26*26, bundledNameCount)
		}
	}
}

// Bundles accepted from 64 and then 256 network spaces: the stored document
// keeps at most ExtenderSeedMaxStoredNetworkCount spaces and stays under
// extenderSeedStoreMaxByteCount, whatever the number of spaces seen.
func TestMemoryBoundExtenderSeedStoreKeepsItsSpaceCap(t *testing.T) {
	clock := newTestClock()
	rootKeys := testSeedRootKeys(testSeedRootKey)
	for _, spaceCount := range []int{64, 256} {
		backend := &testSeedBackend{}
		acceptor := NewExtenderSeedAcceptor(backend, &ExtenderSeedAcceptorSettings{Now: clock.Now})
		networkHosts := []string{}
		for i := range spaceCount {
			networkHosts = append(networkHosts, fmt.Sprintf("space%d.example", i))
		}
		peakByteCount := 0
		for i, networkHost := range networkHosts {
			now := clock.Now()
			record := testSeedEditedRecord(t, testSeedRootKey, byte(i), now, func(body *protocol.ExtenderRecordBody) {
				body.NetworkHost = networkHost
			}, fmt.Sprintf("203.0.113.%d", 1+i%250))
			body, err := NewExtenderSeedBody(networkHost, 1, now.Add(-time.Minute), now.Add(time.Hour), []*protocol.ExtenderRecord{record}, nil)
			if err != nil {
				t.Fatal(err)
			}
			envelope, err := SignExtenderSeed(testSeedRootKey, body)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := VerifyExtenderSeed(envelope, rootKeys, []string{networkHost}, now)
			if err != nil {
				t.Fatal(err)
			}
			requireExtenderSeedAccept(t, acceptor, bundle, rootKeys, ExtenderSeedOutcomeAccepted)
			clock.advance(time.Second)

			document, _ := backend.snapshot()
			states, consistent := decodeExtenderSeedStoreDocument(document)
			if !consistent || ExtenderSeedMaxStoredNetworkCount < len(states) || extenderSeedStoreMaxByteCount < len(document) {
				t.Fatalf("%d spaces, space %d: %d stored spaces in %d bytes (consistent %t), want at most %d in %d bytes",
					spaceCount, i, len(states), len(document), consistent, ExtenderSeedMaxStoredNetworkCount, extenderSeedStoreMaxByteCount)
			}
			peakByteCount = max(peakByteCount, len(document))
		}
		t.Logf("%d spaces: peak document %d bytes, cap %d", spaceCount, peakByteCount, extenderSeedStoreMaxByteCount)
	}
}

// A strategy that reads a directory it does not own fails to reach 16 times
// the directory's MaxAddressCount addresses: it holds at most that many.
func TestMemoryBoundExtenderStrategyHoldsCapped(t *testing.T) {
	const maxAddressCount = 64
	clock := newTestClock()
	directory, _ := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxAddressCount = maxAddressCount
	})
	evidence := newClientStrategyExtenderEvidence(directory)
	for i := range 16 * maxAddressCount {
		ip := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, byte(i >> 8), byte(i)})
		evidence.recordFailure(ip, ExtenderConnectModeTcpTls)
		clock.advance(time.Second)
		evidence.stateLock.Lock()
		holdCount := len(evidence.ipHolds)
		evidence.stateLock.Unlock()
		if maxAddressCount < holdCount {
			t.Fatalf("address %d: %d holds, over the cap %d", i, holdCount, maxAddressCount)
		}
	}
}

// Authenticated responses of ten times extenderCamouflageClockMaxExtenderCount
// extenders: the clock keeps at most its cap of observations, its index and
// its order the same size.
func TestMemoryBoundExtenderCamouflageClockObservationsCapped(t *testing.T) {
	clock := newExtenderCamouflageClock()
	now := time.Now()
	for i := range 10 * extenderCamouflageClockMaxExtenderCount {
		identityPublicKey := make([]byte, 32)
		identityPublicKey[0], identityPublicKey[1] = byte(i>>8), byte(i)
		clock.observeExtender(identityPublicKey, time.Duration(i%7)*time.Second, now)
		clock.stateLock.Lock()
		indexCount, orderCount := len(clock.extenderObservations), clock.order.Len()
		clock.stateLock.Unlock()
		if indexCount != orderCount || extenderCamouflageClockMaxExtenderCount < orderCount {
			t.Fatalf("extender %d: %d indexed and %d ordered observations, want at most %d of each", i, indexCount, orderCount, extenderCamouflageClockMaxExtenderCount)
		}
	}
}

// 1,000 manual host generations, each starting a manual and a bootstrap
// publication whose resolution never finishes: a newer generation replaces
// and joins the one before, so the client holds at most one publication of
// each kind and at most two resolutions run.
func TestMemoryBoundExtenderDnsPublicationsOnePerKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := newTestBareExtenderNetworkClient(t, nil)
		client.ctx = ctx
		var liveCount atomic.Int64
		var peakCount atomic.Int64
		work := func(ctx context.Context, publish func(bool)) error {
			count := liveCount.Add(1)
			defer liveCount.Add(-1)
			for {
				peak := peakCount.Load()
				if count <= peak || peakCount.CompareAndSwap(peak, count) {
					break
				}
			}
			publish(false)
			<-ctx.Done()
			return ctx.Err()
		}
		for generation := uint64(1); generation <= 1000; generation += 1 {
			client.stateLock.Lock()
			client.manualHostsVersion = generation
			client.stateLock.Unlock()
			deadline := time.Now().Add(time.Hour)
			if client.startDnsPublication(extenderManualDnsPublication, generation, deadline, work) == nil ||
				client.startDnsPublication(extenderBootstrapDnsPublication, generation, deadline, work) == nil {
				t.Fatalf("generation %d: a publication did not start", generation)
			}
			synctest.Wait()
			client.stateLock.Lock()
			publicationCount := len(client.dnsPublicationKVs)
			client.stateLock.Unlock()
			if 2 < publicationCount || 2 < liveCount.Load() {
				t.Fatalf("generation %d: %d publications held and %d resolving, want at most one of each kind", generation, publicationCount, liveCount.Load())
			}
		}
		cancel()
		client.dnsWorkers.Wait()
		if peak := peakCount.Load(); 2 < peak {
			t.Fatalf("%d resolutions ran at once, want at most 2", peak)
		}
	})
}

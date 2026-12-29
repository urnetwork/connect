package connect

// Helpers of the control plane's scratch memory bounds
// (memory_bound_scratch_control_test.go).
//
// Each test runs its body in a fresh process of this test binary, the iOS
// packet tunnel's stand-in, against a fake platform served from the test's own
// process over loopback TLS (h2). So the measuring process holds the device
// side alone: no server goroutine, buffer or allocation is counted, and the
// only other goroutines are the testing framework's and glog's flush daemon.
//
// The two processes meet at an explicit barrier, over two pipes: the child
// asks the platform to hold every request to one path, waits until a given
// number of them are held, measures, and asks the platform to release them.
// Nothing sleeps or polls.
//
// Two measures:
//   - per operation: the bytes the process allocates for each of k operations
//     run one after the other (runtime.MemStats.TotalAlloc), and their call
//     sites from the heap profile, sampled at every allocation in the child
//     (-test.memprofilerate=1);
//   - in flight: what n operations held at the platform retain beyond the
//     baseline, after two collections: the live heap
//     (/gc/heap/live:bytes), the goroutine stacks
//     (/memory/classes/heap/stacks:bytes) and the goroutines.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect/protocol"
)

// The iOS packet tunnel's device target and Go soft limit, 32/32 (sdk
// iosPacketTunnelMemoryTargetByteCount, owner 2026-12-17). The tunnel sets the
// limit as the process memory budget (sdk SetMemoryLimit) before it builds its
// device, so every default that scales with MemoryBudget takes it.
const memoryBoundScratchControlIosTargetByteCount ByteCount = 32 * 1024 * 1024

// The iOS device's connect ledger (sdk deviceLocalTransferMemory.dialBudget,
// the target over 32, 1 MiB at 32 MiB): its carrier dials and the API work of
// its strategy (ClientStrategy.SetResponseBodyBudget), the requests, the
// operations and the answers they read together at most half of it
// (net_http_api_memory.go).
const memoryBoundScratchControlIosConnectLedgerByteCount ByteCount = 1024 * 1024

// What a measure may move with nothing of the operations in it. Two
// baselines taken one after the other, each after two collections, differed
// by at most 84 KB in the 60 in-flight measures of these tests' last ten runs
// (logged as noise): the previous round's request goroutines finish and their
// stacks go back to the stack pool, which the stacks metric still counts, and
// the runtime allocates between them. 128 KiB is that and a margin of about
// two goroutines' grown stacks.
const memoryBoundScratchControlAllowanceByteCount int64 = 128 * 1024

// The goroutines of one new API connection: net/http's dial
// (Transport.startDialConnForLocked), its TLS handshake
// (utls UConn.handshakeContext) and, once up, its HTTP/2 reader
// (http2 Transport.newClientConn), 3 (the creators of the goroutines a
// measure gained). Charged apart from the operations: a dial holds its
// handshake's charge (ApiTlsHandshakeMemoryByteCount) when the share grants
// it, else it dials past the share on its route's handshake turn, one at a
// time, so a measure holds at most one such dial on the fixture's one route,
// a strategy's second connection, in either measure.
const memoryBoundScratchControlDialGoroutineCount = 3

// The platform's address and the root of its certificate, for the child.
const memoryBoundScratchControlApiUrlEnv = "URNETWORK_TEST_MEMORY_BOUND_SCRATCH_CONTROL_API_URL"
const memoryBoundScratchControlRootPemEnv = "URNETWORK_TEST_MEMORY_BOUND_SCRATCH_CONTROL_ROOT_PEM"

// The barrier pipes of the child (exec.Cmd.ExtraFiles): the platform's replies
// come in on the first, the child's commands go out on the second.
const memoryBoundScratchControlReplyFd = 3
const memoryBoundScratchControlCommandFd = 4

// The API share of the iOS device's connect ledger
// (ResponseBodyLedgerFraction, half): 512 KiB.
func memoryBoundScratchControlShareByteCount() ByteCount {
	settings := DefaultClientStrategySettings()
	return ByteCount(float64(memoryBoundScratchControlIosConnectLedgerByteCount) * settings.ResponseBodyLedgerFraction)
}

// How many operations of one kind the iOS device's connect ledger would hold
// at once if each were charged as an API request is
// (ClientStrategySettings.ApiRequestMemoryByteCount, 64 KiB) out of the API
// share of the ledger: 8. The bound of the contract close reports, which are
// no API request: they hold no more goroutines than this many operations
// hold, whatever the demand.
func memoryBoundScratchControlInFlightBound() int {
	return max(1, int(memoryBoundScratchControlShareByteCount()/DefaultClientStrategySettings().ApiRequestMemoryByteCount))
}

// How many API requests the iOS device's connect ledger lets run at once: the
// requests' concurrency limit (ClientStrategySettings
// ApiRequestConcurrencyLedgerMultiple), 32. A request, and a window's
// discovery, is counted in the API share and never waits for it (owner
// 2026-12-19: count all, limit the big), so the limit, not the share, bounds
// them, each holding a slot. Those whose answers may be large, a discovery
// among them, are fewer (memoryBoundScratchControlDiscoveryBound).
func memoryBoundScratchControlRequestBound() int {
	return DefaultClientStrategySettings().apiRequestMaxCount(memoryBoundScratchControlIosConnectLedgerByteCount)
}

// How many discoveries the iOS device's connect ledger lets run at once: the
// places of the requests whose answers may be large
// (net_http_answer_places.go), 8.
func memoryBoundScratchControlDiscoveryBound() int {
	return max(1, int(memoryBoundScratchControlShareByteCount()/DefaultClientStrategySettings().ResponseBodyReserveByteCount))
}

// How many exit setups the iOS device's connect ledger admits at once: their
// room, the API share's size, over ExitSetupMemoryByteCount: 1.
func memoryBoundScratchControlExitSetupBound() int {
	return max(1, int(memoryBoundScratchControlShareByteCount()/DefaultApiMultiClientGeneratorSettings().ExitSetupMemoryByteCount))
}

// The fake platform's answers.
type memoryBoundScratchControlPlatformSettings struct {
	// providers in each discovery answer
	providerCount int
}

// The fake platform, in the test's own process: the api routes the iOS
// device's control plane calls, and a hold on one path for the barrier.
type memoryBoundScratchControlPlatform struct {
	t        *testing.T
	settings memoryBoundScratchControlPlatformSettings
	server   *httptest.Server

	stateLock   sync.Mutex
	holdPath    string
	release     chan struct{}
	heldCount   int
	heldChanged chan struct{}
}

func newMemoryBoundScratchControlPlatform(t *testing.T, settings memoryBoundScratchControlPlatformSettings) *memoryBoundScratchControlPlatform {
	t.Helper()
	platform := &memoryBoundScratchControlPlatform{
		t:           t,
		settings:    settings,
		release:     make(chan struct{}),
		heldChanged: make(chan struct{}),
	}
	platform.server = httptest.NewUnstartedServer(platform)
	platform.server.EnableHTTP2 = true
	platform.server.StartTLS()
	return platform
}

func (self *memoryBoundScratchControlPlatform) rootPem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: self.server.Certificate().Raw}))
}

// Holds every later request to path until release, or with a path that ends
// in "/", every later request under it.
func (self *memoryBoundScratchControlPlatform) hold(path string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holdPath = path
	self.heldCount = 0
}

// Waits until count requests are held, or ctx ends.
func (self *memoryBoundScratchControlPlatform) waitHeld(ctx context.Context, count int) bool {
	for {
		self.stateLock.Lock()
		heldCount, changed := self.heldCount, self.heldChanged
		self.stateLock.Unlock()
		if count <= heldCount {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// Answers every held request and holds no more. Returns how many were held.
func (self *memoryBoundScratchControlPlatform) releaseHeld() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	close(self.release)
	self.release = make(chan struct{})
	self.holdPath = ""
	return self.heldCount
}

func (self *memoryBoundScratchControlPlatform) close() {
	self.releaseHeld()
	self.server.Close()
}

// Serves the child's barrier commands until it closes its end: "hold <path>",
// "wait <count>" and "release".
func (self *memoryBoundScratchControlPlatform) serveCommands(ctx context.Context, commands io.Reader, replies io.Writer) {
	scanner := bufio.NewScanner(commands)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		reply := "error"
		switch {
		case len(fields) == 2 && fields[0] == "hold":
			self.hold(fields[1])
			reply = "ok"
		case len(fields) == 2 && fields[0] == "wait":
			if count, err := strconv.Atoi(fields[1]); err == nil && self.waitHeld(ctx, count) {
				reply = "held " + fields[1]
			}
		case len(fields) == 1 && fields[0] == "release":
			reply = fmt.Sprintf("released %d", self.releaseHeld())
		}
		if _, err := io.WriteString(replies, reply+"\n"); err != nil {
			return
		}
	}
}

func (self *memoryBoundScratchControlPlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	release := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		held := self.holdPath == r.URL.Path ||
			(strings.HasSuffix(self.holdPath, "/") && strings.HasPrefix(r.URL.Path, self.holdPath))
		if self.holdPath == "" || !held {
			return nil
		}
		self.heldCount += 1
		close(self.heldChanged)
		self.heldChanged = make(chan struct{})
		return self.release
	}()
	if release != nil {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	writeJson := func(value any) {
		body, err := json.Marshal(value)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// the platform's front sends each answer's length
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}
	switch {
	case r.URL.Path == "/hello":
		writeJson(map[string]string{"client_address": "192.0.2.10"})
	case r.Method == http.MethodPost && r.URL.Path == "/network/auth-client":
		io.Copy(io.Discard, r.Body)
		writeJson(&AuthNetworkClientResult{ByClientJwt: memoryBoundScratchControlJwt(NewId())})
	case r.Method == http.MethodPost && r.URL.Path == "/network/remove-client":
		io.Copy(io.Discard, r.Body)
		writeJson(&RemoveNetworkClientResult{})
	case r.Method == http.MethodPost && r.URL.Path == "/network/find-providers2":
		io.Copy(io.Discard, r.Body)
		writeJson(memoryBoundScratchControlProviders(self.settings.providerCount))
	case r.Method == http.MethodPost && r.URL.Path == "/connect/control":
		result, err := self.control(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJson(result)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/key/"):
		publicKey := make([]byte, 32)
		for i := range publicKey {
			publicKey[i] = byte(i + 1)
		}
		writeJson(&GetClientKeyResult{PublicKey: publicKey})
	default:
		http.NotFound(w, r)
	}
}

// Grants every contract a control pack asks for, as the platform does when
// the payer has balance, and acknowledges every other control (a provide, a
// client key) with an empty pack.
func (self *memoryBoundScratchControlPlatform) control(r *http.Request) (*ConnectControlResult, error) {
	var args ConnectControlArgs
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		return nil, err
	}
	byJwt, err := ParseByJwtUnverified(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return nil, err
	}
	packBytes, err := base64.StdEncoding.DecodeString(args.Pack)
	if err != nil {
		return nil, err
	}
	pack := &protocol.Pack{}
	if err := ProtoUnmarshal(packBytes, pack); err != nil {
		return nil, err
	}
	resultPack := &protocol.Pack{}
	defer func() {
		for _, frame := range resultPack.Frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	}()
	for _, frame := range pack.Frames {
		if frame.MessageType != protocol.MessageType_TransferCreateContract {
			continue
		}
		createContract := &protocol.CreateContract{}
		if err := ProtoUnmarshal(frame.MessageBytes, createContract); err != nil {
			return nil, err
		}
		storedContractBytes, err := ProtoMarshal(&protocol.StoredContract{
			ContractId:        NewId().Bytes(),
			TransferByteCount: createContract.TransferByteCount,
			SourceId:          byJwt.ClientId.Bytes(),
			DestinationId:     createContract.DestinationId,
		})
		if err != nil {
			return nil, err
		}
		resultFrame, err := ToFrame(&protocol.CreateContractResult{
			Contract: &protocol.Contract{
				StoredContractBytes: storedContractBytes,
				ProvideMode:         protocol.ProvideMode_Network,
			},
		}, DefaultProtocolVersion)
		MessagePoolReturn(storedContractBytes)
		if err != nil {
			return nil, err
		}
		resultPack.Frames = append(resultPack.Frames, resultFrame)
	}
	resultPackBytes, err := ProtoMarshal(resultPack)
	if err != nil {
		return nil, err
	}
	defer MessagePoolReturn(resultPackBytes)
	return &ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(resultPackBytes)}, nil
}

// A discovery answer of count providers, each with the fields the platform
// fills for a located public exit. Every name and id is synthetic.
func memoryBoundScratchControlProviders(count int) *FindProviders2Result {
	providers := make([]*FindProvidersProvider, 0, count)
	for i := range count {
		countryLocationId, regionLocationId, cityLocationId := NewId(), NewId(), NewId()
		providers = append(providers, &FindProvidersProvider{
			ClientId:                   NewId(),
			EstimatedBytesPerSecond:    ByteCount(1024 * 1024 * (i + 1)),
			HasEstimatedBytesPerSecond: true,
			Tier:                       i % 3,
			Location: &ProviderLocation{
				Country:           "Synthetic Country",
				CountryCode:       "zz",
				Region:            "Synthetic Region",
				City:              fmt.Sprintf("Synthetic City %d", i),
				CountryLocationId: &countryLocationId,
				RegionLocationId:  &regionLocationId,
				CityLocationId:    &cityLocationId,
				RegionCoordinates: &LocationCoordinates{Lat: 10.5, Lon: 20.25},
				CityCoordinates:   &LocationCoordinates{Lat: 10.75, Lon: 20.5},
			},
			IpFamily: IpFamilyDualstack,
		})
	}
	return &FindProviders2Result{Providers: providers}
}

// A credential for clientId, as the platform mints one. Unsigned for the test:
// the device reads it unverified (ParseByJwtUnverified).
func memoryBoundScratchControlJwt(clientId Id) string {
	byJwt, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
		"user_id":    NewId().String(),
		"network_id": NewId().String(),
		"client_id":  clientId.String(),
	}).SignedString([]byte("memory-bound-test-only"))
	if err != nil {
		panic(err)
	}
	return byJwt
}

// The device side of the platform, in the child.
type memoryBoundScratchControlRemote struct {
	t        *testing.T
	apiUrl   string
	rootCas  *x509.CertPool
	commands *os.File
	replies  *bufio.Reader
}

// In the test's own process: starts the fake platform, runs the calling test
// alone in a fresh process of this test binary with the platform's address
// and the barrier pipes, serves the child's barrier commands, logs the child's
// output and returns nil. In the child: returns the device side of the
// platform, and the test body runs. The child samples the call site of every
// allocation (-test.memprofilerate=1) and takes the iOS process memory budget.
func memoryBoundScratchControlInChild(t *testing.T, settings memoryBoundScratchControlPlatformSettings) *memoryBoundScratchControlRemote {
	t.Helper()
	if root := os.Getenv(allocationCountRootEnv); root != "" {
		if root != t.Name() {
			t.Fatalf("memory bound child selected %q, running %q", root, t.Name())
		}
		rootCas := x509.NewCertPool()
		if !rootCas.AppendCertsFromPEM([]byte(os.Getenv(memoryBoundScratchControlRootPemEnv))) {
			t.Fatal("the platform's root did not parse")
		}
		previousBudget := MemoryBudget()
		SetMemoryBudget(memoryBoundScratchControlIosTargetByteCount)
		t.Cleanup(func() {
			SetMemoryBudget(previousBudget)
		})
		return &memoryBoundScratchControlRemote{
			t:        t,
			apiUrl:   os.Getenv(memoryBoundScratchControlApiUrlEnv),
			rootCas:  rootCas,
			commands: os.NewFile(memoryBoundScratchControlCommandFd, "memory bound commands"),
			replies:  bufio.NewReader(os.NewFile(memoryBoundScratchControlReplyFd, "memory bound replies")),
		}
	}

	platform := newMemoryBoundScratchControlPlatform(t, settings)
	defer platform.close()
	replyRead, replyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	commandRead, commandWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bodyTimeout := 3 * time.Minute
	if deadline, ok := t.Deadline(); ok {
		bodyTimeout = min(bodyTimeout, time.Until(deadline)-10*time.Second)
	}
	if bodyTimeout <= 0 {
		t.Fatal("the memory bound child has no remaining budget")
	}
	ctx, cancel := context.WithTimeout(t.Context(), bodyTimeout+5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable,
		"-test.run=^"+regexp.QuoteMeta(t.Name())+"$",
		"-test.v",
		"-test.count=1",
		"-test.memprofilerate=1",
		"-test.timeout="+bodyTimeout.String(),
	)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, allocationCountRootEnv+"=") &&
			!strings.HasPrefix(entry, memoryBoundScratchControlApiUrlEnv+"=") &&
			!strings.HasPrefix(entry, memoryBoundScratchControlRootPemEnv+"=") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env,
		allocationCountRootEnv+"="+t.Name(),
		memoryBoundScratchControlApiUrlEnv+"="+platform.server.URL,
		memoryBoundScratchControlRootPemEnv+"="+platform.rootPem(),
	)
	command.ExtraFiles = []*os.File{replyRead, commandWrite}
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	replyRead.Close()
	commandWrite.Close()
	serveCtx, serveCancel := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer replyWrite.Close()
		platform.serveCommands(serveCtx, commandRead, replyWrite)
	}()
	waitErr := command.Wait()
	serveCancel()
	commandRead.Close()
	<-served
	t.Logf("child:\n%s", output.String())
	if waitErr != nil || !strings.Contains(output.String(), "--- PASS: "+t.Name()) {
		t.Fatalf("memory bound child %s: %v", t.Name(), waitErr)
	}
	return nil
}

func (self *memoryBoundScratchControlRemote) call(command string) string {
	self.t.Helper()
	if _, err := io.WriteString(self.commands, command+"\n"); err != nil {
		self.t.Fatalf("barrier command %q: %v", command, err)
	}
	reply, err := self.replies.ReadString('\n')
	if err != nil {
		self.t.Fatalf("barrier reply to %q: %v", command, err)
	}
	return strings.TrimSpace(reply)
}

func (self *memoryBoundScratchControlRemote) hold(path string) {
	self.t.Helper()
	if reply := self.call("hold " + path); reply != "ok" {
		self.t.Fatalf("hold %s: %s", path, reply)
	}
}

func (self *memoryBoundScratchControlRemote) waitHeld(count int) {
	self.t.Helper()
	if reply := self.call(fmt.Sprintf("wait %d", count)); reply != fmt.Sprintf("held %d", count) {
		self.t.Fatalf("wait for %d held: %s", count, reply)
	}
}

// Releases the held requests and returns how many were held.
func (self *memoryBoundScratchControlRemote) release() int {
	self.t.Helper()
	reply := self.call("release")
	heldCount, err := strconv.Atoi(strings.TrimPrefix(reply, "released "))
	if !strings.HasPrefix(reply, "released ") || err != nil {
		self.t.Fatalf("release: %s", reply)
	}
	return heldCount
}

// What the child's process holds and has allocated, after two collections.
type memoryBoundScratchControlSample struct {
	allocatedByteCount uint64
	allocatedCount     uint64
	liveHeapByteCount  int64
	stackByteCount     int64
	goroutineCount     int
}

func readMemoryBoundScratchControlSample() memoryBoundScratchControlSample {
	runtime.GC()
	runtime.GC()
	samples := []metrics.Sample{
		{Name: "/gc/heap/live:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
	}
	metrics.Read(samples)
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return memoryBoundScratchControlSample{
		allocatedByteCount: stats.TotalAlloc,
		allocatedCount:     stats.Mallocs,
		liveHeapByteCount:  int64(samples[0].Value.Uint64()),
		stackByteCount:     int64(samples[1].Value.Uint64()),
		goroutineCount:     runtime.NumGoroutine(),
	}
}

// One stack's allocations in the heap profile, leaf first.
type memoryBoundScratchControlProfileRecord struct {
	byteCount int64
	functions []string
}

// The child's heap profile by stack, every allocation since the process
// started, read after two collections. Reading it allocates; the sites leave
// those allocations out by their frames.
func readMemoryBoundScratchControlProfile(t *testing.T) map[string]*memoryBoundScratchControlProfileRecord {
	t.Helper()
	runtime.GC()
	runtime.GC()
	var buffer bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&buffer, 1); err != nil {
		t.Fatal(err)
	}
	records := map[string]*memoryBoundScratchControlProfileRecord{}
	var current *memoryBoundScratchControlProfileRecord
	readFrames := false
	for _, line := range strings.Split(buffer.String(), "\n") {
		if strings.HasPrefix(line, "# runtime.MemStats") {
			break
		}
		if strings.HasPrefix(line, "#\t") {
			if current != nil && readFrames {
				// "#", pc, function+offset, file:line
				fields := strings.Split(line, "\t")
				if 3 <= len(fields) {
					function, _, _ := strings.Cut(fields[2], "+0x")
					current.functions = append(current.functions, function)
				}
			}
			continue
		}
		header, stack, ok := strings.Cut(line, " @ ")
		if !ok || strings.HasPrefix(line, "heap profile:") {
			current = nil
			continue
		}
		// "inuse objects: inuse bytes [alloc objects: alloc bytes]"
		open, end := strings.Index(header, "["), strings.Index(header, "]")
		if open < 0 || end < open {
			current = nil
			continue
		}
		_, allocBytes, _ := strings.Cut(header[open+1:end], ": ")
		byteCount, err := strconv.ParseInt(strings.TrimSpace(allocBytes), 10, 64)
		if err != nil {
			current = nil
			continue
		}
		// a stack has a bucket for each allocation size
		if existing, ok := records[stack]; ok {
			existing.byteCount += byteCount
			current, readFrames = existing, false
		} else {
			current = &memoryBoundScratchControlProfileRecord{byteCount: byteCount}
			records[stack] = current
			readFrames = true
		}
	}
	return records
}

// A call site's share of the operations' allocations.
type memoryBoundScratchControlSite struct {
	name      string
	byteCount int64
}

// The allocations between two profiles by call site, most first: the
// innermost connect frame (connectSites) and the innermost frame outside the
// runtime (leafSites). The profiles' own reading is left out.
func memoryBoundScratchControlSites(
	before map[string]*memoryBoundScratchControlProfileRecord,
	after map[string]*memoryBoundScratchControlProfileRecord,
) (connectSites []memoryBoundScratchControlSite, leafSites []memoryBoundScratchControlSite, byteCount int64) {
	connectByteCounts := map[string]int64{}
	leafByteCounts := map[string]int64{}
	for stack, record := range after {
		delta := record.byteCount
		if previous, ok := before[stack]; ok {
			delta -= previous.byteCount
		}
		if delta <= 0 {
			continue
		}
		if slices.ContainsFunc(record.functions, func(function string) bool {
			return strings.HasPrefix(function, "runtime/pprof.") ||
				strings.Contains(function, "readMemoryBoundScratchControlProfile") ||
				strings.Contains(function, "readMemoryBoundScratchControlSample")
		}) {
			continue
		}
		byteCount += delta
		connectSite := ""
		leafSite := ""
		for _, function := range record.functions {
			if leafSite == "" && !strings.HasPrefix(function, "runtime.") && !strings.HasPrefix(function, "internal/") {
				leafSite = function
			}
			if connectSite == "" && strings.HasPrefix(function, "github.com/urnetwork/connect.") {
				connectSite = strings.TrimPrefix(function, "github.com/urnetwork/connect.")
			}
		}
		if leafSite == "" {
			leafSite = "(runtime)"
		}
		if connectSite == "" {
			connectSite = "(no connect frame) " + leafSite
		}
		connectByteCounts[connectSite] += delta
		leafByteCounts[leafSite] += delta
	}
	sorted := func(byteCounts map[string]int64) []memoryBoundScratchControlSite {
		sites := []memoryBoundScratchControlSite{}
		for name, siteByteCount := range byteCounts {
			sites = append(sites, memoryBoundScratchControlSite{name: name, byteCount: siteByteCount})
		}
		slices.SortFunc(sites, func(a memoryBoundScratchControlSite, b memoryBoundScratchControlSite) int {
			if a.byteCount != b.byteCount {
				if a.byteCount < b.byteCount {
					return 1
				}
				return -1
			}
			return strings.Compare(a.name, b.name)
		})
		return sites
	}
	return sorted(connectByteCounts), sorted(leafByteCounts), byteCount
}

// One operation's allocation, averaged over count runs.
type memoryBoundScratchControlPerOperation struct {
	count           int
	byteCount       int64
	allocationCount int64
	// what the operations reserved from the ledger, per operation
	chargedByteCount int64
	// the heap profile's bytes per operation, which sample every allocation
	// but those of the tiny allocator that fit a block already sampled
	profiledByteCount int64
	connectSites      []memoryBoundScratchControlSite
	leafSites         []memoryBoundScratchControlSite
}

// Has the runtime make more threads than it can run goroutines at once, and
// leaves them idle. A thread that stands still in a system call on a busy
// machine makes the runtime start another; without an idle one it allocates it
// (5-6 KB), in whatever window that happens.
func memoryBoundScratchControlStartThreads() {
	count := 2 * runtime.GOMAXPROCS(0)
	var held, done sync.WaitGroup
	held.Add(count)
	release := make(chan struct{})
	for range count {
		done.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			held.Done()
			<-release
		})
	}
	// every goroutine holds a thread of its own
	held.Wait()
	close(release)
	done.Wait()
}

// Runs op once to warm its connections and caches, then count times one after
// the other, and measures what the runs allocated. reserved reads the
// cumulative bytes the operations' ledger reserved.
func measureMemoryBoundScratchControlPerOperation(
	t *testing.T,
	count int,
	reserved func() int64,
	op func(i int),
) memoryBoundScratchControlPerOperation {
	t.Helper()
	memoryBoundScratchControlStartThreads()
	op(-1)
	profileBefore := readMemoryBoundScratchControlProfile(t)
	reservedBefore := reserved()
	before := readMemoryBoundScratchControlSample()
	for i := range count {
		op(i)
	}
	// the counters as the runs end. A sample's collections and metrics read
	// allocate for themselves (metrics.Read 80 B each call, a collection's
	// mark worker a sudog, a thread it wakes an M), so the before sample reads
	// them after its own, and they are read here before any.
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	reservedAfter := reserved()
	profileAfter := readMemoryBoundScratchControlProfile(t)
	connectSites, leafSites, profiledByteCount := memoryBoundScratchControlSites(profileBefore, profileAfter)
	divide := func(sites []memoryBoundScratchControlSite) []memoryBoundScratchControlSite {
		for i := range sites {
			sites[i].byteCount /= int64(count)
		}
		return sites
	}
	return memoryBoundScratchControlPerOperation{
		count:             count,
		byteCount:         int64(after.TotalAlloc-before.allocatedByteCount) / int64(count),
		allocationCount:   int64(after.Mallocs-before.allocatedCount) / int64(count),
		chargedByteCount:  (reservedAfter - reservedBefore) / int64(count),
		profiledByteCount: profiledByteCount / int64(count),
		connectSites:      divide(connectSites),
		leafSites:         divide(leafSites),
	}
}

func (self memoryBoundScratchControlPerOperation) log(t *testing.T, name string) {
	t.Helper()
	lines := []string{fmt.Sprintf(
		"memory bound scratch control %s per op: %d B allocated in %d allocations, charged %d B (profiled %d B, %d runs)",
		name, self.byteCount, self.allocationCount, self.chargedByteCount, self.profiledByteCount, self.count,
	)}
	for i, site := range self.connectSites {
		if i == 8 {
			break
		}
		lines = append(lines, fmt.Sprintf("  connect site %d: %d B %s", i+1, site.byteCount, site.name))
	}
	for i, site := range self.leafSites {
		if i == 8 {
			break
		}
		lines = append(lines, fmt.Sprintf("  leaf site %d: %d B %s", i+1, site.byteCount, site.name))
	}
	t.Log(strings.Join(lines, "\n"))
}

// What count operations held at the platform retain beyond the baseline.
type memoryBoundScratchControlInFlight struct {
	count int
	// of them, the operations the ledger admitted, which reached the
	// platform; the rest waited in admission
	admittedCount  int
	heapByteCount  int64
	stackByteCount int64
	goroutineCount int
	// what the ledger holds for them at the barrier
	chargedByteCount int64
	// two baselines' difference, with nothing in flight
	noiseByteCount int64
}

func (self memoryBoundScratchControlInFlight) byteCount() int64 {
	return self.heapByteCount + self.stackByteCount
}

// Operations of one kind held in flight at once.
type memoryBoundScratchControlInFlightOperations struct {
	name string
	// the platform holds every request to path
	path string
	// requests an admitted operation has held at the platform
	heldPerOperation int
	// how many the device lets run at once: the requests' concurrency limit
	// for a request or a discovery, the setups' room for an exit's setup
	admittedCount int
	// reads what the operations' ledger holds, admitted and counted
	charged func() int64
	// waits until n operations wait in admission
	waitQueued func(n int)
	// starts operation i on a caller goroutine of its own, which runs it once
	// ready closes and stays until measured closes
	// (memoryBoundScratchControlCall)
	start func(i int, ready <-chan struct{}, measured <-chan struct{})
	// joins the operations
	join func()
}

// The frames of 1 KiB that a caller who stays keeps on its stack: a
// quarter of 64 KiB and more, so no collection shrinks it. As many again, once
// before the baseline, grow it to that size, which has room for all that a caller
// does itself. So the callers' stacks are the same in the baseline and in the
// measure. Production's callers (a window's expansion, an exit's setup) are the
// owner's goroutines, whose stacks are theirs.
const memoryBoundScratchControlStayingCallerFrameCount = 20

// Parks a caller until ready closes, runs its operation, and keeps the caller until
// measured closes, also when the operation is another goroutine's by then: a caller
// that ended would take its stack out of the measure.
func memoryBoundScratchControlCall(ready <-chan struct{}, measured <-chan struct{}, operation func()) {
	memoryBoundScratchControlOnFrames(memoryBoundScratchControlStayingCallerFrameCount, func() {
		memoryBoundScratchControlOnFrames(memoryBoundScratchControlStayingCallerFrameCount, func() {})
		<-ready
		operation()
		<-measured
	})
}

//go:noinline
func memoryBoundScratchControlOnFrames(count int, run func()) byte {
	var frame [1024]byte
	frame[count%len(frame)] = byte(count)
	if 0 < count {
		return frame[0] + memoryBoundScratchControlOnFrames(count-1, run)
	}
	run()
	return frame[0]
}

// How many ended goroutines the runtime keeps for one processor at most, for the
// next ones to start.
const memoryBoundScratchControlSpareGoroutineCount = 64

// A sample of what is held, in which the stacks of ended goroutines are none of it:
// how many the runtime keeps is a matter of timing. As many goroutines of the
// sample take them, in every sample the same number.
func readMemoryBoundScratchControlHeldSample() memoryBoundScratchControlSample {
	var started, ended sync.WaitGroup
	started.Add(memoryBoundScratchControlSpareGoroutineCount)
	ended.Add(memoryBoundScratchControlSpareGoroutineCount)
	sampled := make(chan struct{})
	for range memoryBoundScratchControlSpareGoroutineCount {
		go func() {
			defer ended.Done()
			started.Done()
			<-sampled
		}()
	}
	started.Wait()
	sample := readMemoryBoundScratchControlSample()
	close(sampled)
	ended.Wait()
	return sample
}

// The stack a caller of an in-flight operation reaches before it parks, in
// frames of 1 KiB: 24, so its goroutine's stack has grown to the 32-KiB span
// an operation's caller descends to (its arguments' JSON, the strategy's
// rate limit and admission) before the baseline, and the measure is the
// operations' own. Production's callers (a window's expansion, an exit's
// setup) are the owner's goroutines, whose stacks are theirs; a fresh caller
// parked shallow grew its stack inside the measure, up to 16 KiB more a
// waiting caller (MintInFlight failed 16 of 30 runs on it at the 1-MiB
// connect ledger, 24 waiting).
const memoryBoundScratchControlCallerStackFrameCount = 24

// Parks a caller until ready closes, inside frames that hold
// memoryBoundScratchControlCallerStackFrameCount KiB of its stack, so its
// stack has grown to its working size before the baseline and the
// collections of the measure leave it there (a goroutine using a quarter of
// its stack or more is not shrunk).
func memoryBoundScratchControlParkCaller(ready <-chan struct{}) {
	memoryBoundScratchControlParkCallerFrame(ready, memoryBoundScratchControlCallerStackFrameCount)
}

//go:noinline
func memoryBoundScratchControlParkCallerFrame(ready <-chan struct{}, depth int) byte {
	var frame [1024]byte
	frame[depth%len(frame)] = byte(depth)
	if 0 < depth {
		return frame[0] + memoryBoundScratchControlParkCallerFrame(ready, depth-1)
	}
	<-ready
	return frame[0]
}

// Holds at the platform every request to the operations' path, starts count
// of them, waits until the device has let run what it admits at once, each
// with its requests held, and the rest wait in admission, measures, releases
// them and joins the operations.
//
// Each operation runs on a caller goroutine, which the test parks before the
// baseline and keeps until the measure is over, so its stack and its count are in
// both: an operation past what the device lets run at once waits in admission
// holding nothing but its caller (net_http_api_memory.go). An operation that hands
// its request to a goroutine of the api (a contract request) has its caller end
// there.
func (self *memoryBoundScratchControlRemote) measureInFlight(
	operations memoryBoundScratchControlInFlightOperations,
	count int,
) memoryBoundScratchControlInFlight {
	self.t.Helper()
	admittedCount := min(count, operations.admittedCount)
	self.hold(operations.path)
	ready, measured := make(chan struct{}), make(chan struct{})
	for i := range count {
		operations.start(i, ready, measured)
	}
	first := readMemoryBoundScratchControlHeldSample()
	before := readMemoryBoundScratchControlHeldSample()
	close(ready)
	self.waitHeld(admittedCount * operations.heldPerOperation)
	operations.waitQueued(count - admittedCount)
	during := readMemoryBoundScratchControlHeldSample()
	chargedByteCount := operations.charged()
	close(measured)
	// no request beyond the admitted operations' own reached the platform
	// while they were measured: the measure is theirs alone
	if heldCount := self.release(); heldCount != admittedCount*operations.heldPerOperation {
		self.t.Errorf("%d requests held for %d operations admitted of %d, %d each", heldCount, admittedCount, count, operations.heldPerOperation)
	}
	operations.join()
	inFlight := newMemoryBoundScratchControlInFlight(count, first, before, during, chargedByteCount)
	inFlight.admittedCount = admittedCount
	return inFlight
}

// What count operations retain at during beyond before, and the noise between
// the two baselines first and before.
func newMemoryBoundScratchControlInFlight(
	count int,
	first memoryBoundScratchControlSample,
	before memoryBoundScratchControlSample,
	during memoryBoundScratchControlSample,
	chargedByteCount int64,
) memoryBoundScratchControlInFlight {
	noise := (before.liveHeapByteCount + before.stackByteCount) - (first.liveHeapByteCount + first.stackByteCount)
	return memoryBoundScratchControlInFlight{
		count:            count,
		admittedCount:    count,
		heapByteCount:    during.liveHeapByteCount - before.liveHeapByteCount,
		stackByteCount:   during.stackByteCount - before.stackByteCount,
		goroutineCount:   during.goroutineCount - before.goroutineCount,
		chargedByteCount: chargedByteCount,
		noiseByteCount:   max(noise, -noise),
	}
}

// Measures one operation in flight and then count, logs both, and checks the
// count against the ledger and the budget-derived bound.
func (self *memoryBoundScratchControlRemote) checkInFlight(
	operations memoryBoundScratchControlInFlightOperations,
	count int,
) (one memoryBoundScratchControlInFlight, many memoryBoundScratchControlInFlight) {
	self.t.Helper()
	// one processor, as a test that counts allocations has (allocationsInFreshProcess):
	// for each one the runtime keeps stacks of its own for goroutines to come
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	// a new API connection can land in either measure: a route's dial the
	// warm operation left in flight, or one the strategy makes past the
	// share on its route's handshake turn. One operation is measured twice
	// and the measure with fewer goroutines is the operation's own
	one = self.measureInFlight(operations, 1)
	if again := self.measureInFlight(operations, 1); again.goroutineCount < one.goroutineCount {
		one = again
	}
	many = self.measureInFlight(operations, count)
	memoryBoundScratchControlCheckInFlight(self.t, operations.name, operations.admittedCount, one, many)
	return
}

// Logs one operation in flight and many, and checks the many against what
// their ledger holds and against the budget-derived bound, scaled by the
// goroutines one holds.
func memoryBoundScratchControlCheckInFlight(
	t *testing.T,
	name string,
	bound int,
	one memoryBoundScratchControlInFlight,
	many memoryBoundScratchControlInFlight,
) {
	t.Helper()
	t.Logf(
		"memory bound scratch control %s in flight: at 1 heap %d B stack %d B goroutines %d charged %d B; at %d (%d admitted) heap %d B stack %d B (%d B per admitted op) goroutines %d charged %d B; noise %d B; budget-derived bound %d ops, %d goroutines",
		name,
		one.heapByteCount, one.stackByteCount, one.goroutineCount, one.chargedByteCount,
		many.count, many.admittedCount, many.heapByteCount, many.stackByteCount, many.byteCount()/int64(max(1, many.admittedCount)), many.goroutineCount, many.chargedByteCount,
		max(one.noiseByteCount, many.noiseByteCount),
		bound, bound*max(1, one.goroutineCount),
	)
	if limit := many.chargedByteCount + memoryBoundScratchControlAllowanceByteCount; limit < many.byteCount() {
		t.Errorf(
			"%d %s in flight retain %d B (heap %d, stacks %d), past the %d B their ledger holds and the %d B allowance",
			many.count, name, many.byteCount(), many.heapByteCount, many.stackByteCount,
			many.chargedByteCount, memoryBoundScratchControlAllowanceByteCount,
		)
	}
	if limit := bound*max(1, one.goroutineCount) + 2 + memoryBoundScratchControlDialGoroutineCount; limit < many.goroutineCount {
		t.Errorf(
			"%d %s in flight hold %d goroutines, past the %d of the %d operations the device lets run at once (%d each) and one connection's dial",
			many.count, name, many.goroutineCount, limit-2-memoryBoundScratchControlDialGoroutineCount, bound, one.goroutineCount,
		)
	}
}

// The device's strategy on the iOS settings, reaching the platform, with its
// connect ledger holding the answers it reads, and an api on the device's
// credential.
type memoryBoundScratchControlDevice struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	strategy *ClientStrategy
	ledger   *TransferMemoryBudget
	// notified at each wait for the API share
	queuedChanged *Monitor
	clientId      Id
	byJwt         string
	api           *BringYourApi
}

func newMemoryBoundScratchControlDevice(t *testing.T, remote *memoryBoundScratchControlRemote) *memoryBoundScratchControlDevice {
	t.Helper()
	return newMemoryBoundScratchControlDeviceWithSettings(t, remote, func(*ClientStrategySettings) {})
}

// newMemoryBoundScratchControlDevice with the strategy's settings changed by
// configure.
func newMemoryBoundScratchControlDeviceWithSettings(
	t *testing.T,
	remote *memoryBoundScratchControlRemote,
	configure func(settings *ClientStrategySettings),
) *memoryBoundScratchControlDevice {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientStrategySettings()
	settings.TlsConfig = &tls.Config{RootCAs: remote.rootCas, MinVersion: tls.VersionTLS12}
	// A GET with no answer after its 1-s head start, or any hedgeable request
	// on a route gone silent, sends a copy on another route, which dials it
	// when it has no socket. That copy is a second request with its own cost,
	// and whether it starts before a measure ends is a matter of timing, so
	// the head starts are out of every measure's reach. Production keeps
	// them: a GET the platform holds past a second costs about twice this.
	settings.GetPreferredRouteHedgeDelay = time.Hour
	settings.SilentRouteHedgeDelay = time.Hour
	// each wait for the API share, the barrier of the waits in admission
	queuedChanged := NewMonitor()
	settings.apiMemoryWaitForTest = func() {
		queuedChanged.NotifyAll()
	}
	configure(settings)
	strategy := NewClientStrategy(ctx, settings)
	ledger := NewTransferMemoryBudget(memoryBoundScratchControlIosConnectLedgerByteCount)
	strategy.SetResponseBodyBudget(ledger)
	clientId := NewId()
	byJwt := memoryBoundScratchControlJwt(clientId)
	api := NewBringYourApi(ctx, strategy, remote.apiUrl)
	api.SetByJwt(byJwt)
	t.Cleanup(func() {
		api.Close()
		strategy.Close()
		cancel()
	})
	return &memoryBoundScratchControlDevice{
		t:             t,
		ctx:           ctx,
		cancel:        cancel,
		strategy:      strategy,
		ledger:        ledger,
		queuedChanged: queuedChanged,
		clientId:      clientId,
		byJwt:         byJwt,
		api:           api,
	}
}

// Waits until n operations wait in admission to the device's connect ledger:
// woken at each wait (ClientStrategySettings.apiMemoryWaitForTest), it reads
// the queues of the ledger, of its API share's request slots, of its exit
// setups' room and of the places of the requests with large answers.
func (self *memoryBoundScratchControlDevice) waitQueued(n int) {
	self.t.Helper()
	timeout := time.After(time.Minute)
	share := self.strategy.responseBodyBudget.Load()
	queues := []*TransferMemoryBudget{self.ledger, share.requestSlots, share.setupRoom, self.strategy.responseBodyBudget.answerPlaces}
	for {
		changed := self.queuedChanged.NotifyChannel()
		queuedCount := 0
		for _, queue := range queues {
			if queue == nil {
				continue
			}
			queuedCount += func() int {
				queue.admissionLock.Lock()
				defer queue.admissionLock.Unlock()
				return len(queue.reserveWaiters)
			}()
		}
		if queuedCount == n {
			return
		}
		if n < queuedCount {
			self.t.Fatalf("%d operations wait in admission, want %d", queuedCount, n)
		}
		select {
		case <-changed:
		case <-timeout:
			self.t.Fatalf("%d operations wait in admission after a minute, want %d", queuedCount, n)
		}
	}
}

// The routes of the device's strategy, by description.
func (self *memoryBoundScratchControlDevice) routeDescriptions() []string {
	self.strategy.mutex.Lock()
	defer self.strategy.mutex.Unlock()
	descriptions := []string{}
	for dialer := range self.strategy.dialers {
		descriptions = append(descriptions, dialer.description)
	}
	slices.Sort(descriptions)
	return descriptions
}

// The cumulative bytes the device's connect ledger reserved and counted: what
// it charged (TransferMemoryBudget.Counts, CountedCounts).
func (self *memoryBoundScratchControlDevice) reservedByteCount() int64 {
	reserved, _ := self.ledger.Counts()
	counted, _ := self.ledger.CountedCounts()
	return int64(reserved + counted)
}

// The bytes the device's connect ledger holds now, admitted and counted.
func (self *memoryBoundScratchControlDevice) usedByteCount() int64 {
	return int64(self.ledger.HeldByteCount())
}

// A client of the device on the platform's api control, as the window's
// generator makes one (newClientOob), with settings.
func (self *memoryBoundScratchControlDevice) newClient(t *testing.T, remote *memoryBoundScratchControlRemote, settings *ClientSettings) *Client {
	t.Helper()
	clientId := NewId()
	oob := NewApiOutOfBandControl(self.ctx, self.strategy, memoryBoundScratchControlJwt(clientId), remote.apiUrl)
	client := NewClient(self.ctx, clientId, oob, settings)
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if err := client.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close client: %v", err)
		}
		oob.CloseAndWait(closeCtx)
	})
	return client
}

// Fails when the operation allocates more than it is charged.
func memoryBoundScratchControlCheckPerOperation(t *testing.T, name string, measure memoryBoundScratchControlPerOperation) {
	t.Helper()
	measure.log(t, name)
	if measure.chargedByteCount < measure.byteCount {
		t.Errorf(
			"%s allocates %d B per operation, past the %d B it is charged",
			name, measure.byteCount, measure.chargedByteCount,
		)
	}
}

// The window's generator on the device's strategy, as the iOS device builds
// one. Its carriers are fakes that are connected at once: carriers are not the
// control plane's.
func (self *memoryBoundScratchControlDevice) newGenerator(
	t *testing.T,
	remote *memoryBoundScratchControlRemote,
	clientSettings func() *ClientSettings,
) *ApiMultiClientGenerator {
	t.Helper()
	sourceClientId := self.clientId
	generator := NewApiMultiClientGenerator(
		self.ctx,
		[]*ProviderSpec{{BestAvailable: true}},
		self.strategy,
		nil,
		remote.apiUrl,
		self.byJwt,
		"wss://192.0.2.1",
		"memory bound device",
		"memory bound device spec",
		"0.0.0-memory-bound",
		&sourceClientId,
		clientSettings,
		DefaultApiMultiClientGeneratorSettings(),
	)
	generator.newPlatformTransport = func(
		client *Client,
		auth *ClientAuth,
		targetMode TransportMode,
		settings *PlatformTransportSettings,
	) apiWindowPlatformTransport {
		return newFakeWindowPlatformTransport(true)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Minute)
		defer closeCancel()
		if err := generator.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close generator: %v", err)
		}
	})
	return generator
}

// A window client's settings on a phone, whose windows run post-quantum (sdk
// DefaultPostQuantumEncryption): required to seal, with the contract's own
// carrier (newMultiClientChannel).
func memoryBoundScratchControlWindowClientSettings() *ClientSettings {
	settings := DefaultClientSettings()
	encryption := DefaultEncryptionSettings()
	if settings.EncryptionSettings != nil {
		copied := *settings.EncryptionSettings
		encryption = &copied
	}
	encryption.Mode = EncryptionModeRequired
	encryption.EncryptionControlUseCompanion = false
	settings.EncryptionSettings = encryption
	return settings
}

// A client that only contracts: no key of its own to publish, no encryption.
func memoryBoundScratchControlContractClientSettings() *ClientSettings {
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	return settings
}

// The window clients the exit setup made, removed at cleanup as the window
// removes them.
type memoryBoundScratchControlExits struct {
	t         *testing.T
	ctx       context.Context
	generator *ApiMultiClientGenerator

	stateLock sync.Mutex
	clients   []*Client
	args      []*MultiClientGeneratorClientArgs
}

func newMemoryBoundScratchControlExits(t *testing.T, ctx context.Context, generator *ApiMultiClientGenerator) *memoryBoundScratchControlExits {
	exits := &memoryBoundScratchControlExits{
		t:         t,
		ctx:       ctx,
		generator: generator,
	}
	// before the generator's close, which joins the removals
	t.Cleanup(func() {
		exits.stateLock.Lock()
		defer exits.stateLock.Unlock()
		for i, client := range exits.clients {
			generator.RemoveClientWithArgs(client, exits.args[i])
			client.Cancel()
		}
	})
	return exits
}

// Mints a network client and sets up its window client, as the window's
// expansion does for each exit.
func (self *memoryBoundScratchControlExits) setup() {
	if args := self.mint(); args != nil {
		self.setupMinted(args)
	}
}

// Mints a network client for an exit, as the window mints ahead and pools the
// args as candidates; nil when the mint failed.
func (self *memoryBoundScratchControlExits) mint() *MultiClientGeneratorClientArgs {
	args, err := self.generator.NewClientArgsContext(self.ctx)
	if err != nil {
		self.t.Errorf("mint: %v", err)
		return nil
	}
	return args
}

// Sets up the window client of an exit from its minted args, as the window's
// expansion does with a candidate.
func (self *memoryBoundScratchControlExits) setupMinted(args *MultiClientGeneratorClientArgs) {
	client, err := self.generator.NewClientContext(self.ctx, self.ctx, args, self.generator.NewClientSettings())
	if err != nil {
		self.t.Errorf("exit setup: %v", err)
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clients = append(self.clients, client)
	self.args = append(self.args, args)
}

// A client's settings at the iOS device's target, as the close report bound's
// test builds them (memory_bound_ios_contract_encryption_test.go), at 32/32.
func memoryBoundScratchControlCloseClientSettings() *ClientSettings {
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(
		memoryBoundIosContractEncryptionBufferSize,
		memoryBoundScratchControlIosTargetByteCount,
	)
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.Log = NewNoopLogger()
	return settings
}

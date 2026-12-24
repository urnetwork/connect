// A freshly admitted route crosses the platform the way a probe's first DNS
// exchange does. The window client and the provider each have their own
// resident: a ControlId client fed by a gateway receive route, whose forward
// callback hands every frame for another destination to a bounded zero-wait
// queue, and whose worker delivers it with the destination resident's
// ForwardWithTimeout (server Resident.handleClientForward, the exchange hop,
// Resident.AddForward). Contracts are granted out of band after a control
// delay, the provider sits a fixed delay from its resident each way, and the
// provider's NAT dials an in-memory origin. After the window admits the
// provider, one TCP request/response must finish inside the 5 s budget the
// probe gives its first DNS exchange. Virtual time; every link is in memory.
package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One-way delay between the provider and its resident: a 150 ms round trip.
const freshRouteProviderOneWay = 75 * time.Millisecond

// The probe's DNS phase budget (server qualityprobe url_phase_timeout.go).
const freshRouteExchangeBudget = 5 * time.Second

type freshRouteSettings struct {
	// between two residents on different instances; zero is one instance
	residentHop        time.Duration
	windowControlDelay time.Duration
	// the provider's contracts toward the window client, through the api
	providerControlDelay time.Duration
	// Optional: the device's access link, which carries each window client's
	// frames to and from its resident (up is toward the resident) in place of
	// the direct route; stream names the client, stably across runs.
	windowLink func(ctx context.Context, stream string, up bool, in <-chan []byte, out chan<- []byte)
	// Optional: a window client's control round trip over that link, in
	// place of windowControlDelay; false when the request is lost with the
	// link. index counts the client's requests.
	windowControl func(ctx context.Context, stream string, index uint64) bool
	// How long the window may take to admit the provider, and the exchange to
	// finish; zero is the probe's freshRouteExchangeBudget.
	budget time.Duration
}

// FIFO delivery after a fixed delay. A zero delay delivers in order at once.
func runFreshRouteDelayLine(ctx context.Context, delay time.Duration, in <-chan []byte, out chan<- []byte) {
	type entry struct {
		due     time.Time
		message []byte
	}
	var pending []entry
	defer func() {
		for _, e := range pending {
			MessagePoolReturn(e.message)
		}
	}()
	for {
		var due <-chan time.Time
		if 0 < len(pending) {
			due = time.After(time.Until(pending[0].due))
		}
		select {
		case <-ctx.Done():
			return
		case message := <-in:
			pending = append(pending, entry{due: time.Now().Add(delay), message: message})
		case <-due:
			select {
			case <-ctx.Done():
				return
			case out <- pending[0].message:
				pending = pending[1:]
			}
		}
	}
}

// Delays each control request as a remote control plane would, then grants it.
type freshRouteDelayedOob struct {
	ctx   context.Context
	delay time.Duration
	inner *grantingClientOob
	// Optional: the request's round trip, in place of delay; false fails the
	// request, as one lost with its connection does (freshRouteSettings).
	roundTrip func(ctx context.Context, index uint64) bool
	// the requests so far
	requestCount atomic.Uint64
}

func (self *freshRouteDelayedOob) SendControl(frames []*protocol.Frame, callback func([]*protocol.Frame, error)) {
	index := self.requestCount.Add(1) - 1
	go func() {
		fail := func(err error) {
			for _, frame := range frames {
				MessagePoolReturn(frame.MessageBytes)
			}
			if callback != nil {
				callback(nil, err)
			}
		}
		if self.roundTrip != nil {
			if !self.roundTrip(self.ctx, index) {
				fail(errors.New("the control request was lost with its connection"))
				return
			}
		} else {
			select {
			case <-self.ctx.Done():
				fail(self.ctx.Err())
				return
			case <-time.After(self.delay):
			}
		}
		self.inner.SendControl(frames, callback)
	}()
}

type freshRouteForward struct {
	path    TransferPath
	message []byte
}

// The platform side: one resident per client and the forward between them.
type freshRoutePlatform struct {
	ctx       context.Context
	settings  freshRouteSettings
	workers   sync.WaitGroup
	stateLock sync.Mutex
	residents map[Id]*Client
	// each resident's forward queue, which join drains
	forwardQueues []chan freshRouteForward
}

// Joins the links and the forward workers, then returns what is left in the
// forward queues: a forward callback admitted before its resident closed can
// queue a frame after the worker has ended. Every resident must be closed and
// joined first, so nothing is queued after the drain, as the server's resident
// drains its queues (Resident.CloseAndWait).
func (self *freshRoutePlatform) join() {
	self.workers.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, queue := range self.forwardQueues {
		for 0 < len(queue) {
			MessagePoolReturn((<-queue).message)
		}
	}
}

// Attaches the client's resident with the given one-way link delay. The
// resident's forward resolves its destination's resident per frame.
func (self *freshRoutePlatform) attach(client *Client, oneWay time.Duration) *Client {
	return self.attachOverLink(client, func(ctx context.Context, up bool, in <-chan []byte, out chan<- []byte) {
		runFreshRouteDelayLine(ctx, oneWay, in, out)
	})
}

// attach with the client's link to its resident carried by link each way (up
// is toward the resident).
func (self *freshRoutePlatform) attachOverLink(client *Client, link func(ctx context.Context, up bool, in <-chan []byte, out chan<- []byte)) *Client {
	residentSettings := DefaultClientSettingsWithBufferSize(64)
	residentSettings.Log = NewNoopLogger()
	resident := NewClient(self.ctx, ControlId, NewNoContractClientOob(), residentSettings)
	resident.ContractManager().AddNoContractPeer(client.ClientId())

	clientSend := make(chan []byte)
	residentSend := make(chan []byte)
	residentReceive := make(chan []byte)
	clientReceive := make(chan []byte)
	client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{clientSend})
	client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{clientReceive})
	resident.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(client.ClientId())), []Route{residentSend})
	resident.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{residentReceive})
	self.workers.Add(2)
	go func() {
		defer self.workers.Done()
		link(self.ctx, true, clientSend, residentReceive)
	}()
	go func() {
		defer self.workers.Done()
		link(self.ctx, false, residentSend, clientReceive)
	}()

	queue := make(chan freshRouteForward, 1024)
	resident.AddForwardCallback(func(path TransferPath, transferFrameBytes []byte) {
		shared := MessagePoolShareReadOnly(transferFrameBytes)
		select {
		case queue <- freshRouteForward{path: path, message: shared}:
		default:
			MessagePoolReturn(shared)
		}
	})
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		for {
			select {
			case <-self.ctx.Done():
				// join returns what is queued
				return
			case forward := <-queue:
				if 0 < self.settings.residentHop {
					select {
					case <-self.ctx.Done():
						MessagePoolReturn(forward.message)
						continue
					case <-time.After(self.settings.residentHop):
					}
				}
				self.stateLock.Lock()
				destination := self.residents[forward.path.DestinationId]
				self.stateLock.Unlock()
				if destination == nil || !destination.ForwardWithTimeout(forward.message, time.Second) {
					MessagePoolReturn(forward.message)
				}
			}
		}
	}()

	self.stateLock.Lock()
	self.residents[client.ClientId()] = resident
	self.forwardQueues = append(self.forwardQueues, queue)
	self.stateLock.Unlock()
	return resident
}

type freshRouteResult struct {
	admission time.Duration
	exchange  time.Duration
	answered  bool
}

// Runs one fresh route's first request/response and returns its virtual times.
func runFreshRouteFirstExchange(t *testing.T, settings freshRouteSettings) freshRouteResult {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	platform := &freshRoutePlatform{ctx: ctx, settings: settings, residents: map[Id]*Client{}}
	var clientLock sync.Mutex
	var clients []*Client
	windowClients := map[Id]*Client{}

	// The bubble's clock starts before the contract network events, so
	// contracts are required from time zero, signed in the standard form.
	contractSettings := DefaultContractManagerSettingsNoNetworkEvents
	clientSettings := func() *ClientSettings {
		s := DefaultClientSettings()
		s.Log = NewNoopLogger()
		s.ControlPingTimeout = 0
		s.ContractManagerSettings = contractSettings()
		return s
	}
	provideModes := map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true}

	providerId := NewId()
	var provider *Client
	provider = NewClient(ctx, providerId, &freshRouteDelayedOob{
		ctx:   ctx,
		delay: settings.providerControlDelay,
		inner: &grantingClientOob{
			sourceId: providerId,
			settings: contractSettings(),
			destSecretKey: func(destinationId Id) ([]byte, bool) {
				clientLock.Lock()
				client := windowClients[destinationId]
				clientLock.Unlock()
				if client == nil {
					return nil, false
				}
				return client.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
			},
		},
	}, clientSettings())
	provider.ContractManager().SetProvideModes(provideModes)
	clients = append(clients, provider)
	platform.attach(provider, freshRouteProviderOneWay)

	// the origin the provider's NAT dials: one request, one response
	request := []byte("first request")
	response := []byte("first response")
	local, origin := net.Pipe()
	defer local.Close()
	defer origin.Close()
	go func() {
		received := make([]byte, len(request))
		if _, err := io.ReadFull(origin, received); err != nil || !bytes.Equal(received, request) {
			return
		}
		origin.Write(response)
	}()
	natSettings := DefaultLocalUserNatSettings()
	natSettings.Log = NewNoopLogger()
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return local, nil
		},
	}
	nat := NewLocalUserNat(ctx, "fresh route provider", natSettings)
	providerNatSettings := DefaultRemoteUserNatProviderSettings()
	providerNatSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	providerNat := NewRemoteUserNatProvider(provider, nat, providerNatSettings)

	generator := testMultiClientGenerator(provider)
	generator.newClientSettings = clientSettings
	generator.newClient = func(clientCtx context.Context, args *MultiClientGeneratorClientArgs, windowSettings *ClientSettings) (*Client, error) {
		clientLock.Lock()
		stream := fmt.Sprintf("window/%d", len(windowClients))
		clientLock.Unlock()
		oob := &freshRouteDelayedOob{
			ctx:   ctx,
			delay: settings.windowControlDelay,
			inner: &grantingClientOob{
				sourceId: args.ClientId,
				settings: contractSettings(),
				destSecretKey: func(destinationId Id) ([]byte, bool) {
					return provider.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
				},
			},
		}
		if settings.windowControl != nil {
			oob.roundTrip = func(ctx context.Context, index uint64) bool {
				return settings.windowControl(ctx, stream, index)
			}
		}
		client := NewClient(clientCtx, args.ClientId, oob, windowSettings)
		client.ContractManager().SetProvideModes(provideModes)
		clientLock.Lock()
		windowClients[args.ClientId] = client
		clients = append(clients, client)
		clientLock.Unlock()
		if settings.windowLink != nil {
			platform.attachOverLink(client, func(ctx context.Context, up bool, in <-chan []byte, out chan<- []byte) {
				settings.windowLink(ctx, stream, up, in, out)
			})
		} else {
			platform.attach(client, 0)
		}
		return client, nil
	}
	generator.removeClientWithArgs = func(*Client, *MultiClientGeneratorClientArgs) {}

	returned := make(chan []byte, 64)
	multiSettings := DefaultMultiClientSettings()
	multiSettings.Log = NewNoopLogger()
	multiSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	// the probe tunnel's fixed-provider window (server qualityprobe providertunnel)
	multiSettings.ProviderProbe = false
	multiSettings.FixedDestinationRetryMin = 0
	allowDirect := false
	multiSettings.OverrideAllowDirect = &allowDirect
	multi := NewRemoteUserNatMultiClient(ctx, generator, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		select {
		case returned <- bytes.Clone(packet):
		default:
		}
	}, protocol.ProvideMode_Network, multiSettings)

	defer func() {
		cancel()
		local.Close()
		origin.Close()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer joinCancel()
		providerNat.Close()
		if err := nat.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		if err := multi.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		clientLock.Lock()
		joinClients := append([]*Client{}, clients...)
		clientLock.Unlock()
		platform.stateLock.Lock()
		for _, resident := range platform.residents {
			joinClients = append(joinClients, resident)
		}
		platform.stateLock.Unlock()
		for _, client := range joinClients {
			if err := client.CloseAndWait(joinCtx); err != nil {
				t.Error(err)
			}
		}
		platform.join()
	}()

	budget := settings.budget
	if budget == 0 {
		budget = freshRouteExchangeBudget
	}
	var result freshRouteResult
	start := time.Now()
	// the probe's route wait: a provider event that is active (waitProviderRoute)
	changed := make(chan struct{}, 1)
	unwatch := multi.Monitor().AddMonitorEventCallback(func(*WindowExpandEvent, map[Id]*ProviderEvent, bool) {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	admissionDeadline := time.After(budget)
	admitted := false
	for !admitted {
		_, providers := multi.Monitor().Events()
		for _, event := range providers {
			if event != nil && event.State.IsActive() {
				admitted = true
			}
		}
		if admitted {
			break
		}
		select {
		case <-changed:
		case <-admissionDeadline:
			unwatch()
			t.Fatalf("the window did not admit the provider in %s", budget)
		}
	}
	unwatch()
	result.admission = time.Since(start)

	source := SourceId(NewId())
	send := func(packet []byte) {
		owned := MessagePoolCopy(packet)
		if !multi.SendPacket(source, protocol.ProvideMode_Network, owned, time.Second) {
			MessagePoolReturn(owned)
		}
	}
	const window = 65535
	const initial = uint32(1000)
	exchangeStart := time.Now()
	deadline := time.After(budget)
	send(groupRecoveryPacket(initial, 0, window, tcpFlagSyn, nil))
	var serverNext uint32
	acked := false
	var received []byte
	for !result.answered {
		select {
		case <-deadline:
			result.exchange = time.Since(exchangeStart)
			return result
		case packet := <-returned:
			path, payload, err := ParseIpPathWithPayload(packet)
			if err != nil || path.Protocol != IpProtocolTcp {
				continue
			}
			if path.Syn && path.Ack && !acked {
				acked = true
				serverNext = path.SequenceNumber + 1
				send(groupRecoveryPacket(initial+1, serverNext, window, tcpFlagAck|tcpFlagPsh, request))
				continue
			}
			if 0 < len(payload) && path.SequenceNumber == serverNext {
				received = append(received, payload...)
				serverNext += uint32(len(payload))
				send(groupRecoveryPacket(initial+1+uint32(len(request)), serverNext, window, tcpFlagAck, nil))
				if bytes.Equal(received, response) {
					result.answered = true
				}
			}
		}
	}
	result.exchange = time.Since(exchangeStart)
	return result
}

func checkFreshRouteFirstExchange(t *testing.T, settings freshRouteSettings) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		result := runFreshRouteFirstExchange(t, settings)
		if !result.answered || freshRouteExchangeBudget < result.exchange {
			t.Fatalf("fresh route first exchange: answered=%t admission=%s exchange=%s budget=%s", result.answered, result.admission, result.exchange, freshRouteExchangeBudget)
		}
		t.Logf("fresh route first exchange: admission=%s exchange=%s", result.admission, result.exchange)
	})
}

// Both residents in one connect instance.
func TestFreshRouteFirstExchangeWithinBudget(t *testing.T) {
	checkFreshRouteFirstExchange(t, freshRouteSettings{
		windowControlDelay:   100 * time.Millisecond,
		providerControlDelay: 300 * time.Millisecond,
	})
}

// The window client's resident forwards to the provider's resident on
// another instance.
func TestFreshRouteFirstExchangeAcrossResidentForward(t *testing.T) {
	checkFreshRouteFirstExchange(t, freshRouteSettings{
		residentHop:          time.Millisecond,
		windowControlDelay:   100 * time.Millisecond,
		providerControlDelay: 300 * time.Millisecond,
	})
}

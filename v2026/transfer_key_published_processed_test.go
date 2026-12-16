// A native publication reads published only once the platform has processed
// the key. The in-band control here acknowledges every frame it receives, as
// the platform's resident acknowledges a control pack when it queues it,
// before the registration runs; that acknowledgment says the platform
// received the key, not that it registered it. A client whose out-of-band
// control is the platform api sends its key there instead, and the response
// is the registration's outcome.
package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One client that requires no processed registration. Its out-of-band control
// is the actual ApiOutOfBandControl on a recording control endpoint, which
// holds each ClientKey request until the test answers it. Its in-band route
// reaches an in-process ControlId peer that acknowledges every frame it
// receives. A refused registration is sent again at once, so the order of the
// attempts, not a wait, decides what the test reads between them.
func newClientKeyProcessedPublicationFixture(t *testing.T, ctx context.Context, ipVersion int) (*Client, <-chan clientKeyRegistrationHttpAttempt) {
	t.Helper()
	attempts := make(chan clientKeyRegistrationHttpAttempt, 4)
	endpoint := newFamilyHttptestServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/connect/control" {
			http.NotFound(w, r)
			return
		}
		var args ConnectControlArgs
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&args); err != nil {
			t.Error(err)
			http.Error(w, "invalid control", 400)
			return
		}
		raw, err := base64.StdEncoding.DecodeString(args.Pack)
		if err != nil {
			t.Error(err)
			http.Error(w, "invalid pack", 400)
			return
		}
		var pack protocol.Pack
		if err := ProtoUnmarshal(raw, &pack); err != nil || len(pack.Frames) != 1 {
			t.Error("invalid frame census", err)
			http.Error(w, "invalid frames", 400)
			return
		}
		message, err := FromFrame(pack.Frames[0])
		if err != nil {
			t.Error(err)
			http.Error(w, "invalid frame", 400)
			return
		}
		key, ok := message.(*protocol.ClientKey)
		if !ok || len(key.PublicKey) != ed25519.PublicKeySize {
			t.Error("control is not an actual key")
			http.Error(w, "wrong control", 400)
			return
		}
		attempt := clientKeyRegistrationHttpAttempt{key: bytes.Clone(key.PublicKey), domain: bytes.Clone(key.HistoryDomainHash), response: make(chan string, 1), done: make(chan struct{})}
		defer close(attempt.done)
		select {
		case attempts <- attempt:
		case <-r.Context().Done():
			return
		}
		select {
		case response := <-attempt.response:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, response)
		case <-r.Context().Done():
		}
	}))
	strategy := NewClientStrategyWithDefaults(ctx)
	clientOob := NewApiOutOfBandControl(ctx, strategy, "synthetic-publication-token", endpoint.URL)

	settings := closeWaitClientSettings()
	settings.ClientKeySeed = bytes.Repeat([]byte{19}, ed25519.SeedSize)
	settings.ControlSyncOobSettings = &ControlSyncOobSettings{
		RetryTimeout:    0,
		RetryMaxTimeout: 0,
	}
	client := NewClient(ctx, NewId(), clientOob, settings)
	control := NewClientWithDefaults(ctx, ControlId, NewNoContractClientOob())
	control.ContractManager().AddNoContractPeer(client.ClientId())

	toControl := make(chan []byte)
	toClient := make(chan []byte)
	client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{toControl})
	client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{toClient})
	control.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{toClient})
	control.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{toControl})
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if err := client.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close publishing client: %v", err)
		}
		if err := control.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close control client: %v", err)
		}
		if err := clientOob.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close publication control: %v", err)
		}
		strategy.Close()
		endpoint.Close()
	})
	return client, attempts
}

// Waits for the next processed publication, failing if the key reads
// published first: only a processed registration may publish it.
func nextClientKeyProcessedPublication(
	t *testing.T,
	ctx context.Context,
	attempts <-chan clientKeyRegistrationHttpAttempt,
	published <-chan error,
) clientKeyRegistrationHttpAttempt {
	t.Helper()
	select {
	case attempt := <-attempts:
		return attempt
	case err := <-published:
		t.Fatalf("the key read published before the platform processed it: %v", err)
	case <-ctx.Done():
		t.Fatal("the native publication never reached the processed control", ctx.Err())
	}
	return clientKeyRegistrationHttpAttempt{}
}

// Root cause of keys that read published but that no peer could verify: the
// platform acknowledges an in-band ClientKey control when it queues it, before
// the registration runs, and the publisher took that acknowledgment as the
// registration. On the connect ingress a third of those registrations failed
// (2026-12-07), and those clients never sent their keys again. A key now reads
// published only after the platform answered its registration, a refused
// registration is sent again, and only an accepted one publishes the key.
func TestClientKeyNativePublicationIsPublishedOnlyByAProcessedRegistration(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		client, attempts := newClientKeyProcessedPublicationFixture(t, ctx, ipVersion)
		manager := client.ClientKeyManager()
		published := make(chan error, 1)
		go func() {
			published <- manager.WaitForPublication(ctx)
		}()

		attempt := nextClientKeyProcessedPublication(t, ctx, attempts, published)
		if !bytes.Equal(attempt.key, manager.PublicKey()) {
			t.Fatal("the processed control carries another key")
		}
		if manager.Published() {
			t.Fatal("a key the platform has not answered reads published")
		}
		attempt.response <- `{"pack":"","error":{"message":"client-key registration refused"}}`

		// the refusal was answered before its retry was sent
		retry := nextClientKeyProcessedPublication(t, ctx, attempts, published)
		if !bytes.Equal(retry.key, manager.PublicKey()) {
			t.Fatal("the retried registration carries another key")
		}
		if manager.Published() {
			t.Fatal("a refused registration reads published")
		}
		retry.response <- `{"pack":""}`
		select {
		case err := <-published:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("an accepted registration never published the key")
		}
		if !manager.Published() {
			t.Fatal("an accepted registration does not read published")
		}
		if manager.Registered() {
			t.Fatal("a native publication reads as a required registration")
		}
	})
}

// A rotation clears the published state at once. The rotated key reads
// published only when its own registration is accepted: a refusal of it is
// sent again, as for the first key.
func TestClientKeyNativePublicationRotationWaitsForTheNewKeysRegistration(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		client, attempts := newClientKeyProcessedPublicationFixture(t, ctx, ipVersion)
		manager := client.ClientKeyManager()
		first := make(chan error, 1)
		go func() {
			first <- manager.WaitForPublication(ctx)
		}()
		attempt := nextClientKeyProcessedPublication(t, ctx, attempts, first)
		attempt.response <- `{"pack":""}`
		select {
		case err := <-first:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the first key was never published")
		}

		if err := manager.SetSeed(bytes.Repeat([]byte{23}, ed25519.SeedSize)); err != nil {
			t.Fatal(err)
		}
		if manager.Published() {
			t.Fatal("a rotated key reads published before its registration")
		}
		rotated := make(chan error, 1)
		go func() {
			rotated <- manager.WaitForPublication(ctx)
		}()
		attempt = nextClientKeyProcessedPublication(t, ctx, attempts, rotated)
		if !bytes.Equal(attempt.key, manager.PublicKey()) {
			t.Fatal("the rotation registered another key")
		}
		attempt.response <- `{"pack":"","error":{"message":"client-key registration refused"}}`
		retry := nextClientKeyProcessedPublication(t, ctx, attempts, rotated)
		if manager.Published() {
			t.Fatal("a refused rotation reads published")
		}
		retry.response <- `{"pack":""}`
		select {
		case err := <-rotated:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the rotated key was never published")
		}
		if !manager.Published() {
			t.Fatal("the accepted rotation does not read published")
		}
	})
}

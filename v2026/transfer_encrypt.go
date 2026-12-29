package connect

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Sequence-level encryption between two peers.
//
// One TLS session per peer-pair (more precisely: per `TransferPath` destination
// mask — `{DestinationId, StreamId}`). The session is owned by
// `EncryptionSessionManager` on the local `Client` and shared by every local
// `SendSequence` and `ReceiveSequence` that talks to that peer. The first
// sequence created (sender or receiver) lazily creates the session; the
// session is GC'd when no sequences reference it.
//
// Roles are deterministic: the side with the lexicographically lower
// `ClientId` is the TLS client and drives the handshake (sends ClientHello);
// the other side is the TLS server and waits until it sees ClientHello.
// There's no RequestHandshake kicker: a not-yet-created TLS-client-role
// session is created the moment the client opens a sequence to this peer or
// receives any frame from it (the unwrap path delivers EncryptedControl
// frames through the manager's `getOrCreate`, which spins up the session and
// starts the handshake).
//
// `EncryptedControl` messages (TLS handshake bytes only) ride the normal
// `Pack`/`Ack` flow as a regular `Frame` with `MessageType =
// TransferEncryptedControl`. Pack delivery is reliable and in-order so no
// chunk indexing is needed. The destination `ReceiveSequence` routes these
// frames into the session instead of the application receive callback.
//
// There is no opt-out wire control. A sender that doesn't want encryption
// simply never creates the session (e.g. `Mode = EncryptionModeOff` in
// `EncryptionSettings`); in Opportunistic mode the receiver tolerates plaintext
// via the cipher-nil pass-through in `writeMaybeWrappedBytes` and the
// ack-mirroring in `writeAck`. In `EncryptionModeRequired` that plaintext
// pass-through is refused for application data (see `writeMaybeWrappedBytes` and
// the receive-side gate in `Client.run`).
//
// After the handshake both sides export the same key via the TLS session
// exporter and wrap it in an AEAD. Application TransferFrames are outer-wrapped
// at the writer just before the wire and unwrapped by `Client.run` on receipt,
// using the session's cipher.

/*
With encrypt, there are two SendSequence/ReceiveSequence pairs per `(peerId, companion)` session.
Note there may be up to 16 total pairs for any two peers.
The reason we have the two pairs is the session EncryptedControl messages must flow in both directions
between the sender and receiver.

For a single `(peerId, companion)` session, the two pairs look like:
SendSequence(client=true)     --->     ReceiveSequence(server=true)
ReceiveSequence(client=true)  <---     SendSequence(server=true)

SendSequence(client=true) uses companion contracts for the EncryptedControl if set up to use companion contracts.
SendSequence(server=true) uses companion contracts if `settings.EncryptionControlUseCompanion=true`

The session is keyed by `(peerId, companion, role)`. `companion` is the TLS-client initiator's
contract-companion mode, carried on every EncryptedControl (and as a wire hint on wrapped frames and
carrier packs) and echoed unchanged by the responder, so replies route back to the initiator's session.
This keeps a companion-contract and a regular-contract flow to the same peer+role on separate sessions.
The identity `companion` is distinct from `carrierCompanion` — which contract the EC rides: the identity
bit for a client session, but EncryptionControlUseCompanion for a server reply.
*/

type sequenceTlsRole int32

const (
	sequenceTlsRoleClient sequenceTlsRole = iota
	sequenceTlsRoleServer
)

func (r sequenceTlsRole) String() string {
	if r == sequenceTlsRoleClient {
		return "client"
	}
	return "server"
}

// complement returns the role the peer holds for the same session (client
// for server, and vice versa). A session-tagged message we send carries our
// role; the peer routes it to its complement session.
func (r sequenceTlsRole) complement() sequenceTlsRole {
	if r == sequenceTlsRoleClient {
		return sequenceTlsRoleServer
	}
	return sequenceTlsRoleClient
}

func (r sequenceTlsRole) toProtobuf() protocol.SequenceRole {
	if r == sequenceTlsRoleClient {
		return protocol.SequenceRole_SequenceRoleClient
	}
	return protocol.SequenceRole_SequenceRoleServer
}

// sequenceTlsRoleFromProtobuf maps a wire `SequenceRole` to the local enum.
// `ok` is false for `SequenceRoleUnknown` so callers can distinguish "no hint"
// from a concrete role.
func sequenceTlsRoleFromProtobuf(r protocol.SequenceRole) (role sequenceTlsRole, ok bool) {
	switch r {
	case protocol.SequenceRole_SequenceRoleClient:
		return sequenceTlsRoleClient, true
	case protocol.SequenceRole_SequenceRoleServer:
		return sequenceTlsRoleServer, true
	default:
		return sequenceTlsRoleClient, false
	}
}

// sessionKey identifies a per-peer encryption session by
// `(peerId, companion, role)`. Keying by role — rather than one lex-ordered
// session per peer — lets each data direction run over a session whose
// initiator can always restart the handshake, recovering a lost responder
// session. The companion dimension separates a companion-contract and a
// regular-contract flow to the same peer+role (see the file header).
type sessionKey struct {
	peerId    Id
	companion bool
	role      sequenceTlsRole
}

// sequenceTlsTransport is the `net.Conn` the per-peer `tls.Conn` reads from /
// writes to. Bytes the TLS state machine sends accumulate in the outbox; bytes
// received from the peer (via `Deliver`) accumulate in the inbox the state
// machine reads from.
type sequenceTlsTransport struct {
	ctx    context.Context
	cancel context.CancelFunc

	inboxLock   sync.Mutex
	inboxBuf    []byte
	inboxNotify *Monitor

	outboxLock   sync.Mutex
	outboxBuf    []byte
	outboxNotify *Monitor

	closeOnce sync.Once
	closed    chan struct{}
}

// Larger than a TLS certificate flight, including record headers. The owner
// of an unread attempt cannot accumulate application-sized input indefinitely.
const sequenceHandshakeInboxLimit = 512 * 1024

func newSequenceTlsTransport(ctx context.Context) *sequenceTlsTransport {
	cancelCtx, cancel := context.WithCancel(ctx)
	return &sequenceTlsTransport{
		ctx:          cancelCtx,
		cancel:       cancel,
		inboxNotify:  NewMonitor(),
		outboxNotify: NewMonitor(),
		closed:       make(chan struct{}),
	}
}

func (t *sequenceTlsTransport) Deliver(b []byte) {
	if len(b) == 0 {
		return
	}
	t.inboxLock.Lock()
	if t.ctx.Err() != nil {
		t.inboxLock.Unlock()
		return
	}
	if len(b) > sequenceHandshakeInboxLimit-len(t.inboxBuf) {
		t.inboxLock.Unlock()
		t.Close()
		return
	}
	t.inboxBuf = append(t.inboxBuf, b...)
	t.inboxLock.Unlock()
	t.inboxNotify.NotifyAll()
}

func (t *sequenceTlsTransport) Read(p []byte) (int, error) {
	for {
		notify := t.inboxNotify.NotifyChannel()
		t.inboxLock.Lock()
		if 0 < len(t.inboxBuf) {
			n := copy(p, t.inboxBuf)
			t.inboxBuf = t.inboxBuf[n:]
			t.inboxLock.Unlock()
			return n, nil
		}
		t.inboxLock.Unlock()
		select {
		case <-t.ctx.Done():
			return 0, io.EOF
		case <-t.closed:
			return 0, io.EOF
		case <-notify:
		}
	}
}

func (t *sequenceTlsTransport) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	t.outboxLock.Lock()
	if t.ctx.Err() != nil {
		t.outboxLock.Unlock()
		return 0, net.ErrClosed
	}
	t.outboxBuf = append(t.outboxBuf, p...)
	t.outboxLock.Unlock()
	t.outboxNotify.NotifyAll()
	return len(p), nil
}

// errSequenceTlsOutboxDrained is TakeOutbox's answer once its done channel is
// closed and every byte written before it closed has been taken.
var errSequenceTlsOutboxDrained = errors.New("sequence tls outbox drained")

// TakeOutbox blocks until the TLS state machine has produced bytes (or the
// transport is closed / context is done), then returns all buffered bytes.
// Once done is closed, it returns errSequenceTlsOutboxDrained instead of
// waiting on an empty outbox: done is read before the outbox, so a write
// that happened before done closed is always returned first. A nil done
// never closes.
func (t *sequenceTlsTransport) TakeOutbox(ctx context.Context, done <-chan struct{}) ([]byte, error) {
	for {
		notify := t.outboxNotify.NotifyChannel()
		drained := false
		select {
		case <-done:
			drained = true
		default:
		}
		t.outboxLock.Lock()
		if 0 < len(t.outboxBuf) {
			b := t.outboxBuf
			t.outboxBuf = nil
			t.outboxLock.Unlock()
			return b, nil
		}
		t.outboxLock.Unlock()
		if drained {
			return nil, errSequenceTlsOutboxDrained
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.ctx.Done():
			return nil, io.EOF
		case <-t.closed:
			return nil, io.EOF
		case <-notify:
		case <-done:
		}
	}
}

func (t *sequenceTlsTransport) Close() error {
	t.closeOnce.Do(func() {
		t.cancel()
		t.inboxLock.Lock()
		t.inboxBuf = nil
		t.inboxLock.Unlock()
		t.outboxLock.Lock()
		t.outboxBuf = nil
		t.outboxLock.Unlock()
		close(t.closed)
		t.inboxNotify.NotifyAll()
		t.outboxNotify.NotifyAll()
	})
	return nil
}

type sequenceTlsAddr struct{}

func (sequenceTlsAddr) Network() string { return "sequence-tls" }
func (sequenceTlsAddr) String() string  { return "sequence-tls" }

func (t *sequenceTlsTransport) LocalAddr() net.Addr              { return sequenceTlsAddr{} }
func (t *sequenceTlsTransport) RemoteAddr() net.Addr             { return sequenceTlsAddr{} }
func (t *sequenceTlsTransport) SetDeadline(time.Time) error      { return nil }
func (t *sequenceTlsTransport) SetReadDeadline(time.Time) error  { return nil }
func (t *sequenceTlsTransport) SetWriteDeadline(time.Time) error { return nil }

// buildEncryptedOuterFrameBytes wraps an AEAD ciphertext as the
// `encryptedTransferFrame` field of an outer `TransferFrame` with the given
// path. Forwarders read the outer `TransferPath` without touching the
// ciphertext; only the destination decrypts. `sessionRole` is the wrapping
// session's role, carried as the destination's decrypt hint (it routes to the
// complement local session); `SequenceRoleUnknown` omits the hint so the
// destination trial-decrypts. `sessionCompanion` is a parallel decrypt hint
// (not complemented on the receiver) so the destination pins the exact
// companion session instead of trialing both.
func buildEncryptedOuterFrameBytes(path TransferPath, ciphertext []byte, sessionRole protocol.SequenceRole, sessionCompanion bool) ([]byte, error) {
	return marshalEncryptedOuterTransferFrame(path, ciphertext, sessionRole, sessionCompanion), nil
}

// DefaultSequencePostQuantumCurves are the key-exchange groups the per-peer
// TLS session prefers. Led by the X25519MLKEM768 hybrid post-quantum group
// (RFC 9794 / draft-ietf-tls-mlkem) to protect against "harvest now, decrypt
// later" quantum attacks where supported, falling back to conventional X25519
// if the peer doesn't advertise the hybrid group.
var DefaultSequencePostQuantumCurves = []tls.CurveID{
	tls.X25519MLKEM768,
	tls.X25519,
}

// DefaultSequenceServerTlsConfig returns a TLS config for the server-role side
// of a per-peer session. It generates a fresh ephemeral self-signed
// certificate; sequences are short-lived and don't need a stable identity at
// this layer (auth is at the contract layer).
//
// Mutual TLS is required: `ClientAuth = RequireAnyClientCert` captures the
// peer's certificate into `ConnectionState.PeerCertificates` regardless of
// role. Go's TLS stack doesn't validate the cert (sequences use self-signed
// ephemeral certs); identity is verified at the sequence layer against the
// contract's `ProvideTlsCertificate` commitment. Without mTLS, whichever side
// lands in the TLS-server role would have no `PeerCertificates`, and contract
// verification would fail for half of all peer pairs (those where the local
// ClientId is lexicographically greater).
func DefaultSequenceServerTlsConfig() (*tls.Config, error) {
	cert, err := generateSequenceTlsCertificate()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates:     []tls.Certificate{cert},
		ClientAuth:       tls.RequireAnyClientCert,
		MinVersion:       tls.VersionTLS13,
		NextProtos:       []string{"urnetwork/sequence"},
		CurvePreferences: append([]tls.CurveID(nil), DefaultSequencePostQuantumCurves...),
		// Per-peer sessions never resume, and the client drops
		// post-handshake bytes anyway. Disabling tickets stops the TLS 1.3
		// server from emitting NewSessionTicket records the outbox loop would
		// otherwise ship as a spurious post-handshake EncryptedControl.
		SessionTicketsDisabled: true,
	}, nil
}

// DefaultSequenceClientTlsConfig returns a TLS config for the client-role side
// of a per-peer session. Server identity is not verified at this layer
// (verification happens against the contract commitment). The TLS-client also
// presents a certificate (set by the session manager from the same self cert
// the TLS-server role uses) so contract-based verification works regardless of
// role.
func DefaultSequenceClientTlsConfig() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		ServerName:         "urnetwork-sequence",
		NextProtos:         []string{"urnetwork/sequence"},
		CurvePreferences:   append([]tls.CurveID(nil), DefaultSequencePostQuantumCurves...),
	}
}

func generateSequenceTlsCertificate() (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "urnetwork-sequence"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"urnetwork-sequence"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, nil
}

// EncryptionMode selects the per-peer session policy for an
// `EncryptionSessionManager`.
type EncryptionMode int

const (
	// EncryptionModeOff disables the per-peer session layer entirely: the
	// manager is inert and every read/write is plaintext (unwrapped). This is
	// the zero value, so a zero EncryptionSettings encrypts nothing.
	EncryptionModeOff EncryptionMode = iota
	// EncryptionModeOpportunistic seals traffic to a peer once a session
	// establishes and falls back to plaintext until then — or permanently, if
	// the handshake / identity-proof exchange never completes. This is the
	// historical `Encrypt = true` behavior: confidentiality when available,
	// availability otherwise. It is the right mode for a provider that must
	// keep serving older peers that cannot establish a session.
	EncryptionModeOpportunistic
	// EncryptionModeRequired refuses to expose application data in plaintext to
	// or from any peer for which a session is expected. On send, application
	// frames are held back (returned as a write error, so the reliable resend
	// loop keeps retrying) until the cipher establishes or the sequence times
	// out — never emitted in the clear. On receive, a plaintext application
	// pack from such a peer is dropped and audited, closing the downgrade
	// vector where an attacker strips encryption and sends plaintext.
	//
	// Handshake control frames (ForceUnwrapped), acks, and control-plane /
	// no-session peers are always exempt: the gate covers application payload,
	// not the scaffolding that bootstraps and acknowledges it. The cost is
	// availability — a peer that cannot establish a session carries no
	// application traffic at all rather than falling back to plaintext.
	//
	// Required is the post-quantum setting's mode, so its sessions offer and
	// accept only the post-quantum groups of their configs, in both TLS roles
	// (sessionTlsConfigWithLock). A peer with no post-quantum group fails the
	// handshake instead of sealing classically, and carries nothing.
	EncryptionModeRequired
)

// ErrEncryptionRequiredNotEstablished is returned by the send path when
// `EncryptionModeRequired` refuses an application send because the per-peer
// session did not establish within the caller's timeout (or the caller asked
// for a non-blocking send while unestablished). Nothing was enqueued and
// nothing will be retried; the caller can retry, rotate destinations, or
// surface the condition. Distinguishable with `errors.Is`.
var ErrEncryptionRequiredNotEstablished = errors.New(
	"encryption required: session not established with peer",
)

// EncryptionEventType classifies an `EncryptionEvent`
// (see `EncryptionSessionManager.AddEncryptionEventCallback`).
type EncryptionEventType int

const (
	// EncryptionEventSealed: a per-peer session completed its TLS handshake
	// and verified the peer's identity proof — application traffic with the
	// peer is wrapped from here on. Fired when a peer gains its first
	// verified session; additional role/companion sessions sealing for an
	// already-sealed peer are silent.
	EncryptionEventSealed EncryptionEventType = iota
	// EncryptionEventEstablishFailed: an establishment attempt failed (TLS
	// handshake error, establishment timeout, or identity-proof timeout).
	// Coalesced with the establishment-failure log throttle so a retry loop
	// against a departed peer does not flood the callback.
	EncryptionEventEstablishFailed
	// EncryptionEventIdentityFailed: the peer's identity proof failed
	// cryptographic verification (or was malformed). Sticky for the epoch —
	// the session stays unsealed.
	EncryptionEventIdentityFailed
	// EncryptionEventRequiredSendBlocked: under `EncryptionModeRequired` an
	// application send was refused, or has been waiting past `TlsTimeout`,
	// because the peer session is not established. Fired once per session
	// until the session seals.
	EncryptionEventRequiredSendBlocked
	// EncryptionEventRequiredReceiveDiscarded: under `EncryptionModeRequired`
	// inbound plaintext application frames from the peer were discarded by
	// the receive gate. Fired once per session until the session seals.
	EncryptionEventRequiredReceiveDiscarded
	// EncryptionEventKeyIdentityRejected: the peer's contract-supplied
	// identity key was contradicted by signed evidence, or the signed
	// evidence itself did not verify. Terminal for the session: the cipher is
	// never exposed and the peer should be excluded from any candidate
	// window. This is a verified disagreement, never a failure to obtain
	// evidence — see DESIGNNOTES3 §5.3.
	EncryptionEventKeyIdentityRejected
	// EncryptionEventKeyIdentityStoreUnavailable is a local admission or
	// persistence failure, not cryptographic evidence against the peer. The
	// session withholds Cipher and does not set KeyIdentityRejected.
	EncryptionEventKeyIdentityStoreUnavailable
)

// EncryptionEvent is a per-peer encryption lifecycle notification. Events are
// edge-triggered and deduplicated per session; read
// `EncryptionSessionManager.PeerEncryptionStates` for current state.
type EncryptionEvent struct {
	PeerId Id
	Type   EncryptionEventType
	// Reason is the short human-readable cause for failure/blocked events
	// (empty for `EncryptionEventSealed`).
	Reason string
	// CancellationSource is the first cancellation of the handshake epoch's
	// context observed before failure cleanup. Set only on context-canceled
	// establishment failures. It identifies a lifetime transition, not the
	// caller's intent or the outcome of an application flow.
	CancellationSource string `json:",omitempty"`
}

// PeerEncryptionState is the aggregated per-peer encryption status across the
// peer's sessions (roles × companion modes) — the queryable complement of the
// event stream, e.g. for a UI lock indicator.
type PeerEncryptionState struct {
	PeerId Id
	// Sealed: at least one session is established and identity-verified.
	Sealed bool
	// Establishing: at least one session has a handshake in flight (can be
	// true alongside Sealed during a rekey).
	Establishing bool
	// KeyExchange is the negotiated TLS key-exchange group of a sealed
	// session (e.g. `tls.X25519MLKEM768`), 0 when unsealed or unknown. Lets a
	// caller distinguish post-quantum from classical-sealed sessions.
	KeyExchange tls.CurveID
	// IdentityMode is how the sealed sessions verified the peer's identity,
	// the weakest of them: hybrid when every one checked the post-quantum key
	// the platform lists for the peer (PQ-IDENTITY.md), classical when one
	// checked Ed25519 alone, none when unsealed.
	IdentityMode PeerIdentityMode
	// FailureReason is the most recent establishment failure across the
	// peer's sessions, "" if none.
	FailureReason string
}

// EncryptionSettings configures the per-peer TLS sessions managed by an
// `EncryptionSessionManager`.
type EncryptionSettings struct {
	// Maximum live peer-session workers across all origins, roles and lanes.
	// Nonpositive uses the default. Existing sessions can always be reused.
	// At the limit a new session retires the least recently active one that
	// no sequence references and that is not establishing; with none, it is
	// refused. Nothing charges a session to a ledger (an idle one retains
	// 8-15 KiB and a goroutine, an established one about 26 KiB and four or
	// five), so a phone's memory target takes 32
	// (defaultEncryptionSettingsWithMemoryTarget).
	MaxSessionCount int
	// Mode selects the per-peer session policy: Off (inert, all plaintext),
	// Opportunistic (seal when a session establishes, else plaintext), or
	// Required (never expose application data in plaintext to/from a peer for
	// which a session is expected). See EncryptionMode.
	Mode EncryptionMode
	// OpportunisticEstablishHold, when positive under
	// EncryptionModeOpportunistic, holds application sends to a peer for up to
	// this long while the peer's session first establishes, so a peer that
	// answers the handshake in time is sealed from the first application byte
	// rather than after the first few. The hold belongs to the session, not to
	// a send: it runs from the session's first establishment attempt and ends
	// for good when the session seals, when an establishment attempt fails, or
	// at its deadline. A send still held then falls through to plaintext, as
	// Opportunistic sends; it is never refused for want of a cipher, which is
	// what EncryptionModeRequired does instead. A send whose own budget ends
	// inside the hold returns not-sent with no error, as under backpressure,
	// and a non-blocking send does not wait. Zero, the default, disables it,
	// and it has no effect in the other modes.
	//
	// It narrows the plaintext window and does not close it: a peer that never
	// answers, or a relay that drops the handshake, still gets plaintext once
	// the hold ends.
	OpportunisticEstablishHold time.Duration
	// TLS config used when local is in the TLS-client role for a peer.
	// When nil, a permissive default with InsecureSkipVerify is used.
	ClientTlsConfig *tls.Config
	// TLS config used when local is in the TLS-server role for a peer.
	// When nil, an ephemeral self-signed certificate is generated.
	ServerTlsConfig *tls.Config
	// How long to wait for the complete TLS handshake and peer identity-proof
	// exchange before giving up. On timeout the session stays cipher-nil —
	// Cipher() returns nil and traffic flows in plaintext. Epoch workers and
	// blocked control enqueue are canceled at the same deadline. Sessions
	// never block sequences; whether to accept plaintext is the caller's
	// choice via `Encrypt`.
	//
	// A nonpositive value disables the timeout: the handshake runs until it
	// completes or the session is closed. Without this bound, a responder
	// accepts a different ClientHello regardless of its epoch id ordering.
	TlsTimeout time.Duration
	// IdentityProofResendInterval re-sends the local identity proof on this
	// interval for the establishment window. The proof is a one-shot control
	// message racing transport and sequence churn (a wire-indistinguishable
	// sequence retire can drop it with nothing resending it), and the peer's
	// epoch waits its full TlsTimeout for it. The receive side dedups verified
	// proofs, so duplicates are free. Zero or negative disables resends.
	IdentityProofResendInterval time.Duration
	// TlsInitialRetryInterval is the first cooldown after a client-role TLS
	// establishment fails before this session has ever established a cipher.
	// Stale provider candidates otherwise keep one handshake in flight
	// continuously: each timeout is followed immediately by the next ping's
	// send-sequence acquisition. Application traffic already falls back to
	// plaintext, so the cooldown is lazy (no timer) and affects only the
	// opportunistic encryption retry, not packet delivery.
	//
	// Sessions with an established cipher deliberately bypass this cooldown:
	// their prompt re-handshake is the idle/resume recovery path when the peer
	// lost its responder state. Zero disables the cooldown.
	TlsInitialRetryInterval time.Duration
	// TlsInitialRetryStagger spreads retries for a provider window across a
	// deterministic peer-specific interval. Without it, candidates that
	// entered the window together time out together and turn the cooldown
	// boundary into a CPU/control burst. The stagger is bounded by
	// TlsInitialRetryMaxInterval and uses no random state or timer.
	TlsInitialRetryStagger time.Duration
	// TlsInitialRetryMaxInterval caps exponential pre-establishment cooldown.
	// It includes any stagger. Values below TlsInitialRetryInterval are treated
	// as the initial interval.
	TlsInitialRetryMaxInterval time.Duration
	// NewPeerClientPublicKeyFetcher, when non-nil, is invoked once per per-peer
	// session at creation with the peer's ClientId. The returned per-session
	// fetcher is invoked at most once, asynchronously, the first time the
	// peer's long-lived public client identity key is learned from a contract
	// (`SetPeerClientPublicKey`). The session compares the returned key against
	// the contract-supplied key and logs a loud warning on mismatch; today no
	// further action is taken (the contract-supplied key is still used). This
	// is an early-warning signal for a platform substituting keys in contracts
	// (a possible MITM attack); a future iteration will harden this into a
	// refusal to trust the substituted key.
	//
	// The per-session factory shape is deliberate. The fetcher is held only by
	// the session; releasing the session makes the fetcher and any state it
	// captures eligible for GC. A shared fetcher would invite a manager-wide
	// per-peer cache that grows unboundedly with the number of peers ever
	// talked to. The factory makes the session-bounded lifetime explicit.
	//
	// A typical implementation just closes over a `*BringYourApi` and
	// the peerId:
	//
	//   func(peerId Id) func(context.Context) ([]byte, error) {
	//       return func(ctx context.Context) ([]byte, error) {
	//           r, err := api.GetClientKeySync(&GetClientKeyArgs{ClientId: peerId})
	//           if err != nil { return nil, err }
	//           return r.PublicKey, nil
	//       }
	//   }
	//
	// Leaving nil disables the cross-check entirely.
	NewPeerClientPublicKeyFetcher func(peerId Id) func(ctx context.Context) ([]byte, error)

	// NewPeerClientKeyHistoryFetcher, when non-nil, resolves a peer's SIGNED
	// client-key registration history. Same per-session factory shape, and the
	// same lifetime rationale, as `NewPeerClientPublicKeyFetcher`.
	//
	// This is the strong form of the cross-check above. The unsigned `/key`
	// comparison only catches a platform inconsistent between two of its own
	// channels; a signed history forces a substituting platform to sign the
	// substitution, inside a hash chain it cannot fork without leaving two
	// permanently attributable histories for one client id. See DESIGNNOTES3.
	//
	// An empty history (no error) means the peer has no signed registration —
	// a legacy client, or a platform that does not run the signed path at all.
	// That is tier P in DESIGNNOTES3 §2 and is handled by the ratchet, not by
	// refusing outright. An ERROR means the evidence could not be obtained,
	// which is an availability failure and must never be treated as evidence
	// of substitution (DESIGNNOTES3 §5.3).
	NewPeerClientKeyHistoryFetcher func(peerId Id) func(ctx context.Context) ([][]byte, error)

	// NewPeerClientKeyHistoryResultFetcher, when non-nil, resolves the same
	// signed history as `NewPeerClientKeyHistoryFetcher`, as the whole answer
	// of `/key/<peer_id>/history`: the history and, for a PQ-on client that
	// asked for it, the platform's post-quantum attestation of its head (G6,
	// PLATFORM-AUTH.md §11). Same factory shape and the same error contract.
	// Used in place of `NewPeerClientKeyHistoryFetcher` when both are set.
	NewPeerClientKeyHistoryResultFetcher func(peerId Id) func(ctx context.Context) (*GetClientKeyHistoryResult, error)

	// PlatformAuthPolicy, when non-nil, checks the post-quantum attestation of
	// each signed history a Required session verifies, for a PQ-on client
	// (G6): it holds the pinned roots that certify the key-history signer,
	// whether the client is PQ-on, and the counts it reports. It is the
	// client strategy's policy (`ClientStrategy.PlatformAuthPolicy`). Nil
	// checks nothing. In log mode a failed attestation is counted and the
	// session goes on as before; see `PlatformKeyHistoryRefuseFromRelease`.
	PlatformAuthPolicy *PlatformAuthPolicy

	// RequirePostQuantumIdentity is strict post-quantum identity
	// (PQ-IDENTITY.md §3.6), the end state for post-quantum clients: under
	// EncryptionModeRequired every peer must prove the post-quantum identity
	// key the platform lists for it, and a peer the platform lists with none
	// fails closed. Off, a Required session still checks every listed peer and
	// refuses its downgrade, and seals classically only with a peer listed
	// without a key. No effect in the other modes.
	//
	// Off by default, because the platform starts strict by itself: once 80%
	// of the seal-proven providers list a post-quantum key (owner decision D8),
	// its discovery answers say so (`FindProviders2Result.PostQuantumIdentityStrict`)
	// and the window generator sets this on every Required window client it
	// makes afterwards. Set here, it makes this client strict; the window
	// generator's own switch (`ApiMultiClientGeneratorSettings.RequirePostQuantumIdentity`)
	// also asks discovery for listed providers only.
	RequirePostQuantumIdentity bool

	// NewPeerClientKeyListingFetcher, when non-nil, reads a peer's identity
	// keys as the platform lists them (`/key/<peer_id>`: the Ed25519 key and
	// the hash of the post-quantum key beside it). Same per-session factory
	// shape as `NewPeerClientPublicKeyFetcher`. Under EncryptionModeRequired a
	// session seals only once it holds the listing for the Ed25519 key it
	// committed (PQ-IDENTITY.md §3.4). An error is an availability failure,
	// retried with backoff within the establishment timeout and never read as
	// "no key". Nil reads every peer as listing no post-quantum key.
	NewPeerClientKeyListingFetcher func(peerId Id) func(ctx context.Context) (*PeerClientKeyListing, error)
	// Peer listings a manager keeps, so a client's sessions with one peer share
	// one read. Nonpositive keeps none.
	PeerClientKeyListingCacheMaxCount int
	// How long a kept listing answers. Nonpositive keeps none.
	PeerClientKeyListingCacheTtl time.Duration
	// The wait before a session reads a peer's listing again after an error,
	// or after a listing that names another Ed25519 key, while an epoch waits
	// on it. Each later wait doubles, up to PeerClientKeyListingRetryMaxInterval.
	// Nonpositive reads again only when the next epoch starts.
	PeerClientKeyListingRetryInterval    time.Duration
	PeerClientKeyListingRetryMaxInterval time.Duration

	// TrustedClientKeySigners pins which (domain, signer) pairs may sign a
	// registration. Empty leaves only the per-peer pin below, which means
	// first contact with an unknown peer establishes rather than checks.
	TrustedClientKeySigners []ClientKeyTrustedSigner

	// PeerClientKeyPinStore persists the tier ratchet. Nil disables it, which
	// permits an operator to downgrade a peer from signed to unsigned simply
	// by withholding the history — cheaper and quieter than forging it. Nil is
	// appropriate only for tests.
	PeerClientKeyPinStore PeerClientKeyPinStore

	// MaxClientKeyHistoryGenerations bounds an accepted chain.
	MaxClientKeyHistoryGenerations int
	// Bounds admission retries after another resolver changes the pin snapshot.
	// Nonpositive values refuse admission through a configured pin store.
	MaxClientKeyPinAdmissionAttempts int

	// ProvideTlsCertificatePem, when set together with
	// `ProvideTlsPrivateKeyPem`, loads the local sequence-level TLS server-role
	// cert + private key instead of generating a fresh pair on construction.
	// Both must be PEM-encoded; the cert is one or more concatenated
	// `-----BEGIN CERTIFICATE-----` blocks (leaf first), the key a single
	// `-----BEGIN ... PRIVATE KEY-----` block. Persisting and reloading these
	// across restarts keeps the client's `EncryptedKey` cert commitment stable
	// — peers holding contracts against the old commitment still recognize the
	// cert when it shows up in a TLS handshake.
	//
	// When either field is empty the manager generates a fresh ephemeral
	// self-signed cert. Setting `ServerTlsConfig` overrides both fields.
	ProvideTlsCertificatePem []byte
	ProvideTlsPrivateKeyPem  []byte

	// RequiredCipherPollInterval is retained as the retry floor when an
	// initial handshake fails with its explicit retry cooldown disabled.
	// Cipher readiness is event-driven; this interval never delays a usable
	// cipher. Zero or negative falls back to the default retry floor.
	RequiredCipherPollInterval time.Duration

	// UnknownWrapNackMinInterval is the minimum interval between
	// EncryptedControlUnknownWrapNack emissions per session: a receiver
	// dropping a burst of undecryptable wraps nacks once per interval, not
	// once per frame. Zero or negative falls back to the default.
	UnknownWrapNackMinInterval time.Duration

	// UnknownWrapNackRestartCooldown is the minimum interval between
	// nack-triggered handshake restarts on the sealing (client-role) side.
	// The restart preserves the established cipher (rekey continuity), so
	// the cooldown bounds handshake CHURN from repeated/forged nacks — it is
	// not protecting traffic, which never stops. Zero or negative falls back
	// to the default.
	UnknownWrapNackRestartCooldown time.Duration

	// UnknownWrapNackMaxSessionCount bounds the sessions an undecryptable wrap
	// may create to carry its nack that are still live, for the whole client.
	// The nack path creates a session only for an authenticated source, the
	// one a peer's coming re-handshake will drive; at the bound it nacks
	// through sessions that already exist and creates none, leaving recovery
	// to the sealer's sequence lifecycle. A provider that restarts hears
	// undecryptable wraps from every client that was sealing to it and needs
	// one session for each of their nacks, so the default covers a busy
	// provider's clients while bounding what the path can hold to that many
	// idle sessions and their nack carriers; a phone's memory target takes
	// 16 (defaultEncryptionSettingsWithMemoryTarget). The path also creates
	// none past a quarter of MaxSessionCount. Zero or negative creates none.
	UnknownWrapNackMaxSessionCount int

	// EncryptionControlUseCompanion, when true (default), sends
	// EncryptedControl handshake packs as companion-contract traffic.
	// This is required for asymmetric contract setups where the TLS
	// responder has no regular contract back to the initiator. Set
	// false only for test configurations that disable companion
	// contracts (e.g. symmetric-provide tests).
	EncryptionControlUseCompanion bool

	// IdleTimeout governs how long an established (not in-flight) per-peer
	// session with zero references is kept registered before it is reaped.
	// Sessions are ref-counted by the send/receive sequences that use them; a
	// transport reform or brief lull between bursts can drop the ref count to
	// zero. Reaping immediately destroys the established cipher, so the next
	// burst opens a fresh session while the peer is still wrapping under the
	// prior cipher — undecryptable until a full re-handshake completes (and,
	// because the two peers reap independently, this desync is asymmetric and
	// can wedge). Keeping the session lets the next burst reuse it — cipher
	// intact, no handshake churn.
	//
	// Three regimes:
	//   < 0  keep the session in memory forever (never idle-reap),
	//   == 0 reap immediately at refs==0 (legacy behavior),
	//   > 0  keep it registered and reap it once it has been idle
	//        (unreferenced) this long (the Run loop's CancelIfIdle).
	// A handshake in flight is always kept regardless.
	//
	// DefaultClientSettings derives this as max(send-sequence idle,
	// receive-sequence idle), since the session is ref-held by both a send and
	// a receive sequence and must outlive the longer of the two.
	IdleTimeout time.Duration

	// PeerCertificateBlockLogThreshold is the V(2) diagnostic bound on reading
	// a handshake's peer certificates: tls.Conn.ConnectionState waits for a
	// handshake in progress, and a read that waited at least this long is
	// logged with its caller's stack once it returns. The read is timed on the
	// caller, so the diagnostic starts nothing. Zero or negative disables it.
	PeerCertificateBlockLogThreshold time.Duration

	// Nil test barrier pauses the actual certificate publisher after readiness.
	beforeEncryptedKeyPublishForTest func()
}

func DefaultEncryptionSettings() *EncryptionSettings {
	return defaultEncryptionSettingsWithMemoryTarget(0)
}

// The defaults for an owner's memory target. In the low-memory tier
// (memoryTargetLowTierCount: at or below 32 MiB, linear up to the defaults at
// 64 MiB) the session counts take their phone values, since no ledger charges
// a session; at or above 64 MiB, and with no target, the defaults.
func defaultEncryptionSettingsWithMemoryTarget(memoryTargetByteCount ByteCount) *EncryptionSettings {
	settings := &EncryptionSettings{
		Mode: EncryptionModeOff,
		// Bound establishment: a departed peer, undeliverable TLS flight,
		// missing identity proof, or missing contract key must fail to
		// plaintext instead of retaining epoch workers and resending a 16KB
		// control contract indefinitely. On timeout the epoch fails
		// (cipher-nil, plaintext per the opportunistic contract) and a later
		// acquire restarts a fresh epoch, so a transient wedge retries cleanly
		// instead of pinning the broken flight.
		TlsTimeout:                    60 * time.Second,
		IdentityProofResendInterval:   2 * time.Second,
		TlsInitialRetryInterval:       60 * time.Second,
		TlsInitialRetryStagger:        60 * time.Second,
		TlsInitialRetryMaxInterval:    5 * time.Minute,
		RequiredCipherPollInterval:    20 * time.Millisecond,
		EncryptionControlUseCompanion: true,
		// Signed-identity chain bound. A peer's identity key rotates rarely —
		// a provider persists its seed across restarts and only an explicit
		// logout rotates it — so a real chain is a handful of generations.
		// The bound exists to cap verification work on a hostile response,
		// where each generation costs a signature recovery and a re-marshal,
		// not to be a tight fit.
		MaxClientKeyHistoryGenerations:   64,
		MaxClientKeyPinAdmissionAttempts: 4,
		// Post-quantum identity (PQ-IDENTITY.md): strict is off here because
		// the platform starts it (owner decision D8). A window client has one
		// peer, so the cache
		// mostly shares one read across that peer's two to four sessions; the
		// bound covers a client with many peers. The listing changes only when
		// a peer publishes again, so ten minutes keeps rekeys and new sessions
		// off the api. A failed read retries from 1 s, doubling to 16 s, well
		// inside the 60 s establishment timeout.
		RequirePostQuantumIdentity:           false,
		PeerClientKeyListingCacheMaxCount:    256,
		PeerClientKeyListingCacheTtl:         10 * time.Minute,
		PeerClientKeyListingRetryInterval:    1 * time.Second,
		PeerClientKeyListingRetryMaxInterval: 16 * time.Second,
		// Undecryptable-wrap nack pacing (see EncryptedControlUnknownWrapNack
		// in the proto): the emit interval bounds nack traffic against a
		// sealing burst (one per interval per session, not per frame); the
		// restart cooldown bounds handshake churn from repeated — including
		// forged or replayed — nacks. Both sides of the exchange are
		// independently rate-limited on purpose: neither peer trusts the
		// other's pacing.
		UnknownWrapNackMinInterval:     1 * time.Second,
		UnknownWrapNackRestartCooldown: 5 * time.Second,
		// one session per client of a busy provider that restarted
		UnknownWrapNackMaxSessionCount: 1024,
		MaxSessionCount:                defaultPeerSessionLimit,
		// 0 reaps a standalone session immediately at refs==0 (<0 keeps it
		// forever, >0 idle-reaps after the timeout). DefaultClientSettings
		// overrides this with max(send-sequence idle, receive-sequence idle) so
		// the session outlives the sequences that ref-hold it.
		IdleTimeout: 0,
		// a completed handshake's certificates read at once; a read that
		// waits seconds is parked behind a handshake still in flight
		PeerCertificateBlockLogThreshold: 2 * time.Second,
	}
	// A phone provider serves at most 16 sources at its nat, each with
	// a regular and a companion session, and a window client holds two
	// to four with its one provider. 32 retain about 0.25 MiB idle and
	// 1 MiB established, against 31-34 MB idle at the default's 4096,
	// which peer churn reached because sessions outlive their sequences
	// by IdleTimeout; an idle session now makes room for a new peer's.
	settings.MaxSessionCount = memoryTargetLowTierCount(memoryTargetByteCount, settings.MaxSessionCount, 32)
	// A phone's window client is reached only by its one provider, so it
	// nacks on at most two sessions; a phone provider that restarts hears
	// from every client that was sealing to it. Sixteen idle nack
	// sessions retain about 0.1 MiB (4.4-6.5 KiB each), and a quarter of
	// MaxSessionCount, 8, bounds them first; past them the sealers
	// recover through their sequence lifecycle. The default's 1024
	// retained 6.6 MB, and 103-124 MB with their carrier send sequences.
	settings.UnknownWrapNackMaxSessionCount = memoryTargetLowTierCount(memoryTargetByteCount, settings.UnknownWrapNackMaxSessionCount, 16)
	return settings
}

// tlsInitialRetryInterval returns an overflow-safe exponential cooldown for
// the numbered pre-establishment failure. A nonpositive initial interval
// disables cooldown; the maximum is never allowed below the initial value.
func tlsInitialRetryInterval(
	initialRetryInterval time.Duration,
	maxRetryInterval time.Duration,
	failureCount int,
) time.Duration {
	if initialRetryInterval <= 0 || failureCount <= 0 {
		return 0
	}
	if maxRetryInterval < initialRetryInterval {
		maxRetryInterval = initialRetryInterval
	}
	retryInterval := initialRetryInterval
	for i := 1; i < failureCount && retryInterval < maxRetryInterval; i++ {
		remainingInterval := maxRetryInterval - retryInterval
		if remainingInterval <= retryInterval {
			retryInterval = maxRetryInterval
		} else {
			retryInterval += retryInterval
		}
	}
	return retryInterval
}

// tlsInitialRetryStagger derives a stable peer/failure phase below the given
// bound. FNV-1a is sufficient here: this is load spreading, not identity or
// security, and the manual fixed-width loop allocates no hash object.
func tlsInitialRetryStagger(
	peerId Id,
	failureCount int,
	maxStaggerInterval time.Duration,
) time.Duration {
	if maxStaggerInterval <= 0 {
		return 0
	}
	phase := uint64(1469598103934665603)
	for _, b := range peerId {
		phase ^= uint64(b)
		phase *= uint64(1099511628211)
	}
	phase ^= uint64(failureCount)
	phase *= uint64(1099511628211)
	return time.Duration(phase % uint64(maxStaggerInterval))
}

// tlsInitialRetryDelay combines exponential backoff with deterministic
// peer-specific staggering while keeping the complete delay at or below the
// configured maximum.
func tlsInitialRetryDelay(
	peerId Id,
	initialRetryInterval time.Duration,
	maxRetryInterval time.Duration,
	maxStaggerInterval time.Duration,
	failureCount int,
) time.Duration {
	retryInterval := tlsInitialRetryInterval(
		initialRetryInterval,
		maxRetryInterval,
		failureCount,
	)
	if retryInterval <= 0 {
		return 0
	}
	if maxRetryInterval < initialRetryInterval {
		maxRetryInterval = initialRetryInterval
	}
	availableStaggerInterval := maxRetryInterval - retryInterval
	if maxStaggerInterval < availableStaggerInterval {
		availableStaggerInterval = maxStaggerInterval
	}
	return retryInterval + tlsInitialRetryStagger(
		peerId,
		failureCount,
		availableStaggerInterval,
	)
}

// tlsHandshakeEpoch holds the resettable per-handshake TLS state for a
// peerEncryptionSession. Each TLS handshake — the first or any later
// re-handshake — runs in its own epoch. Resetting (see
// `buildAndStartEpochLocked`) cancels the old epoch's ctx so its goroutines
// exit, then swaps in a fresh epoch, without disturbing the session's per-peer
// state (peer key, trusted cert set, refs). The immutable fields
// (ctx/cancel/transport/tlsConn/handshakeDone/establishmentDone) are set at
// construction and read without the lock; the mutable fields are guarded by
// the owning session's stateLock.
type tlsHandshakeEpoch struct {
	ctx    context.Context
	cancel context.CancelFunc

	// epochId is this handshake generation's wire identity (see
	// EncryptedControl.epoch_id). The TLS-client role mints it at epoch
	// construction; the TLS-server role leaves it zero until it adopts the
	// initiator's id from a ClientHello. This is unauthenticated routing
	// metadata, not a persistent ordering floor. Every control this
	// epoch emits carries it, so the peer can tell a control for THIS
	// generation from one for a superseded (or newer) generation.
	epochId Id

	transport         *sequenceTlsTransport
	tlsConn           *tls.Conn
	handshakeDone     chan struct{}
	establishmentDone chan struct{}
	handshakeErr      error

	// negotiatedCurveId is the TLS key-exchange group negotiated by this
	// epoch's completed handshake (e.g. tls.X25519MLKEM768), captured in
	// `completeHandshake` and surfaced via `PeerEncryptionStates.KeyExchange`
	// so callers can tell post-quantum from classical sessions. Zero until
	// the handshake completes.
	negotiatedCurveId tls.CurveID

	// derivedTlsCipher holds the AEAD derived from the completed TLS
	// handshake. It is not exposed via `Cipher()` until the
	// post-handshake identity exchange validates the peer (see
	// `peerIdentityVerified`). Held separately so identity-proof code
	// can sign the exporter without exposing the cipher early.
	derivedTlsCipher *sequenceCipher
	// certVerified records that this epoch's own peer certificate matched the
	// trusted set. It belongs to the epoch, not the session: a rekey epoch
	// starts unverified and is marked only by a check of its own certificate
	// (see `markCertVerifiedForEpoch`).
	certVerified bool
	// tlsExporter holds the 32-byte output of
	// `ExportKeyingMaterial("urnetwork-sequence-identity-proof", ...)` from the
	// completed TLS connection. Both peers sign it with their client identity
	// keys, binding the session's negotiated key material to the long-lived
	// identities (defeats active MITM that splits the TLS session). Set once on
	// successful handshake completion; nil before that.
	tlsExporter []byte
	// identityProofSent flips true after we've sent our identity proof over the
	// wire, so we don't double-send if the handshake or the peer-key-arrival
	// path tries to trigger it again.
	identityProofSent bool
	// pendingPeerIdentityProof buffers the peer's `IdentityProof` payload when
	// it arrives before we can verify it (no `tlsExporter` yet because our TLS
	// handshake hasn't completed, or no peer public key yet).
	// `maybeVerifyPendingPeerIdentityProof` drains this when both pieces become
	// available.
	pendingPeerIdentityProof []byte
	// pendingPeerPostQuantumIdentityProof is the post-quantum proof that rode
	// with `pendingPeerIdentityProof`, kept only by a session that checks it
	// (PQ-IDENTITY.md §3.4). The two share the one pending slot.
	pendingPeerPostQuantumIdentityProof *protocol.PostQuantumIdentityProof
	// postQuantumIdentityProof is this side's post-quantum proof for the
	// epoch, made once when the peer asked and reused by the resends.
	postQuantumIdentityProof *protocol.PostQuantumIdentityProof
	// identityMode is how the peer's identity proof verified, set when
	// peerIdentityVerified is.
	identityMode PeerIdentityMode
	// peerIdentityVerified flips true after we've verified a peer identity
	// proof against `peerClientPublicKey` over `tlsExporter`. `Cipher()`
	// returns nil until this is true: an unverified session is treated as
	// unauthenticated and traffic flows in plaintext.
	peerIdentityVerified bool
	// identityFailed flips true on a definitive identity-proof
	// verification failure (wrong signature against a known peer
	// key). Sticky for the epoch: the cipher is never exposed after this.
	identityFailed bool
	// identityFailedTerminal marks an identityFailed that must never heal: a
	// verified-bad or malformed proof (a manipulation signal). An
	// identityFailed WITHOUT this flag is the identity-proof TIMEOUT — a
	// liveness bound, not a security decision — and a late valid proof
	// (e.g. a resend of a proof lost in transport churn) verifies against
	// this epoch's exporter exactly as a timely one would, so it clears the
	// tombstone and establishes the epoch (see receivePeerIdentityProof).
	// Without the heal, the peer that completed its side keeps encrypting
	// into an unauthenticated epoch that drops everything — observed as a
	// full data stall until sequence teardown.
	identityFailedTerminal bool
	// serverFlightSent flips true the first time `outboxLoop` drains a batch in
	// TLS-server role. For TLS 1.3 servers that first batch is the full server
	// flight (ServerHello + EncryptedExtensions + Cert + CertVerify +
	// Finished). Once set, the session is in the brief "sent server Finished,
	// awaiting client Finished" window where `Cipher()` flips non-nil as soon
	// as the client Finished is processed. The unwrap path uses this as the
	// only state in which `OptimisticallyDeliverHandshake` runs, so the cipher
	// is set in the same receive-loop turn that processed the inbound
	// EncryptedControl frame. All other server-side states (cipher already set,
	// handshake failed, no ClientHello processed yet) drop the wrapped frame
	// immediately, keeping the receive-loop work — and therefore the DoS
	// surface — minimal.
	serverFlightSent bool
}

// peerEncryptionSession owns the TLS state machine and derived AEAD for a
// single peer/stream pair. It is shared by every local SendSequence and
// ReceiveSequence that talks to the same peer/stream. The session lives
// inside `EncryptionSessionManager`.
type peerEncryptionSession struct {
	ctx         context.Context
	cancelCause context.CancelCauseFunc
	workers     *lifecycleAdmission

	manager *EncryptionSessionManager
	client  *Client
	peerId  Id // the other client's ClientId; the session is shared across every transport/route/stream to this peer
	role    sequenceTlsRole
	// companion is this session's identity companion (see the file header),
	// stamped onto every EncryptedControl it emits. Client role: the creating
	// SendSequence's flag. Server role: the initiator's bit from the inbound
	// ClientHello, echoed on every reply. Set once at creation.
	companion bool
	// carrierCompanion is which contract this session's EncryptedControl
	// carriers ride: `companion` for a client session, but
	// EncryptionControlUseCompanion for a server reply (the responder has no
	// regular contract back to the initiator in asymmetric setups).
	carrierCompanion bool
	// carrierForceStream mirrors the ForceStream transfer option of the most
	// recent send sequence that acquired this session (`AcquireForSend`). The
	// EncryptedControl carrier must select the SAME send sequence as the
	// application data for this peer: ForceStream keys the send sequence but
	// is invisible on the wire, so a carrier that diverges from the data path
	// (e.g. the multi-client sends data with ForceStream when AllowDirect,
	// while the carrier used the client defaults) forks a second concurrent
	// sequence whose frames the receiver cannot tell apart from the data
	// sequence — both map to the same (source, role, companion) receive head
	// slot, the newer sequence id evicts the older, and the loser's packs
	// (the data, or the ClientHello) are dropped un-acked forever. Stored
	// before the acquire-side handshake restart so the first flight already
	// rides the right sequence. Applied only to non-companion carriers (the
	// platform rejects companion stream contracts).
	carrierForceStream atomic.Bool
	// carrierNetworkPeer mirrors authenticated Network contract policy for the
	// same construction race as carrierForceStream: the first ClientHello may
	// create the sequence before the application Pack that triggered it.
	carrierNetworkPeer atomic.Bool
	logTag             string
	// true when an undecryptable wrap created this session for its nack, so the
	// manager's unknownWrapNackSessionCount counts it until it exits. Guarded
	// by the manager's stateLock, not this session's.
	unknownWrapNackCreated bool
	// true once the manager retired this idle session to admit another at
	// the session limit (retireIdleSessionWithLock), which took it out of the
	// live count. Guarded by the manager's stateLock.
	capacityRetired bool

	settings *EncryptionSettings

	// tlsConfig is the TLS config this session presents for its fixed role,
	// snapshotted from the manager's current key material at creation (in
	// `getOrCreateWithLock`, under the manager lock). Immutable for the session's
	// lifetime: every handshake epoch — the first and any re-handshake — reads it
	// without a lock. Snapshotting here is what lets `buildAndStartEpochWithLock`
	// build an epoch while holding the session lock without calling back into the
	// manager; doing so would take the manager lock under the session lock and
	// invert the manager→session order that `Release`/`CancelIfIdle` acquire them
	// in (an ABBA deadlock). Client role is always non-nil; server role is nil
	// only when no server cert is configured, which fails the epoch closed.
	tlsConfig *tls.Config

	// peerClientPublicKeyFetcher is the session's own out-of-band fetcher for
	// the peer's public client identity key, produced by
	// `EncryptionSettings.NewPeerClientPublicKeyFetcher(peerId)` at session
	// creation. Nil when the manager has no factory configured. Held by the
	// session and nowhere else; releasing the session releases this reference
	// (and any state the application's factory captured for this peer).
	peerClientPublicKeyFetcher func(ctx context.Context) ([]byte, error)

	// state (locked)
	stateLock sync.Mutex
	// epoch is the newest handshake epoch — in-flight (handshaking) or, once it
	// establishes, the established one. A client restart or an inbound
	// ClientHello on an already-established session installs a fresh in-flight
	// epoch here while `establishedEpoch` keeps serving the prior cipher
	// (gap-free rekey). nil until the first `startEpoch`. Guarded by stateLock.
	epoch *tlsHandshakeEpoch
	// establishedEpoch is the most recent epoch that completed its handshake
	// and verified the peer identity. Its cipher wraps outbound frames (see
	// `Cipher()`) and stays serving while a newer `epoch` re-handshakes in the
	// background — so a rekey never drops the cipher. nil until the first
	// successful establishment.
	establishedEpoch *tlsHandshakeEpoch
	// priorEstablishedEpoch is the established epoch from just before the
	// current one. Kept for decrypt only (not wrap): during the brief swap
	// window a peer may still send frames under the prior key before it
	// swaps to the new one. Dropped (cancelled) when superseded by the next
	// rekey.
	priorEstablishedEpoch *tlsHandshakeEpoch
	refs                  int // protected by stateLock
	// requiredSendBlockedNotified / requiredReceiveDiscardedNotified dedup
	// their respective EncryptionEvents to once per session; both reset when
	// the session seals so a later regression is reported again. Protected by
	// stateLock.
	requiredSendBlockedNotified      bool
	requiredReceiveDiscardedNotified bool
	// lastEstablishFailureReason is the most recent establishment failure for
	// this session, surfaced by `PeerEncryptionStates.FailureReason`; cleared
	// when the session seals. Protected by stateLock.
	lastEstablishFailureReason string
	// lastActivityTime is the last time a sequence acquired or released this
	// session (retain/Release). While refs is zero, the Run loop periodically
	// calls CancelIfIdle, which reaps the session once now-lastActivityTime
	// exceeds EncryptionSettings.IdleTimeout — so a transport reform or brief
	// lull reuses the live cipher instead of churning a fresh handshake.
	// Protected by stateLock.
	lastActivityTime time.Time
	// idleStateChanged coalesces retain/release/establishment transitions for
	// the positive-IdleTimeout reaper. A fixed one-item channel avoids both
	// per-poll timer churn while a session is referenced and per-notification
	// allocations on bursty sequence reform.
	idleStateChanged chan struct{}
	// Required application senders share a broadcast, not the idle reaper's
	// single-consumer token. Read/subscribe and every readiness/retry mutation
	// are paired under stateLock. Nil means no sender has subscribed yet.
	requiredCipherChanged chan struct{}
	// Pre-establishment failure backoff is session-local and checked only when
	// a later send sequence asks to restart the client-role handshake. It owns
	// no timer/goroutine and is cleared on the first established cipher.
	// Protected by stateLock.
	initialHandshakeFailureCount  int
	nextInitialHandshakeRetryTime time.Time
	// establishHoldStart is when this session's first handshake epoch began:
	// the start of the Opportunistic establish hold
	// (`EncryptionSettings.OpportunisticEstablishHold`). Zero until then.
	// Protected by stateLock.
	establishHoldStart time.Time
	// establishHoldEnded latches once that hold is over for good (the session
	// sealed, an establishment attempt failed, or the deadline passed), so
	// every later send skips stateLock.
	establishHoldEnded atomic.Bool

	// out-of-band identity fetch pacing (see
	// maybeFetchPeerClientPublicKeyForIdentity). Guarded by stateLock.
	peerKeyFetchInFlight bool
	nextPeerKeyFetchTime time.Time

	// undecryptable-wrap nack pacing (see EncryptedControlUnknownWrapNack):
	// lastUnknownWrapNackTime paces emission on the receiving side;
	// nextUnknownWrapNackRestartTime paces nack-triggered handshake restarts
	// on the sealing side. Guarded by stateLock.
	lastUnknownWrapNackTime        time.Time
	nextUnknownWrapNackRestartTime time.Time
	// The nack due to be sent, for Run to send: a later nack replaces one Run
	// has not taken yet. Guarded by stateLock.
	pendingUnknownWrapNack *protocol.EncryptedControl
	// unknownWrapNackReady wakes Run for pendingUnknownWrapNack, a one-item
	// channel as idleStateChanged is.
	unknownWrapNackReady chan struct{}
	// Stable establishment failures log once per streak. Mobile provider
	// windows can hold dozens of stale candidates; writing the same timeout
	// for every retry adds disk/logd work without adding evidence.
	// Protected by stateLock.
	establishmentFailureLogKey string
	// Nil test barrier pauses an owned child after cleanup and before joined
	// completion.
	beforeWorkerDoneForTest func(string)
	// Nil test barriers expose supervisor entry and its child-worker join.
	afterRunStartedForTest  func()
	beforeWorkerWaitForTest func()
	// Nil test barrier on the worker of an epoch's control, before the control
	// is checked against the session's epochs and sent.
	beforeEncryptedControlForTest func(*tlsHandshakeEpoch, *protocol.EncryptedControl)
	// Nil test observer borrows the constructed unknown-wrap nack before send.
	unknownWrapNackForTest func(*protocol.EncryptedControl)
	// Nil test barriers around certificate verification on send: after a send
	// takes the epoch whose cipher seals its frame, and after a certificate
	// matched but before that match is recorded.
	afterSealingEpochForTest      func()
	beforeCertVerifiedMarkForTest func()
	// Nil test barrier inside a V(2) timed peer certificate read, after its
	// start time is taken and before the connection state is read.
	beforePeerCertificateStateForTest func()
	// peerClientPublicKey is the peer's long-lived Ed25519 public identity key,
	// set via `SetPeerClientPublicKey` (from the SendSequence after a contract
	// for the peer arrives). nil until a contract has been seen; until then any
	// peer identity proof that arrives is buffered in the epoch's
	// `pendingPeerIdentityProof`. Per-peer: survives handshake resets.
	peerClientPublicKey ed25519.PublicKey
	// trustedPeerCertPems is the union of all peer cert PEM blocks the session
	// has learned — one entry per block (leaf + any intermediates), keyed by
	// the PEM bytes so duplicates from successive contracts collapse. Sources:
	//   - contracts the local sender holds for this peer
	//     (`Contract.ProvideTlsCertificate`).
	// A peer's TLS-handshake leaf cert is accepted as authentic if it matches
	// any entry. Cert rotation is tolerated: as the peer rotates its
	// `EncryptedKey` publication, new contracts carry the new cert, the set
	// grows, and both old and new certs stay trusted. Per-peer: survives
	// handshake resets.
	trustedPeerCertPems map[string]bool

	// peerClientKeyHistoryFetcher resolves the peer's signed registration
	// history. Minted per session from the settings factory, like
	// `peerClientPublicKeyFetcher`.
	peerClientKeyHistoryFetcher func(ctx context.Context) ([][]byte, error)
	// The same history as the whole answer, with its post-quantum attestation
	// (G6); used in place of peerClientKeyHistoryFetcher when set.
	peerClientKeyHistoryResultFetcher func(ctx context.Context) (*GetClientKeyHistoryResult, error)
	// keyHistoryState gates `Cipher()` when the session is required to
	// corroborate the contract-supplied identity key against signed evidence.
	// See `resolvePeerClientKeyHistory`.
	keyHistoryState         clientKeyHistoryState
	keyHistoryFetchInFlight bool
	nextKeyHistoryFetchTime time.Time

	// Post-quantum identity (PQ-IDENTITY.md; transfer_encrypt_post_quantum_identity.go).
	// The peer asked for this client's post-quantum proof on some control.
	// Sticky: a peer's mode does not change within a session.
	peerRequestedPostQuantumIdentity atomic.Bool
	// Minted per session from `NewPeerClientKeyListingFetcher`, like
	// `peerClientPublicKeyFetcher`; nil when none is configured.
	peerClientKeyListingFetcher func(ctx context.Context) (*PeerClientKeyListing, error)
	// The platform's listing of the peer's keys, the post-quantum key the
	// peer's proofs verified under, and the read pacing. Guarded by stateLock.
	peerClientKeyListing              *PeerClientKeyListing
	verifiedPeerPostQuantumKey        *protocol.VerifiedClientPostQuantumKey
	peerClientKeyListingFetchInFlight bool
	nextPeerClientKeyListingFetchTime time.Time
}

func newPeerEncryptionSession(
	parentCtx context.Context,
	manager *EncryptionSessionManager,
	client *Client,
	peerId Id,
	role sequenceTlsRole,
	settings *EncryptionSettings,
	// tlsConfig is the role's TLS config, snapshotted by the caller from the
	// manager under the manager lock (see the `tlsConfig` field).
	tlsConfig *tls.Config,
	// companion is the session's identity companion (see the `companion` field).
	companion bool,
) *peerEncryptionSession {
	ctx, cancel := context.WithCancelCause(parentCtx)
	// Client carrier rides the identity bit; a server reply always rides
	// EncryptionControlUseCompanion.
	carrierCompanion := companion
	if role == sequenceTlsRoleServer {
		carrierCompanion = settings != nil && settings.EncryptionControlUseCompanion
	}
	s := &peerEncryptionSession{
		ctx:              ctx,
		cancelCause:      cancel,
		workers:          newLifecycleAdmission(),
		manager:          manager,
		client:           client,
		peerId:           peerId,
		role:             role,
		companion:        companion,
		carrierCompanion: carrierCompanion,
		logTag:           fmt.Sprintf("%s %s c=%t %s", client.ClientTag(), role, companion, peerId),
		settings:         settings,
		tlsConfig:        tlsConfig,
		lastActivityTime: time.Now(),
		idleStateChanged: make(chan struct{}, 1),

		unknownWrapNackReady: make(chan struct{}, 1),
	}
	// Mint a per-session out-of-band peer key fetcher from the settings
	// factory. Held for the session's lifetime only — any state the returned
	// closure captures dies with the session, so the peer's key is not retained
	// across session boundaries.
	if settings != nil && settings.NewPeerClientPublicKeyFetcher != nil {
		s.peerClientPublicKeyFetcher = settings.NewPeerClientPublicKeyFetcher(peerId)
	}
	if settings != nil && settings.NewPeerClientKeyHistoryResultFetcher != nil {
		s.peerClientKeyHistoryResultFetcher = settings.NewPeerClientKeyHistoryResultFetcher(peerId)
	} else if settings != nil && settings.NewPeerClientKeyHistoryFetcher != nil {
		s.peerClientKeyHistoryFetcher = settings.NewPeerClientKeyHistoryFetcher(peerId)
	}
	if settings != nil && settings.NewPeerClientKeyListingFetcher != nil {
		s.peerClientKeyListingFetcher = settings.NewPeerClientKeyListingFetcher(peerId)
	}
	return s
}

// startWorker admits one session-owned handshake, control, or key-fetch
// worker before launch.
func (self *peerEncryptionSession) startWorker(
	name string,
	run func(),
	handlers ...any,
) bool {
	if !self.workers.start() {
		return false
	}
	go func() {
		defer self.workers.finish()
		HandleError(run, handlers...)
		if self.beforeWorkerDoneForTest != nil {
			self.beforeWorkerDoneForTest(name)
		}
	}()
	return true
}

// Run is the session's supervisor goroutine, spawned by the manager when the
// session is created. The handshake epoch is started on demand by the acquire
// / inbound-delivery paths (`startEpoch`, `reset`), not here, so re-handshakes
// can swap epochs without restarting Run. When the session ctx is cancelled
// (refs reach zero, or the manager shuts down), Run tears down the current
// epoch's transport and returns; the manager then removes the session —
// mirroring the SendBuffer / SendSequence pattern. Run also sends the
// session's unknown-wrap nacks (sendUnknownWrapNack), one at a time.
func (self *peerEncryptionSession) Run() {
	defer func() {
		self.cancelCause(tlsSessionRetired)
		self.closeTls()
		self.workers.close()
		if self.beforeWorkerWaitForTest != nil {
			self.beforeWorkerWaitForTest()
		}
		<-self.workers.Done()
	}()
	if self.afterRunStartedForTest != nil {
		self.afterRunStartedForTest()
	}

	idleTimeout := time.Duration(0)
	if self.settings != nil {
		idleTimeout = self.settings.IdleTimeout
	}

	// Idle reaping is only armed for a strictly positive timeout. Otherwise a
	// zero-ref session is reaped immediately by Release, and Run just waits for
	// cancellation.
	if 0 < idleTimeout {
		// Reap at the exact unreferenced deadline. The former fixed-period poll
		// could retain a session for nearly 2*IdleTimeout when Release happened
		// just before a poll, and allocated a timer every period even while the
		// session was referenced. State transitions wake this loop; a reusable
		// timer exists only while an established zero-reference session has an
		// actual deadline.
		var idleTimer *time.Timer
		defer func() {
			if idleTimer != nil {
				idleTimer.Stop()
			}
		}()
		for {
			if self.CancelIfIdle() {
				if self.client.log.V(1).Enabled() {
					self.client.log.Infof("[tls]%s session idle — reaped\n", self.logTag)
				}
				return
			}

			delay, deadlineSet := self.idleReapDelay(idleTimeout)
			if deadlineSet && delay <= 0 {
				continue
			}
			var timerC <-chan time.Time
			if deadlineSet {
				timerC = resetOrCreateTimer(&idleTimer, delay)
			}
			select {
			case <-self.ctx.Done():
				return
			case <-self.idleStateChanged:
				if idleTimer != nil {
					idleTimer.Stop()
				}
			case <-self.unknownWrapNackReady:
				self.sendPendingUnknownWrapNack()
			case <-timerC:
			}
		}
	}

	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.unknownWrapNackReady:
			self.sendPendingUnknownWrapNack()
		}
	}
}

func (self *peerEncryptionSession) notifyIdleStateChanged() {
	if self == nil || self.idleStateChanged == nil {
		return
	}
	select {
	case self.idleStateChanged <- struct{}{}:
	default:
	}
}

// idleReapDelay returns the remaining exact idle lifetime. A referenced or
// in-flight session has no deadline and is woken by its next state transition.
func (self *peerEncryptionSession) idleReapDelay(
	idleTimeout time.Duration,
) (delay time.Duration, deadlineSet bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < self.refs || self.handshakeInFlightLocked() {
		return 0, false
	}
	return idleTimeout - time.Since(self.lastActivityTime), true
}

// currentEpoch returns the session's current handshake epoch, or nil if
// none has been started.
func (self *peerEncryptionSession) currentEpoch() *tlsHandshakeEpoch {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.epoch
}

// isCurrentEpoch reports whether e is still the session's current epoch.
// Goroutines belonging to an epoch that has since been reset use this to
// skip side effects (e.g. sending an identity proof for a dead handshake).
func (self *peerEncryptionSession) isCurrentEpoch(e *tlsHandshakeEpoch) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.epoch == e
}

// provesIdentityWithLock reports whether e's identity proof is still owed to
// the peer: e is the newest epoch, or the established one while a newer epoch
// handshakes. This side seals with an established epoch until the newer one
// establishes, and the peer opens none of it before it has verified e's proof.
// Caller holds stateLock.
func (self *peerEncryptionSession) provesIdentityWithLock(e *tlsHandshakeEpoch) bool {
	return self.epoch == e || self.establishedEpoch == e
}

// sendsControl reports whether a control of epoch e may still be sent.
// Handshake bytes are the newest epoch's alone; an identity proof goes out as
// long as it is owed (provesIdentityWithLock).
func (self *peerEncryptionSession) sendsControl(e *tlsHandshakeEpoch, controlType protocol.EncryptedControlType) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if controlType == protocol.EncryptedControlType_EncryptedControlIdentityProof {
		return self.provesIdentityWithLock(e)
	}
	return self.epoch == e
}

// startEpoch ensures a handshake epoch exists, creating the first one if
// none has been started. Idempotent: a no-op when an epoch is already
// present. Called from the inbound-delivery paths, which reuse rather than
// restart an in-flight or established handshake.
func (self *peerEncryptionSession) startEpoch() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.epoch == nil {
		self.buildAndStartEpochWithLock()
	}
}

// restartHandshake begins a fresh handshake epoch for a client-role send
// sequence — the mechanism that lets a lost responder session recover, since
// every new client send re-initiates. A handshake already in flight is left to
// complete (so repeated send sequences don't thrash it). The established epoch,
// if any, keeps serving its cipher while the new handshake runs in the
// background, so the rekey is gap-free.
func (self *peerEncryptionSession) restartHandshake() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.handshakeInFlightLocked() {
		// An establishment is already in flight; let its TLS and identity
		// proof finish rather than thrashing a new one on every send
		// sequence. A failed/timed-out epoch is no longer in flight and is
		// replaced here, so a transient route failure can recover.
		return
	}
	if self.establishedEpoch == nil &&
		time.Now().Before(self.nextInitialHandshakeRetryTime) {
		// The data sequence remains usable in plaintext. Retrying is lazy:
		// the first send-sequence acquisition after this deadline starts it,
		// so stale candidates consume no timer or resident retry goroutine.
		return
	}
	self.buildAndStartEpochWithLock()
}

// recordInitialHandshakeFailureWithLock advances bounded exponential retry
// state only while no cipher has ever established. Caller holds stateLock.
func (self *peerEncryptionSession) recordInitialHandshakeFailureWithLock(
	now time.Time,
) {
	if self.establishedEpoch != nil || self.settings == nil {
		return
	}
	defer self.notifyRequiredCipherChangedWithLock()
	// A duration needs at most 63 doublings to reach its representation
	// ceiling. Saturating also keeps adversarially long-lived sessions from
	// overflowing the counter.
	if self.initialHandshakeFailureCount < 63 {
		self.initialHandshakeFailureCount += 1
	} else {
		self.initialHandshakeFailureCount = 63
	}
	retryDelay := tlsInitialRetryDelay(
		self.peerId,
		self.settings.TlsInitialRetryInterval,
		self.settings.TlsInitialRetryMaxInterval,
		self.settings.TlsInitialRetryStagger,
		self.initialHandshakeFailureCount,
	)
	if retryDelay <= 0 {
		self.nextInitialHandshakeRetryTime = time.Time{}
		return
	}
	self.nextInitialHandshakeRetryTime = now.Add(retryDelay)
}

// clearInitialHandshakeFailureWithLock clears pre-establishment retry state
// after a cipher establishes. Caller holds stateLock.
func (self *peerEncryptionSession) clearInitialHandshakeFailureWithLock() {
	self.initialHandshakeFailureCount = 0
	self.nextInitialHandshakeRetryTime = time.Time{}
	self.establishmentFailureLogKey = ""
}

// shouldLogEstablishmentFailureWithLock reports whether a stable failure key
// starts a new streak. Caller holds stateLock.
func (self *peerEncryptionSession) shouldLogEstablishmentFailureWithLock(
	failureKey string,
) bool {
	if failureKey == "" || self.establishmentFailureLogKey == failureKey {
		return false
	}
	self.establishmentFailureLogKey = failureKey
	return true
}

// reset starts a fresh handshake epoch when a definitively new handshake must
// begin — a server seeing a new inbound ClientHello after the prior handshake
// finished. Like `restartHandshake` it preserves the established epoch's cipher
// until the new handshake establishes.
func (self *peerEncryptionSession) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.buildAndStartEpochWithLock()
}

// buildAndStartEpochWithLock builds a fresh in-flight epoch (new in-memory
// transport + tls.Conn in the session's role) and launches its
// handshake/outbox/timeout goroutines bound to the epoch's own ctx. A stale
// in-flight epoch is abandoned (cancelled), but the established epoch is left
// running so its cipher keeps serving wrap/decrypt until the new epoch
// establishes (gap-free rekey). Caller holds stateLock.
func (self *peerEncryptionSession) buildAndStartEpochWithLock() {
	if self.ctx.Err() != nil {
		return
	}
	if self.establishHoldStart.IsZero() {
		self.establishHoldStart = time.Now()
	}
	if self.epoch != nil && self.epoch != self.establishedEpoch {
		self.epoch.cancel()
	}
	ctx, cancel := context.WithCancelCause(self.ctx)
	recoverWorker := func() { cancel(tlsWorkerRecovery) }
	e := &tlsHandshakeEpoch{
		ctx:               ctx,
		cancel:            func() { cancel(tlsEpochRetired) },
		transport:         newSequenceTlsTransport(ctx),
		handshakeDone:     make(chan struct{}),
		establishmentDone: make(chan struct{}),
	}
	// the initiator names the generation; the responder adopts the name from
	// the inbound ClientHello (see deliverHandshake)
	if self.role == sequenceTlsRoleClient {
		e.epochId = NewId()
	}
	// Use the role's TLS config snapshotted at session creation (see the
	// `tlsConfig` field). Reading it here — instead of calling back into
	// self.manager.ClientTlsConfig()/ServerTlsConfig() — keeps this path from
	// taking the manager lock while holding the session lock, which would invert
	// the manager→session lock order Release/CancelIfIdle rely on (ABBA deadlock).
	tlsCfg := self.tlsConfig
	if tlsCfg == nil {
		// No usable config: no server cert, or a required session whose
		// config has no post-quantum group. Fail the epoch closed so the
		// cipher stays nil, matching a never-completed handshake.
		e.handshakeErr = fmt.Errorf("%s tls config unavailable", self.role)
		close(e.handshakeDone)
		close(e.establishmentDone)
		self.epoch = e
		self.notifyRequiredCipherChangedWithLock()
		self.notifyIdleStateChanged()
		return
	}
	switch self.role {
	case sequenceTlsRoleClient:
		e.tlsConn = tls.Client(e.transport, tlsCfg)
	case sequenceTlsRoleServer:
		if 0 < len(tlsCfg.Certificates) && tlsCfg.Certificates[0].Leaf != nil {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof(
					"[tls]%s server presenting cert subject=%q\n",
					self.logTag, tlsCfg.Certificates[0].Leaf.Subject.String(),
				)
			}
		}
		e.tlsConn = tls.Server(e.transport, tlsCfg)
	}
	self.epoch = e
	self.notifyRequiredCipherChangedWithLock()
	// a session that checks post-quantum identity reads the peer's listing
	// while TLS runs, so it is usually in hand when the peer's proof arrives
	self.startPeerClientKeyListingFetchWithLock()

	// drain TLS outbox → outbound EncryptedControl
	self.startWorker("TLS outbox", func() { self.outboxLoop(e) }, recoverWorker)
	// drive the TLS handshake
	self.startWorker("TLS handshake", func() { self.runHandshake(e) }, recoverWorker)
	// Bound the complete TLS + identity-proof establishment. A TLS-only
	// timeout leaves a successfully handshaken epoch waiting forever when the
	// peer proof or contract key never arrives, which in turn pins the
	// session's goroutines and prevents zero-reference idle reaping.
	if 0 < self.settings.TlsTimeout {
		self.startWorker(
			"TLS establishment timeout",
			func() { self.establishmentTimeoutWatcher(e) },
			recoverWorker,
		)
	}
}

func (self *peerEncryptionSession) runHandshake(e *tlsHandshakeEpoch) {
	err := e.tlsConn.HandshakeContext(e.ctx)
	self.completeHandshake(e, err)
}

func (self *peerEncryptionSession) establishmentTimeoutWatcher(e *tlsHandshakeEpoch) {
	select {
	case <-e.ctx.Done():
		return
	case <-e.establishmentDone:
		return
	case <-time.After(self.settings.TlsTimeout):
	}

	handshakeDone := isClosed(e.handshakeDone)
	if !handshakeDone {
		// Give the TLS run loop a synthetic timeout error if it has not
		// completed. completeHandshake closes establishmentDone and cancels
		// every worker tied to this failed epoch.
		self.completeHandshake(
			e,
			fmt.Errorf("tls handshake timeout after %s", self.settings.TlsTimeout),
		)
		return
	}

	logFailure := false
	timedOut := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.epoch != e || e == self.establishedEpoch ||
			e.identityFailed || e.peerIdentityVerified ||
			isClosed(e.establishmentDone) {
			return false
		}
		e.identityFailed = true
		close(e.establishmentDone)
		self.recordInitialHandshakeFailureWithLock(time.Now())
		logFailure = self.shouldLogEstablishmentFailureWithLock(
			"identity proof timeout",
		)
		self.lastEstablishFailureReason = "identity proof timeout"
		return true
	}()
	if !timedOut {
		return
	}
	self.notifyIdleStateChanged()
	if e.cancel != nil {
		e.cancel()
	}
	if logFailure {
		self.client.log.Errorf(
			"[tls]%s identity proof timeout after %s; epoch left unauthenticated\n",
			self.logTag,
			self.settings.TlsTimeout,
		)
		// establishment failure (a lost proof, not a failed verification):
		// event cadence matches the log coalescing above
		if self.manager != nil {
			self.manager.encryptionEvent(&EncryptionEvent{
				PeerId: self.peerId,
				Type:   EncryptionEventEstablishFailed,
				Reason: "identity proof timeout",
			})
		}
	}
	self.CancelIfIdle()
}

// outboxLoop ships what the epoch's TLS writes as handshake controls. It ends
// with the epoch, or once a successful handshake's last flight is shipped: the
// session uses its tls.Conn only for HandshakeContext, which writes nothing
// after it returns, and for ConnectionState. No ticket follows a successful
// handshake (SessionTicketsDisabled), a close writes nothing (closeTls closes
// the transport, never the tls.Conn), and a rekey is a new epoch with its own
// loop. Success is the handshake goroutine's: only HandshakeContext returning
// nil completes the epoch without an error, so every write it made is in the
// outbox before handshakeDone closes, and the loop takes them first. A failed
// handshake keeps the loop until the epoch ends, which completeHandshake does
// right after (the timeout watcher can fail an epoch whose HandshakeContext
// is still running).
//
// Each batch is sent on this worker (sendEncryptedControlInline), so an epoch
// holds one worker for its handshake controls, not one more for each batch: a
// batch's send worker lived until its carrier took it, and a carrier slow to
// take one held a worker for every batch TLS wrote meanwhile. A batch waits
// for the one before it to be taken; what TLS writes meanwhile waits in the
// outbox (its writes never block) and goes as the next batch, in the order it
// was written, as one control where it was several.
func (self *peerEncryptionSession) outboxLoop(e *tlsHandshakeEpoch) {
	batchIndex := 0
	handshakeDone := e.handshakeDone
	for {
		b, err := e.transport.TakeOutbox(e.ctx, handshakeDone)
		if err == errSequenceTlsOutboxDrained {
			// closed under the session lock after handshakeErr was set
			if e.handshakeErr != nil {
				handshakeDone = nil
				continue
			}
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[tls]%s outbox loop exit: handshake done\n", self.logTag)
			}
			return
		}
		if err != nil {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[tls]%s outbox loop exit: %s\n", self.logTag, err)
			}
			return
		}
		// TakeOutbox returns buffered bytes even after the epoch ctx is
		// cancelled; don't emit handshake bytes for an epoch that has been
		// reset out from under us.
		select {
		case <-e.ctx.Done():
			return
		default:
		}
		if len(b) == 0 {
			continue
		}
		var firstByte byte
		if 0 < len(b) {
			firstByte = b[0]
		}
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s outbox batch %d: %d bytes (record type 0x%02x)\n",
				self.logTag, batchIndex, len(b), firstByte,
			)
		}
		var afterSent func()
		if batchIndex == 0 && self.role == sequenceTlsRoleClient &&
			self.client.peerCapabilityRecorder != nil {
			// a client-role epoch's first batch is its ClientHello: capability
			// evidence that this client asked the peer for a session, recorded
			// once the send path has accepted it rather than when produced
			afterSent = func() {
				self.client.peerCapabilityRecorder.observeE2eAttempt(self.peerId)
			}
		}
		batchIndex += 1
		// In TLS-server role the first outbox batch is the server flight
		// (containing the server's Finished). Mark the "awaiting client
		// Finished" state (see `serverFlightSent`) so the unwrap path knows it
		// may deliver the client's second flight optimistically. Idempotent.
		if self.role == sequenceTlsRoleServer {
			self.markServerFlightSent(e)
		}
		self.sendEncryptedControlInline(e, &protocol.EncryptedControl{
			ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
			Payload:     b,
			SessionRole: self.role.toProtobuf(),
			Companion:   self.companion,
		}, afterSent)
	}
}

func (self *peerEncryptionSession) markServerFlightSent(e *tlsHandshakeEpoch) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	e.serverFlightSent = true
}

// isClosed reports whether a struct{} signal channel has been closed.
func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// isClientHelloRecord reports whether b begins with a TLS handshake record
// (content type 22) whose first handshake message is a ClientHello
// (message type 1). ClientHello is sent unencrypted, so its message type
// is in the clear at offset 5, right after the 5-byte TLS record header.
// Used by the TLS-server role to detect that the peer has started a new
// handshake (vs. a stale post-completion record).
func isClientHelloRecord(b []byte) bool {
	return 6 <= len(b) && b[0] == 22 && b[5] == 1
}

// peerCertificatesOfEpoch returns the peer cert chain observed during the
// epoch's completed TLS handshake, or nil if the handshake has not
// completed (or the epoch is nil).
func (self *peerEncryptionSession) peerCertificatesOfEpoch(e *tlsHandshakeEpoch) []*x509.Certificate {
	if e == nil || e.tlsConn == nil {
		return nil
	}
	// V(2) diagnostic: tls.Conn.ConnectionState() acquires the handshake mutex
	// and blocks until any in-progress handshake completes. The read is timed
	// here, on the caller, and one that waited past the threshold is logged
	// with the stack it parked (e.g. a SendSequence Run loop) once it returns.
	// It starts no worker: a send sequence reads the certificates on every
	// sealed write until they are verified.
	threshold := time.Duration(0)
	if self.settings != nil {
		threshold = self.settings.PeerCertificateBlockLogThreshold
	}
	var state tls.ConnectionState
	if 0 < threshold && self.client.log.V(2).Enabled() {
		startTime := time.Now()
		if self.beforePeerCertificateStateForTest != nil {
			self.beforePeerCertificateStateForTest()
		}
		state = e.tlsConn.ConnectionState()
		if blocked := time.Since(startTime); threshold <= blocked {
			self.client.log.Infof("[tls][peercert-block]ConnectionState() blocked %s (handshake in progress)\n%s", blocked, debug.Stack())
		}
	} else {
		state = e.tlsConn.ConnectionState()
	}
	if !state.HandshakeComplete {
		return nil
	}
	return state.PeerCertificates
}

// sendEncryptedControl pushes an EncryptedControl through the normal Pack
// flow to this session's peer. The enqueue is bound to the epoch, not the
// longer-lived session: timeout/reset must release a control pack blocked by
// intentional send backpressure and must not inject stale TLS bytes into the
// replacement epoch (sendsControl). If a current live epoch cannot enqueue
// because all send sequences closed, the session is closed so the next Acquire
// starts fresh.
// afterSent, when not nil, runs on the send worker once the send path has
// accepted the control, and never when it did not.
func (self *peerEncryptionSession) sendEncryptedControl(
	e *tlsHandshakeEpoch,
	ec *protocol.EncryptedControl,
	afterSent func(),
) {
	if e == nil || self.client == nil || self.client.sendBuffer == nil {
		return
	}
	self.startWorker("encrypted control send", func() {
		self.sendEncryptedControlOnWorker(e, ec, afterSent)
	}, func() { self.cancelCause(tlsWorkerRecovery) })
}

// sendEncryptedControl on a worker the caller already runs, which waits for
// the enqueue: a worker that sends one control after another, such as the
// identity proof resend, starts none per control. A panic of the send is
// recovered as the send worker's is.
func (self *peerEncryptionSession) sendEncryptedControlInline(
	e *tlsHandshakeEpoch,
	ec *protocol.EncryptedControl,
	afterSent func(),
) {
	if e == nil || self.client == nil || self.client.sendBuffer == nil {
		return
	}
	HandleError(func() {
		self.sendEncryptedControlOnWorker(e, ec, afterSent)
	}, func() { self.cancelCause(tlsWorkerRecovery) })
}

// The send of sendEncryptedControl, on its worker.
func (self *peerEncryptionSession) sendEncryptedControlOnWorker(
	e *tlsHandshakeEpoch,
	ec *protocol.EncryptedControl,
	afterSent func(),
) {
	if self.beforeEncryptedControlForTest != nil {
		self.beforeEncryptedControlForTest(e, ec)
	}
	if e.ctx == nil || !self.sendsControl(e, ec.ControlType) || e.ctx.Err() != nil {
		return
	}
	// stamp this epoch's wire identity so the peer can route the control
	// to the matching generation (zero = not yet adopted by a responder,
	// which leaves the field unset and the legacy behavior)
	if epochId := self.epochIdOf(e); epochId != (Id{}) {
		ec.EpochId = epochId.Bytes()
	}
	// every control of a session that checks post-quantum identity asks
	// for the peer's proof, the handshake bytes first of all
	self.stampPostQuantumIdentityRequest(ec)
	// Carry the EC on this session's (peer, companion, role) send sequence,
	// keeping the session it drives referenced for the handshake. The
	// carrier rides `carrierCompanion`'s contract, decoupled from the
	// identity `companion` that keys the session and tags the EC.
	// `carrierForceStream` keeps the carrier on the same send sequence as
	// the acquiring data path (see the field doc).
	sent := self.client.sendBuffer.SendEncryptedControl(
		e.ctx,
		self.peerId,
		self.role,
		ec,
		self.companion,
		self.carrierCompanion,
		self.carrierForceStream.Load(),
		self.carrierNetworkPeer.Load(),
	)
	if sent {
		if afterSent != nil {
			afterSent()
		}
	} else if e.ctx.Err() == nil && self.isCurrentEpoch(e) {
		self.closeWithCause(tlsControlEnqueueRejected)
	}
}

// epochIdOf reads an epoch's wire identity under the state lock.
func (self *peerEncryptionSession) epochIdOf(e *tlsHandshakeEpoch) Id {
	if e == nil {
		return Id{}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return e.epochId
}

// completeHandshake sets the AEAD cipher (or records the error) and notifies
// the outcome of the handshake. Runs at most once. On failure the
// session stays cipher-nil — encryption is a binary property of
// `Cipher() != nil`, so an unset cipher is the same as never having one:
// subsequent traffic flows in plaintext.
func (self *peerEncryptionSession) completeHandshake(e *tlsHandshakeEpoch, err error) {
	logFailure := false
	var cancellationOwner *tlsCancellationOwner
	// read under the lock for the capability evidence below
	negotiatedCurveId := tls.CurveID(0)
	done := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		select {
		case <-e.handshakeDone:
			return false
		default:
		}
		if err == nil {
			state := e.tlsConn.ConnectionState()
			record, proof, deriveErr := deriveSequenceSecrets(state)
			err = deriveErr
			if err == nil {
				// The cipher becomes eligible only after the peer proves its identity.
				e.derivedTlsCipher, e.tlsExporter = record, proof
				e.negotiatedCurveId, negotiatedCurveId = state.CurveID, state.CurveID
			}
		}
		e.handshakeErr = err
		close(e.handshakeDone)
		if err != nil && e.establishmentDone != nil && !isClosed(e.establishmentDone) {
			close(e.establishmentDone)
		}
		if err != nil && self.epoch == e {
			self.recordInitialHandshakeFailureWithLock(time.Now())
			logFailure = self.shouldLogEstablishmentFailureWithLock(err.Error())
			if logFailure && err == context.Canceled {
				// Read before failure cleanup cancels the epoch itself.
				cancellationOwner = tlsHandshakeCancellationOwner(e.ctx)
			}
			self.lastEstablishFailureReason = err.Error()
		}
		return true
	}()
	if !done {
		return
	}
	if err == nil && self.role == sequenceTlsRoleClient {
		// capability evidence: the peer's responder answered this client's
		// ClientHello with this group, whether or not a newer epoch has since
		// replaced this one. Recorded before the identity proof below can
		// seal the epoch. A handshake the peer initiated is not evidence of
		// its responder: its group is this client's choice, not the peer's.
		self.client.peerCapabilityRecorder.observeE2eHandshake(self.peerId, negotiatedCurveId)
	}
	self.notifyIdleStateChanged()
	if err != nil {
		// Stop the TLS handshake/outbox and any epoch-bound control enqueue.
		// Merely closing handshakeDone leaves those workers parked until the
		// whole session's much longer idle lifetime.
		if e.cancel != nil {
			e.cancel()
		}
	}
	// If this epoch has already been reset out from under us, don't emit
	// an identity proof bound to a dead handshake — just wake subscribers
	// so they re-read the (now superseded) state. An epoch the peer's early
	// proof has established since is not dead: this side seals with it.
	if !self.sendsControl(e, protocol.EncryptedControlType_EncryptedControlIdentityProof) {
		return
	}
	if err == nil || logFailure {
		logTlsHandshake(self.client.log, self.logTag, negotiatedCurveId, err)
	}
	if err == nil {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s completeHandshake: cipher derived, exporter %d bytes — starting identity proof exchange\n",
				self.logTag, len(e.tlsExporter),
			)
		}
		if self.role == sequenceTlsRoleClient {
			logTlsHandshakePeerCert(self.client.log, self.logTag, self.peerCertificatesOfEpoch(e))
		}
		// Send our identity proof and try to verify any peer proof
		// that arrived early. Both happen on completed-handshake
		// success; on failure neither path is meaningful.
		self.sendIdentityProofOnce(e)
		self.maybeVerifyPendingPeerIdentityProof(e)
		self.startWorker("identity proof resend", func() {
			self.resendIdentityProofForEstablishment(e)
		}, e.cancel)
	} else if logFailure {
		self.client.log.Errorf("[tls]%s completeHandshake failed: %s\n", self.logTag, err)
		// event cadence deliberately matches the log coalescing above, so a
		// retry loop against a departed peer does not flood the callback
		var source string
		if cancellationOwner != nil {
			cancellationOwner.record(self.role, self.companion)
			source = cancellationOwner.name
		}
		if self.manager != nil {
			self.manager.encryptionEvent(&EncryptionEvent{
				PeerId:             self.peerId,
				Type:               EncryptionEventEstablishFailed,
				Reason:             err.Error(),
				CancellationSource: source,
			})
		}
	}
	if err != nil {
		// Release a zero-reference session that called Release while this
		// handshake was still in flight. With IdleTimeout==0 there is no
		// periodic reap loop to revisit that transition.
		self.CancelIfIdle()
	}
}

// sendIdentityProofOnce signs the TLS exporter output with the local
// client key and ships it to the peer in an
// `EncryptedControl{IdentityProof}`. Runs at most once per session
// (`identityProofSent` flag). Safe to call before the manager's client key is
// configured: we log and skip — without a client key the session is
// unauthenticated and the peer will (correctly) never grant us authentication,
// so the cipher never becomes observable and traffic stays plaintext.
func (self *peerEncryptionSession) sendIdentityProofOnce(e *tlsHandshakeEpoch) {
	exporter, payload, skipReason := func() ([]byte, []byte, string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if e.identityProofSent {
			return nil, nil, "already sent"
		}
		if len(e.tlsExporter) == 0 {
			return nil, nil, "no tls exporter (handshake not done?)"
		}
		if self.manager == nil || self.manager.clientKeyManager == nil {
			return nil, nil, "no client key manager configured"
		}
		e.identityProofSent = true
		return e.tlsExporter, self.manager.clientKeyManager.Sign(e.tlsExporter), ""
	}()
	if exporter == nil || payload == nil {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[tls]%s sendIdentityProofOnce skipped: %s\n", self.logTag, skipReason)
		}
		return
	}
	ec := &protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlIdentityProof,
		Payload:     payload,
		SessionRole: self.role.toProtobuf(),
		Companion:   self.companion,
	}
	// the peer's request rode its handshake controls, so it is known here
	self.attachPostQuantumIdentityProof(e, ec)
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof(
			"[tls]%s sendIdentityProofOnce: signing %d-byte exporter, sending %d-byte proof (post-quantum %t)\n",
			self.logTag, len(exporter), len(payload), ec.PostQuantumIdentityProof != nil,
		)
	}
	self.sendEncryptedControl(e, ec, nil)
}

// resendIdentityProofForEstablishment re-sends the local identity proof on
// IdentityProofResendInterval for the establishment window (TlsTimeout). The
// proof is otherwise sent exactly once, and a one-shot control message can be
// lost to transport or sequence churn (observed: a wire-indistinguishable
// sequence retire mid-handshake dropped it) — the peer's epoch then waits its
// full TlsTimeout for a proof that will never arrive while data frames under
// the new cipher are undecryptable. Resending is unilateral and cheap: the
// receive side dedups verified proofs. Local establishment is deliberately NOT
// a stop condition — the asymmetric case (their proof arrived, ours was lost)
// leaves the peer waiting after we are locally established. Nor is a newer
// epoch, while e stays the established one (provesIdentityWithLock): the
// newer ClientHello waits, in order, behind what e sealed.
//
// Each resend is sent on this worker (sendEncryptedControlInline), so a
// session holds one worker for the window, not one more for each resend: a
// resend's send worker lived until its carrier took it, and a stalled carrier
// held one for every resend of the window. A resend waits for the one before
// it to be taken, as the next could be taken no sooner.
func (self *peerEncryptionSession) resendIdentityProofForEstablishment(e *tlsHandshakeEpoch) {
	interval := self.settings.IdentityProofResendInterval
	if interval <= 0 {
		return
	}
	window := self.settings.TlsTimeout
	if window <= 0 {
		window = 60 * time.Second
	}
	deadline := time.Now().Add(window)
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(interval):
		}
		// back off multiplicatively: each control resend can retire a
		// wire-indistinguishable sibling sequence (a force-stream flap under
		// simultaneous dual-session establishment), so later resends trade
		// healing latency for wire stability
		interval = min(2*interval, window)
		if deadline.Before(time.Now()) {
			// the peer's own establishment window has passed; a later
			// re-handshake owns recovery from here
			return
		}
		payload, ok := func() ([]byte, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if !self.provesIdentityWithLock(e) || e.identityFailed || !e.identityProofSent {
				return nil, false
			}
			if len(e.tlsExporter) == 0 {
				return nil, false
			}
			if self.manager == nil || self.manager.clientKeyManager == nil {
				return nil, false
			}
			return self.manager.clientKeyManager.Sign(e.tlsExporter), true
		}()
		if !ok {
			return
		}
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[tls]%s resend identity proof\n", self.logTag)
		}
		ec := &protocol.EncryptedControl{
			ControlType: protocol.EncryptedControlType_EncryptedControlIdentityProof,
			Payload:     payload,
			SessionRole: self.role.toProtobuf(),
			Companion:   self.companion,
		}
		// a resend carries the same post-quantum proof as the first send
		self.attachPostQuantumIdentityProof(e, ec)
		self.sendEncryptedControlInline(e, ec, nil)
	}
}

// maybeVerifyPendingPeerIdentityProof tries to verify a buffered peer
// identity-proof payload. The proof can arrive over the wire before either of
// its prerequisites: our TLS handshake completing (no `tlsExporter` yet) or the
// peer's public client key being set via `SetPeerClientPublicKey` (contract not
// delivered yet). Called from any path that could fill in the missing piece:
// `completeHandshake`, `DeliverEncryptedControl(IdentityProof, ...)`, and
// `SetPeerClientPublicKey`. Operates on the given epoch (the proof binds that
// epoch's exporter); a nil epoch is a no-op.
//
// A session that checks post-quantum identity (`EncryptionModeRequired`) also
// needs the platform's listing for the committed peer key, read while TLS runs
// and waited for here; then the post-quantum half decides as in PQ-IDENTITY.md
// §3.4. A post-quantum failure fails the epoch exactly as a bad Ed25519 proof
// does. Verification runs outside stateLock, and the first decision applied to
// an epoch is final.
func (self *peerEncryptionSession) maybeVerifyPendingPeerIdentityProof(e *tlsHandshakeEpoch) {
	if e == nil {
		return
	}
	// what one verification reads, snapshotted under the lock
	type verifyInput struct {
		payload           []byte
		exporter          []byte
		peerPub           ed25519.PublicKey
		epochId           Id
		checksPostQuantum bool
		listed            *PeerClientPostQuantumKeyListing
		postQuantumProof  *protocol.PostQuantumIdentityProof
		verifiedKey       *protocol.VerifiedClientPostQuantumKey
	}
	input, ready, skipReason := func() (verifyInput, bool, string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if e.peerIdentityVerified {
			return verifyInput{}, false, "already verified"
		}
		if e.identityFailed {
			return verifyInput{}, false, "identity already marked failed"
		}
		if len(e.pendingPeerIdentityProof) == 0 {
			return verifyInput{}, false, "no peer identity proof received yet"
		}
		if len(e.tlsExporter) == 0 {
			return verifyInput{}, false, "tls exporter not derived (handshake not done)"
		}
		if len(self.peerClientPublicKey) != ed25519.PublicKeySize {
			return verifyInput{}, false, "peer client public key not yet known"
		}
		// Snapshot under the lock; verification (ed25519 check) is
		// cheap but we don't want to hold the lock across it.
		input := verifyInput{
			payload:  e.pendingPeerIdentityProof,
			exporter: e.tlsExporter,
			peerPub:  self.peerClientPublicKey,
			epochId:  e.epochId,
		}
		if self.checksPostQuantumIdentity() {
			listed, ok := self.peerPostQuantumKeyListingWithLock(self.peerClientPublicKey)
			if !ok {
				// no answer for the committed key yet: wait for it, never
				// seal classically for want of one
				self.startPeerClientKeyListingFetchWithLock()
				return verifyInput{}, false, "post-quantum key listing not yet known"
			}
			input.checksPostQuantum = true
			input.listed = listed
			input.postQuantumProof = e.pendingPeerPostQuantumIdentityProof
			input.verifiedKey = self.verifiedPeerPostQuantumKey
		}
		return input, true, ""
	}()
	if !ready {
		if skipReason == "peer client public key not yet known" {
			// the proof (or the handshake) got here first: resolve the key
			// through the out-of-band fetcher — the only identity source
			// when no contract has carried one
			self.maybeFetchPeerClientPublicKeyForIdentity()
		}
		if self.client.log.V(2).Enabled() {
			self.client.log.Infof("[tls]%s maybeVerifyPendingPeerIdentityProof skipped: %s\n", self.logTag, skipReason)
		}
		return
	}
	ok := VerifyClientKeySignature(input.peerPub, input.exporter, input.payload)
	failureReason := "peer identity proof verification failed"
	identityMode := PeerIdentityModeClassical
	var postQuantum peerPostQuantumIdentityDecision
	if ok && input.checksPostQuantum {
		postQuantum = decidePeerPostQuantumIdentity(
			input.listed,
			self.settings.RequirePostQuantumIdentity,
			input.postQuantumProof,
			input.verifiedKey,
			self.role.complement().toProtobuf(),
			self.peerId,
			self.client.ClientId(),
			input.epochId,
			input.exporter,
		)
		if postQuantum.failure != "" {
			ok = false
			failureReason = postQuantum.failure
		} else {
			identityMode = postQuantum.mode
		}
	}
	logFailure := false
	// set under the lock when e is promoted, for the capability evidence below
	sealed := false
	sealedCurveId := tls.CurveID(0)
	applied, identityFailed := func() (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if e.peerIdentityVerified || e.identityFailed {
			// a concurrent verification of the same proof decided first
			return false, false
		}
		e.pendingPeerIdentityProof = nil
		e.pendingPeerPostQuantumIdentityProof = nil
		if ok {
			e.peerIdentityVerified = true
			e.identityMode = identityMode
			if postQuantum.verifiedKey != nil {
				self.verifiedPeerPostQuantumKey = postQuantum.verifiedKey
			}
			// Promote e to the established epoch only if it is still the
			// current one. A newer epoch (a restart that superseded e) must
			// win; establishing a stale epoch would serve an outdated cipher.
			if self.epoch == e {
				self.markEstablishedWithLock(e)
				sealed = true
				sealedCurveId = e.negotiatedCurveId
			}
			if e.establishmentDone != nil && !isClosed(e.establishmentDone) {
				close(e.establishmentDone)
			}
			return true, false
		} else {
			e.identityFailed = true
			e.identityFailedTerminal = true
			if e.establishmentDone != nil && !isClosed(e.establishmentDone) {
				close(e.establishmentDone)
			}
			if postQuantum.proofMissing {
				// the peer may have gone back to a release without the key:
				// the next epoch reads a fresh listing
				self.dropPeerClientKeyListingWithLock()
			}
			if self.epoch == e {
				self.recordInitialHandshakeFailureWithLock(time.Now())
				logFailure = self.shouldLogEstablishmentFailureWithLock(failureReason)
			}
			self.lastEstablishFailureReason = failureReason
			return true, true
		}
	}()
	if !applied {
		return
	}
	self.notifyIdleStateChanged()
	if ok {
		if self.manager != nil {
			self.manager.recordIdentityMode(identityMode)
		}
		// always-on: one line per established session, the on-device signal
		// that the e2e identity chain completed for this peer
		self.client.log.Infof("[tls]%s peer identity proof verified (identity %s) — cipher is now usable\n", self.logTag, identityMode)
		if sealed && self.role == sequenceTlsRoleClient {
			// capability evidence for a session this client initiated, as the
			// handshake's is, recorded before the callbacks below so a Sealed
			// event's consumer already reads it
			self.client.peerCapabilityRecorder.observeE2eSealed(self.peerId, sealedCurveId, self)
		}
		// the established + identity-verified peer set grew (or the
		// established epoch swapped): the only promote path runs above
		self.manager.peerIdentityChanged()
		self.manager.notifySessionSealed(self)
	} else {
		if postQuantum.failure != "" && self.manager != nil {
			self.manager.recordPostQuantumIdentityFailure()
		}
		if identityFailed {
			if e.cancel != nil {
				e.cancel()
			}
			// cryptographic identity failure: sticky for the epoch, fired on
			// the flip edge (not coalesced with the log throttle — an active
			// verification failure is always worth surfacing)
			if self.manager != nil {
				self.manager.encryptionEvent(&EncryptionEvent{
					PeerId: self.peerId,
					Type:   EncryptionEventIdentityFailed,
					Reason: failureReason,
				})
			}
		}
		if logFailure {
			self.client.log.Errorf(
				"[tls]%s peer identity proof FAILED: %s (peer key %d bytes, exporter %d bytes, sig %d bytes) — session left unauthenticated\n",
				self.logTag, failureReason, len(input.peerPub), len(input.exporter), len(input.payload),
			)
		}
	}
	// Release a zero-reference session after either final establishment
	// outcome. In particular, success used to leave IdleTimeout==0 sessions
	// registered because only failure revisited a Release that occurred while
	// establishment was in flight.
	self.CancelIfIdle()
}

// SetPeerClientPublicKey records the peer's long-lived Ed25519 public
// identity key for this session. Called from the SendSequence when a
// contract for the peer arrives (the contract carries the peer's
// public key in `destination_client_public_key`). Once set, the
// session can verify a buffered peer identity proof; if a proof
// already arrived, this triggers verification immediately.
//
// First-write-wins for the key value: a later call with a matching key is a
// no-op; one with a different key is logged and ignored (indicating either a
// bug in the platform's contract authoring or, more concerning, an MITM
// substituting different keys in different contracts to the same peer — either
// way, refusing to switch keys mid-session is the safe behavior).
func (self *peerEncryptionSession) SetPeerClientPublicKey(pub ed25519.PublicKey) {
	if len(pub) != ed25519.PublicKeySize {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s SetPeerClientPublicKey rejected: key length %d (expected %d)\n",
				self.logTag, len(pub), ed25519.PublicKeySize,
			)
		}
		return
	}
	changed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if len(self.peerClientPublicKey) == 0 {
			self.peerClientPublicKey = append(ed25519.PublicKey(nil), pub...)
			// Arm the signed-identity gate in the same critical section that
			// commits the key, so there is no window in which the key is
			// trusted and the gate is not yet armed.
			if self.keyHistoryRequiredWithLock() {
				self.keyHistoryState = clientKeyHistoryPending
				self.notifyRequiredCipherChangedWithLock()
			}
			return true
		}
		if !bytes.Equal(self.peerClientPublicKey, pub) {
			self.client.log.Errorf(
				"[tls]%s peer client public key mismatch with prior commitment — refusing to rotate mid-session\n",
				self.logTag,
			)
		}
		return false
	}()
	if changed {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[tls]%s peer client public key set (first-time)\n", self.logTag)
		}
		self.maybeVerifyPendingPeerIdentityProof(self.currentEpoch())
		// Out-of-band cross-check: ask the per-session fetcher (typically the
		// platform's unauthenticated `/key/<peerId>` API) for this peer's public
		// key and log a loud warning if it disagrees with what the contract just
		// told us. Once per session (`changed` is true only on the first set)
		// and asynchronously, so the contract-processing path never blocks on an
		// HTTP round trip. Today we only log on mismatch; the contract-supplied
		// key is still trusted. The fetched key is compared and discarded, never
		// retained on the session.
		if self.peerClientPublicKeyFetcher != nil {
			contractPub := append(ed25519.PublicKey(nil), pub...)
			self.startWorker("peer key cross-check", func() {
				self.crossCheckPeerClientPublicKey(contractPub)
			})
		}
		// Signed-identity resolution (DESIGNNOTES3). Unlike the cross-check
		// above this is not advisory: under `EncryptionModeRequired` it holds
		// the cipher until the contract-supplied key is corroborated, and a
		// verified disagreement is terminal for the session.
		self.resolvePeerClientKeyHistory(append(ed25519.PublicKey(nil), pub...))
	}
}

// crossCheckPeerClientPublicKey fetches the peer's public client key via the
// session's per-session fetcher (set from
// `EncryptionSettings.NewPeerClientPublicKeyFetcher` at session creation) and
// compares it against `contractPub` — the value the contract just delivered to
// `SetPeerClientPublicKey`. A mismatch is logged loudly: the platform is either
// (a) racing different contracts with inconsistent keys (data bug) or (b)
// substituting keys to mount a MITM (security bug). Today, log only — the
// contract-supplied key is still trusted for cert and identity-proof
// verification; a future iteration will harden this to refuse the substituted
// key. The fetched key lives only on the goroutine stack: not stored on the
// session, not cached by the manager.
func (self *peerEncryptionSession) crossCheckPeerClientPublicKey(contractPub ed25519.PublicKey) {
	fetched, err := self.peerClientPublicKeyFetcher(self.ctx)
	if err != nil {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[key]%s peer public-key fetch failed: %s\n", self.logTag, err)
		}
		return
	}
	if len(fetched) == 0 {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[key]%s peer public-key fetch returned no key (peer has not published yet)\n", self.logTag)
		}
		return
	}
	if len(fetched) != ed25519.PublicKeySize {
		self.client.log.Errorf(
			"[key]%s peer public-key fetch returned %d bytes (expected %d)\n",
			self.logTag, len(fetched), ed25519.PublicKeySize,
		)
		return
	}
	if !bytes.Equal(fetched, contractPub) {
		self.client.log.Errorf(
			"[key]%s CONTRACT vs FETCHED peer client public key MISMATCH for %s — possible platform MITM (today: log only, contract value still trusted)\n",
			self.logTag, self.peerId,
		)
		return
	}
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[key]%s peer public-key cross-check OK\n", self.logTag)
	}
}

// PeerClientPublicKey returns the recorded peer public key (may be
// nil if none has been set yet). Read under stateLock and returned by
// value so callers can use it without coordination.
func (self *peerEncryptionSession) PeerClientPublicKey() ed25519.PublicKey {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.peerClientPublicKey) == 0 {
		return nil
	}
	return append(ed25519.PublicKey(nil), self.peerClientPublicKey...)
}

// DeliverEncryptedControl is called by a ReceiveSequence when it sees a
// TransferEncryptedControl frame addressed to this session's peer.
//
// Two control types are recognized:
//
//   - `EncryptedControlHandshake`: raw TLS handshake bytes, fed into the
//     per-peer TLS transport for the state machine to process. `Client.run`
//     may have already applied this same payload via
//     `OptimisticallyDeliverHandshake` (for bytes arriving in the
//     awaiting-client-Finished window) — if so, the handshake has completed by
//     now and the state machine no longer reads from `transport.inbox`, so
//     re-delivering would just enlarge the inbox to no purpose. Skip when
//     `handshakeDone` is already closed.
//
//   - `EncryptedControlIdentityProof`: the peer's Ed25519 signature over the
//     TLS exporter output, made with its long-lived client identity key.
//     Verified against the peer's public client key (set via
//     `SetPeerClientPublicKey` from contract data). Verifies immediately if
//     both the peer key and our exporter are available; otherwise buffered and
//     retried as those become available. Success flips `peerIdentityVerified`,
//     at which point `Cipher()` exposes the AEAD; failure flips `identityFailed`
//     (sticky), permanently keeping the cipher hidden so the session stays
//     plaintext.
func (self *peerEncryptionSession) DeliverEncryptedControl(ec *protocol.EncryptedControl) {
	// before the handshake bytes reach TLS, so this side's first identity
	// proof already answers the request
	self.observePostQuantumIdentityRequest(ec)
	// epoch_id is the control's generation (see the proto). Unset means a
	// pre-epoch peer, which keeps the legacy behavior for that control.
	var epochId Id
	if raw := ec.GetEpochId(); 0 < len(raw) {
		parsed, err := IdFromBytes(raw)
		if err != nil {
			// A malformed named generation is not a legacy unset control.
			return
		}
		epochId = parsed
	}
	switch ec.ControlType {
	case protocol.EncryptedControlType_EncryptedControlHandshake:
		self.deliverHandshake(ec.Payload, epochId)
	case protocol.EncryptedControlType_EncryptedControlIdentityProof:
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s DeliverEncryptedControl(IdentityProof): received %d-byte proof\n",
				self.logTag, len(ec.Payload),
			)
		}
		self.receivePeerIdentityProofControlForEpoch(ec.Payload, ec.GetPostQuantumIdentityProof(), epochId)
	case protocol.EncryptedControlType_EncryptedControlUnknownWrapNack:
		// epochId here is the epoch the PEER can read (unset = none), not
		// this control's generation — see the proto doc
		self.handleUnknownWrapNack(epochId)
	default:
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s DeliverEncryptedControl: unknown control type %v (%d bytes)\n",
				self.logTag, ec.ControlType, len(ec.Payload),
			)
		}
	}
}

// Routes TLS bytes to their generation. Only a server receiving ClientHello
// may adopt a peer-supplied id or replace its current handshake. Clients own
// their ids and ignore foreign responses. Legacy untagged controls retain
// their ordered-delivery behavior.
//
// Id ordering filters stragglers only while TLS is in flight with a positive
// TlsTimeout. Disabling that bound also disables the ordering preference.
// Once that attempt completes, fails, or is canceled, any ClientHello may
// retry: epoch_id is outside the signed TLS exporter and cannot establish a
// permanent lower bound, even after peer identity verification. The established
// cipher keeps serving throughout a replacement handshake.
func (self *peerEncryptionSession) deliverHandshake(payload []byte, epochId Id) {
	e := func() *tlsHandshakeEpoch {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.ctx.Err() != nil {
			return nil
		}
		e := self.epoch
		var current Id
		if e != nil {
			current = e.epochId
		}
		order := self.settings != nil && self.settings.TlsTimeout > 0
		switch selectSequenceHandshake(self.role, isClientHelloRecord(payload), e.acceptsHandshakeWithLock(), order, current, epochId) {
		case handshakeIgnore:
			return nil
		case handshakeStart:
			self.buildAndStartEpochWithLock()
			e = self.epoch
		}
		if !e.acceptsHandshakeWithLock() || e.transport == nil {
			return nil
		}
		if self.role == sequenceTlsRoleServer && isClientHelloRecord(payload) && e.epochId == (Id{}) {
			e.epochId = epochId
		}
		return e
	}()
	if e == nil {
		return
	}
	var firstByte byte
	if 0 < len(payload) {
		firstByte = payload[0]
	}
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof(
			"[tls]%s DeliverEncryptedControl(Handshake): feeding %d bytes (record type 0x%02x) to TLS state\n",
			self.logTag, len(payload), firstByte,
		)
	}
	// Selection and adoption share one lock. A concurrent reset may retire
	// this captured epoch, but cannot redirect these bytes into its successor.
	e.transport.Deliver(payload)
}

// receivePeerIdentityProof buffers the peer's identity-proof payload
// and attempts verification. If the peer key and our TLS exporter are
// both already known, verification runs immediately. Otherwise the
// payload sits in `pendingPeerIdentityProof` and gets retried by
// `maybeVerifyPendingPeerIdentityProof` whenever one of the missing
// pieces becomes available (TLS handshake completes;
// `SetPeerClientPublicKey` is called).
//
// A second proof arriving while one is already buffered, or after a definitive
// verification (success or failure), is ignored: a session has at most one
// identity-proof exchange, and a second proof is either a benign retransmit or
// a manipulation attempt — either way, refusing to re-evaluate is safe.
func (self *peerEncryptionSession) receivePeerIdentityProof(payload []byte) {
	self.receivePeerIdentityProofForEpoch(payload, Id{})
}

// Routes a proof only to an already matching generation. A proof signs its
// TLS exporter, not epoch_id: a foreign id cannot name an unnamed responder,
// reset an existing handshake, or consume its pending-proof slot. ClientHello
// owns responder convergence; the client owns its locally minted generations.
func (self *peerEncryptionSession) receivePeerIdentityProofForEpoch(payload []byte, epochId Id) {
	self.receivePeerIdentityProofControlForEpoch(payload, nil, epochId)
}

// The identity proof of one control, with the post-quantum proof that rode
// beside its Ed25519 payload, if any. Both wire delivery paths, the in-order
// one and the receive loop's optimistic one, carry the post-quantum proof:
// one that dropped it would fill the single pending slot with a proof that
// fails a listed peer. A session that does not check post-quantum identity
// ignores it.
func (self *peerEncryptionSession) receivePeerIdentityProofControlForEpoch(
	payload []byte,
	postQuantumProof *protocol.PostQuantumIdentityProof,
	epochId Id,
) {
	// The proof binds the current epoch's exporter; ensure an epoch exists to
	// buffer it against (a proof can race ahead of our handshake completing).
	self.startEpoch()
	e := self.currentEpoch()
	if e == nil {
		return
	}
	stored, identityFailed, skipReason := func() (bool, bool, string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.epoch != e || (epochId != (Id{}) && e.epochId != epochId) {
			return false, false, "foreign handshake generation"
		}
		if e.peerIdentityVerified {
			return false, false, "already verified"
		}
		if e.identityFailed {
			if e.identityFailedTerminal {
				return false, false, "identity already failed"
			}
			if len(e.tlsExporter) == 0 {
				return false, false, "identity timed out with no exporter"
			}
			// the identity window timed out before any proof arrived (the
			// one-shot proof was lost to churn and this is its late resend).
			// The proof binds this epoch's exporter, so verifying late is as
			// sound as verifying on time: clear the timeout tombstone and
			// evaluate the proof.
			e.identityFailed = false
		}
		if len(e.pendingPeerIdentityProof) != 0 {
			return false, false, "another proof already buffered"
		}
		if len(payload) != ed25519.SignatureSize {
			// invalid shape; record as failed to keep the session
			// from ever exposing its cipher.
			e.identityFailed = true
			e.identityFailedTerminal = true
			if e.establishmentDone != nil && !isClosed(e.establishmentDone) {
				close(e.establishmentDone)
			}
			if self.epoch == e {
				self.recordInitialHandshakeFailureWithLock(time.Now())
			}
			return false, true, fmt.Sprintf("malformed sig length %d (expected %d)", len(payload), ed25519.SignatureSize)
		}
		e.pendingPeerIdentityProof = append([]byte(nil), payload...)
		if postQuantumProof != nil && self.checksPostQuantumIdentity() {
			// copied: the control's bytes may belong to a receive buffer
			e.pendingPeerPostQuantumIdentityProof = &protocol.PostQuantumIdentityProof{
				Kind:      postQuantumProof.Kind,
				PublicKey: bytes.Clone(postQuantumProof.PublicKey),
				Signature: bytes.Clone(postQuantumProof.Signature),
			}
		}
		return true, false, ""
	}()
	if !stored {
		if identityFailed {
			self.notifyIdleStateChanged()
			if e.cancel != nil {
				e.cancel()
			}
			self.CancelIfIdle()
		}
		// already have a proof in flight, in a final identity state, or marked
		// failure because the payload was malformed.
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[tls]%s receivePeerIdentityProof skipped: %s\n", self.logTag, skipReason)
		}
		return
	}
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[tls]%s receivePeerIdentityProof buffered %d-byte proof — attempting verify\n", self.logTag, len(payload))
	}
	self.maybeVerifyPendingPeerIdentityProof(e)
}

// OptimisticallyDeliverHandshake feeds handshake payload bytes directly
// into the per-peer TLS transport from `Client.run` — bypassing the
// ReceiveSequence drain that would otherwise reach the session via
// `DeliverEncryptedControl`. The intent is to set the cipher in the same
// receive-loop turn that processed the inbound EncryptedControl frame, so any
// wrapped app-data frames in the immediately-following reads find the cipher
// already set rather than being dropped.
//
// This compatibility entry accepts only an unnamed legacy epoch. Named wire
// controls use the generation-aware entry below; the in-order path owns
// convergence and any legacy control received during a named generation.
//
// Called from the single-threaded receive loop, so it must not block:
// `transport.Deliver` just appends to the inbox under a quick lock and notifies
// the runHandshake goroutine to wake and read.
//
// The normal-path `DeliverEncryptedControl` still sees this EC frame when the
// ReceiveSequence drains it; by then the handshake is (almost always) complete
// and the redelivery short-circuits via the `handshakeDone` check. The tiny
// race window where both paths deliver the same bytes just leaves a few KB in
// the inbox — bounded by the client second flight size.
//
// Within the exact generation, a retransmitted ClientHello must still wait
// for ordered deduplication. A record prefix alone cannot distinguish an old
// generation's Finished, so the structural and epoch checks are both required.
// In TLS 1.3 the legitimate client second flight starts with either:
//   - record type 20 (legacy `ChangeCipherSpec`, sent for middlebox
//     compatibility), or
//   - record type 23 (encrypted `application_data`, how post-handshake-secrets
//     handshake messages are wrapped).
//
// A ClientHello (initial or HRR retry) is record type 22 — caught by this
// filter. Anything else (unencrypted alert at type 21, etc.) is not a
// legitimate client-second-flight prefix either. Skip and let the
// ReceiveSequence's normal dedupe handle the retransmit (it short-circuits if
// duplicate, applies correctly if new — its sequence-number bookkeeping is what
// makes feeding bytes to the TLS state machine safe).
func (self *peerEncryptionSession) OptimisticallyDeliverHandshake(payload []byte) {
	self.optimisticallyDeliverHandshakeForEpoch(payload, Id{})
}

// Delivers only to the exact already-started generation named by the control.
// Capture the epoch and all eligibility under one lock, so a concurrent reset
// cannot redirect an older Finished into the replacement's TLS state.
func (self *peerEncryptionSession) optimisticallyDeliverHandshakeForEpoch(payload []byte, epochId Id) {
	// isClientSecondFlightPrefix: the first byte of `payload` is a TLS 1.3
	// record content type that can start a legitimate client second flight: 20
	// (legacy ChangeCipherSpec) or 23 (encrypted application_data carrying
	// handshake messages). Type 22 (unencrypted Handshake) is rejected — that's
	// ClientHello and HRR retry ClientHello, the messages a sender retransmits
	// before our server flight reached them. Type 21 (Alert) is rejected too —
	// alerts after handshake-secrets are derived are encrypted under type 23.
	isClientSecondFlightPrefix := func() bool {
		if len(payload) == 0 {
			return false
		}
		switch payload[0] {
		case 20, 23:
			return true
		default:
			return false
		}
	}
	if !isClientSecondFlightPrefix() {
		var firstByte byte
		if 0 < len(payload) {
			firstByte = payload[0]
		}
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s OptimisticallyDeliverHandshake filtered out: %d bytes, first byte 0x%02x (not a client-second-flight prefix)\n",
				self.logTag, len(payload), firstByte,
			)
		}
		return
	}
	e := func() *tlsHandshakeEpoch {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		e := self.epoch
		if self.ctx.Err() != nil || self.role != sequenceTlsRoleServer || !e.acceptsHandshakeWithLock() || e.transport == nil ||
			!e.serverFlightSent || e.epochId != epochId {
			return nil
		}
		return e
	}()
	if e == nil {
		return
	}
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof(
			"[tls]%s OptimisticallyDeliverHandshake: feeding %d bytes (record type 0x%02x) to TLS state\n",
			self.logTag, len(payload), payload[0],
		)
	}
	// A later reset can retire this captured epoch, but cannot change which
	// transport receives the bytes. The normal ordered path owns convergence.
	e.transport.Deliver(payload)
}

// RequireEncryption reports whether this session runs in
// `EncryptionModeRequired`. When true, the send path must not fall back to
// plaintext for application data (see `SendSequence.Pack` and
// `writeMaybeWrappedBytes`): a nil cipher means "wait or refuse", not "send in
// the clear".
func (self *peerEncryptionSession) RequireEncryption() bool {
	return self.settings != nil && self.settings.Mode == EncryptionModeRequired
}

// Returns the compatibility retry floor for failed initial handshakes with
// no configured cooldown. Readiness notifications do not wait for this timer.
func (self *peerEncryptionSession) RequiredCipherPollInterval() time.Duration {
	if self.settings != nil && 0 < self.settings.RequiredCipherPollInterval {
		return self.settings.RequiredCipherPollInterval
	}
	return 20 * time.Millisecond
}

// TlsTimeoutSetting returns the session's establishment timeout setting
// (`EncryptionSettings.TlsTimeout`), 0 when no settings are configured. The
// Required entry gate uses it as the "waited suspiciously long" threshold for
// the once-per-session blocked event.
func (self *peerEncryptionSession) TlsTimeoutSetting() time.Duration {
	if self.settings != nil {
		return self.settings.TlsTimeout
	}
	return 0
}

// NotifyRequiredSendBlocked fires `EncryptionEventRequiredSendBlocked` once
// per unsealed session; the flag resets when the session seals
// (`notifySessionSealed`). Called by the SendSequence entry gate when an
// application send is refused — or has waited past `TlsTimeout` — under
// `EncryptionModeRequired`.
func (self *peerEncryptionSession) NotifyRequiredSendBlocked(reason string) {
	fire := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.requiredSendBlockedNotified {
			return false
		}
		self.requiredSendBlockedNotified = true
		return true
	}()
	if fire && self.manager != nil {
		self.manager.encryptionEvent(&EncryptionEvent{
			PeerId: self.peerId,
			Type:   EncryptionEventRequiredSendBlocked,
			Reason: reason,
		})
	}
}

// NotifyRequiredReceiveDiscarded fires
// `EncryptionEventRequiredReceiveDiscarded` once per unsealed session; the
// flag resets when the session seals. Called by the ReceiveSequence gate when
// plaintext application frames from the peer are discarded under
// `EncryptionModeRequired`.
func (self *peerEncryptionSession) NotifyRequiredReceiveDiscarded(reason string) {
	fire := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.requiredReceiveDiscardedNotified {
			return false
		}
		self.requiredReceiveDiscardedNotified = true
		return true
	}()
	if fire && self.manager != nil {
		self.manager.encryptionEvent(&EncryptionEvent{
			PeerId: self.peerId,
			Type:   EncryptionEventRequiredReceiveDiscarded,
			Reason: reason,
		})
	}
}

// encryptionStateSnapshot reads this session's contribution to
// `PeerEncryptionStates` under the state lock.
func (self *peerEncryptionSession) encryptionStateSnapshot() (
	sealed bool,
	establishing bool,
	keyExchange tls.CurveID,
	identityMode PeerIdentityMode,
	failureReason string,
) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.establishedEpoch != nil && self.establishedEpoch.peerIdentityVerified {
		sealed = true
		keyExchange = self.establishedEpoch.negotiatedCurveId
		identityMode = self.establishedEpoch.identityMode
		if identityMode == PeerIdentityModeNone {
			// an epoch verified before identity modes existed checked Ed25519
			identityMode = PeerIdentityModeClassical
		}
	}
	establishing = self.handshakeInFlightLocked()
	failureReason = self.lastEstablishFailureReason
	return
}

// A probe's current ordinary sending epoch, using the same cipher gate as
// application sends. Called outside the recorder lock; no packet-path work
// is added, and a retired or companion session supplies no positive proof.
func (self *peerEncryptionSession) capabilitySession() PeerCapabilitySession {
	if self.role != sequenceTlsRoleClient || self.companion || self.ctx.Err() != nil {
		return PeerCapabilitySession{}
	}
	clientId := self.client.ClientId()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.cipherWithLock() == nil {
		return PeerCapabilitySession{}
	}
	return PeerCapabilitySession{
		ClientId:    clientId,
		EpochId:     self.establishedEpoch.epochId,
		KeyExchange: tlsKeyExchangeName(self.establishedEpoch.negotiatedCurveId),
		PostQuantum: isPostQuantumKeyExchange(self.establishedEpoch.negotiatedCurveId),
	}
}

// Cipher returns the AEAD cipher, or nil if the session can't safely
// wrap/unwrap application frames. Nil means "treat as plaintext for this peer."
// The AEAD is withheld until both:
//   - the TLS handshake has completed successfully (cipher derived),
//   - the peer's identity proof has been verified against the peer's
//     long-lived public client key.
//
// If either prerequisite fails — TLS handshake errors out, identity proof
// verifies to the wrong signature, or never arrives — the cipher stays nil for
// the session's lifetime and traffic flows in plaintext. This matches the
// "cipher is a binary property of the session" wire semantics (see
// `writeMaybeWrappedBytes`): peers that can't mutually authenticate fall back
// to plaintext rather than encrypted-but-unauthenticated.
func (self *peerEncryptionSession) Cipher() *sequenceCipher {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.cipherWithLock()
}

// Returns the cipher while the caller holds stateLock, so a required sender
// can subscribe and read the same readiness generation atomically.
func (self *peerEncryptionSession) cipherWithLock() *sequenceCipher {
	// Signed-identity gate (DESIGNNOTES3 §5.1). Until the peer's identity key
	// is corroborated against signed evidence, the cipher is withheld exactly
	// as it is withheld before the identity proof verifies: to every caller an
	// unresolved peer is indistinguishable from an unfinished handshake, and
	// the Required send gate already parks application data on `Cipher()`.
	//
	// Withholding rather than tearing down is deliberate. The contract key is
	// still committed internally, so the cert chain and the identity proof
	// verify normally; what does not happen is any application byte leaving
	// for, or being accepted from, a peer whose key the platform may have
	// chosen. A rejected resolution is terminal and never re-enters pending.
	if !self.keyHistoryAdmitsApplicationWithLock() {
		if self.client.log.V(2).Enabled() {
			self.client.log.V(2).Infof(
				"[key]%s Cipher()=nil: signed identity %s\n", self.logTag, self.keyHistoryState,
			)
		}
		return nil
	}
	if self.establishedEpoch == nil {
		if self.client.log.V(2).Enabled() {
			// V(2) only (called per send): trace the specific reason the
			// cipher isn't available so the caller can correlate plaintext
			// writes to the underlying gate.
			reason := "no established epoch"
			if e := self.epoch; e != nil {
				reason = "tls handshake not done"
				if e.derivedTlsCipher != nil {
					if e.identityFailed {
						reason = "identity proof verification FAILED"
					} else if len(self.peerClientPublicKey) == 0 {
						reason = "peer client public key not yet known"
					} else if len(e.pendingPeerIdentityProof) == 0 {
						reason = "peer identity proof not yet received"
					} else {
						reason = "identity verification pending"
					}
				}
			}
			self.client.log.V(2).Infof("[tls]%s Cipher()=nil: %s\n", self.logTag, reason)
		}
		return nil
	}
	// Rekey continuity (both modes, 2026-08): while a replacement handshake is
	// in flight the established epoch's cipher keeps serving, so a rekey never
	// reopens a plaintext window. The receiver retains the outgoing epoch's
	// cipher through the swap (`decryptCiphers` returns [established, prior]),
	// so these frames stay readable; a frame that races a double promotion (or
	// a peer that lost its session entirely and is rebuilding) fails to
	// decrypt, drops, and is resent wrapped under whatever epoch is current at
	// resend time — a bounded delivery delay (establishment + a resend
	// interval) traded for never downgrading to plaintext mid-rekey.
	//
	// Contract-only controls have their own plaintext bootstrap pin, including
	// during rekey. They cannot rely on a retained cipher the peer may have lost.
	return self.establishedEpoch.derivedTlsCipher
}

// Snapshots the complete Required gate and its next state edge. Only client
// sessions without a usable epoch may drive an initial retry. Terminal signed
// identity failures cannot be repaired by repeatedly starting TLS workers.
func (self *peerEncryptionSession) requiredCipherState() (*sequenceCipher, <-chan struct{}, bool, time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.requiredCipherChanged == nil {
		self.requiredCipherChanged = make(chan struct{})
	}
	changed := self.requiredCipherChanged
	cipher := self.cipherWithLock()
	retry := self.establishedEpoch == nil && !self.handshakeInFlightLocked() &&
		self.keyHistoryState != clientKeyHistoryRejected &&
		self.keyHistoryState != clientKeyHistoryStoreUnavailable
	return cipher, changed, retry, self.nextInitialHandshakeRetryTime
}

// establishHoldPending reports, without stateLock, whether the Opportunistic
// establish hold (`EncryptionSettings.OpportunisticEstablishHold`) can still
// apply to this session. False is final.
func (self *peerEncryptionSession) establishHoldPending() bool {
	return self.settings != nil &&
		self.settings.Mode == EncryptionModeOpportunistic &&
		0 < self.settings.OpportunisticEstablishHold &&
		!self.establishHoldEnded.Load()
}

// establishHoldState snapshots the Opportunistic establish hold. holding is
// true while an application send should keep waiting for the session's first
// cipher, until deadline at the latest; changed is the readiness broadcast the
// Required gate waits on, which sealing, an establishment failure and a new
// epoch all fire. A hold that is over for good latches establishHoldEnded.
// Before any establishment has started (a server-role session before the
// peer's ClientHello) there is nothing to wait for yet, and nothing latches.
func (self *peerEncryptionSession) establishHoldState(now time.Time) (holding bool, changed <-chan struct{}, deadline time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.establishedEpoch != nil || 0 < self.initialHandshakeFailureCount {
		self.establishHoldEnded.Store(true)
		return false, nil, time.Time{}
	}
	if self.establishHoldStart.IsZero() {
		return false, nil, time.Time{}
	}
	deadline = self.establishHoldStart.Add(self.settings.OpportunisticEstablishHold)
	if !now.Before(deadline) {
		self.establishHoldEnded.Store(true)
		return false, nil, time.Time{}
	}
	if self.requiredCipherChanged == nil {
		self.requiredCipherChanged = make(chan struct{})
	}
	return true, self.requiredCipherChanged, deadline
}

// Wakes every Required sender, but owns no worker and never consumes the
// reaper's notification. Call only with stateLock held after a state change.
func (self *peerEncryptionSession) notifyRequiredCipherChangedWithLock() {
	if self.requiredCipherChanged != nil {
		close(self.requiredCipherChanged)
		self.requiredCipherChanged = make(chan struct{})
	}
}

// Contract-only controls precede handshake bytes in the reliable sequence.
// A retained application cipher cannot bootstrap a peer that lost that cipher.
// An unsuccessful replacement is still unresolved; its timeout must not make
// a later control depend on the same old cipher again.
func (self *peerEncryptionSession) contractControlNeedsPlaintext() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.keyHistoryAdmitsApplicationWithLock() {
		return true
	}
	return self.establishedEpoch == nil || self.establishedEpoch.derivedTlsCipher == nil ||
		self.epoch != self.establishedEpoch
}

// Shares the signed-identity policy across outbound and inbound application
// admission. Handshake controls use their separate plaintext bootstrap path.
func (self *peerEncryptionSession) keyHistoryAdmitsApplicationWithLock() bool {
	switch self.keyHistoryState {
	case clientKeyHistoryPending, clientKeyHistoryRejected, clientKeyHistoryStoreUnavailable:
		return false
	default:
		return true
	}
}

// Linearizes one application dispatch against signed-identity transitions.
// An admitted callback may finish after rejection; later queued dispatches
// must check again. No session lock crosses a callback or packet ownership move.
func (self *peerEncryptionSession) admitInboundApplication() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.keyHistoryAdmitsApplicationWithLock()
}

// Returns the established/prior decrypt candidates and whether signed identity
// admits them. A policy refusal must not masquerade as an unknown wrap and
// restart a healthy peer's handshake. Delivery rechecks admission after queuing.
func (self *peerEncryptionSession) decryptCiphers() ([]*sequenceCipher, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.keyHistoryAdmitsApplicationWithLock() {
		return nil, false
	}
	var out []*sequenceCipher
	if self.establishedEpoch != nil && self.establishedEpoch.derivedTlsCipher != nil {
		out = append(out, self.establishedEpoch.derivedTlsCipher)
	}
	if self.priorEstablishedEpoch != nil && self.priorEstablishedEpoch.derivedTlsCipher != nil {
		out = append(out, self.priorEstablishedEpoch.derivedTlsCipher)
	}
	return out, true
}

// markEstablishedWithLock promotes epoch e to the established epoch — its
// cipher now serves wrap (`Cipher()`) and decrypt. The previously
// established epoch is demoted to priorEstablishedEpoch, kept for decrypt
// during the brief swap window; an even older prior is cancelled. Caller
// holds stateLock.
func (self *peerEncryptionSession) markEstablishedWithLock(e *tlsHandshakeEpoch) {
	if self.establishedEpoch == e {
		return
	}
	if self.priorEstablishedEpoch != nil && self.priorEstablishedEpoch != e {
		self.priorEstablishedEpoch.cancel()
	}
	self.priorEstablishedEpoch = self.establishedEpoch
	self.establishedEpoch = e
	if self.RequireEncryption() {
		self.nextUnknownWrapNackRestartTime = time.Now().Add(self.unknownWrapNackRestartCooldown())
	}
	self.clearInitialHandshakeFailureWithLock()
	self.notifyRequiredCipherChangedWithLock()
}

// IsAwaitingClientFinished reports whether this session is in the narrow
// TLS-server-role window after sending its own Finished and before receiving
// the peer's — the only state in which it's meaningful for the unwrap path to
// briefly block the receive loop waiting for the cipher.
//
// Returns false:
//   - in TLS-client role (the local cipher is set first; a wrapped frame
//     arriving in that direction is the peer racing ahead with its own cipher,
//     not anything we can resolve by waiting locally — drop and let the sender
//     resend);
//   - before this side has produced its server flight (no ClientHello processed
//     yet, so blocking can't resolve in any reasonable window; also the natural
//     state of a freshly-created session with no handshake input — keeping wait
//     off here closes the DoS surface where an attacker creates a session
//     reference and then stalls);
//   - once the handshake has completed (success: cipher already non-nil;
//     failure: cipher will never be set and waiting is pointless).
//
// Keeping this predicate tight bounds how long the single-threaded `Client.run`
// receive loop can be parked by any one wrapped frame.
func (self *peerEncryptionSession) IsAwaitingClientFinished() bool {
	if self.role != sequenceTlsRoleServer {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	e := self.epoch
	if e == nil {
		return false
	}
	select {
	case <-e.handshakeDone:
		return false
	default:
	}
	return e.serverFlightSent
}

func (self *peerEncryptionSession) closeTls() {
	if e := self.currentEpoch(); e != nil && e.transport != nil {
		e.transport.Close()
	}
	// Deliberately do not call tlsConn.CloseWrite(): it emits a TLS close_notify
	// alert the outbox loop would ship as an outbound EncryptedControl, and a
	// closing session must not emit any send messages. There is no
	// graceful-shutdown handshake — a later SendSequence resets the session and
	// starts a fresh handshake instead.
}

// The epoch whose cipher seals one send: a single locked read of the
// established epoch, its cipher, and that same epoch's certificate
// verification. A send seals with exactly this cipher and checks exactly this
// epoch's certificate, so a rekey promoted in between can neither borrow the
// verification of the epoch it replaces nor lend its own to it. The zero value
// has no cipher, the same as a nil `Cipher()`.
type sealingEpochState struct {
	// nil exactly when cipher is nil
	epoch  *tlsHandshakeEpoch
	cipher *sequenceCipher
	// the epoch's own flag, read with its cipher
	certVerified bool
	// the trusted set is empty: verification skips without marking, so a later
	// commitment still arms it
	noCommitment bool
}

// Both application writers use the captured epoch's commitment gate.
func (self sealingEpochState) requiresCertificateMatch() bool {
	return !self.certVerified && !self.noCommitment
}

// Snapshots the sealing epoch for one send. The cipher is the one `Cipher()`
// returns at the same instant.
func (self *peerEncryptionSession) sealingState() sealingEpochState {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	state := sealingEpochState{
		cipher:       self.cipherWithLock(),
		noCommitment: len(self.trustedPeerCertPems) == 0,
	}
	if state.cipher != nil {
		state.epoch = self.establishedEpoch
		state.certVerified = state.epoch.certVerified
	}
	return state
}

// CertVerificationState reports the established epoch's own certificate
// verification: `verified` is true once that epoch's peer cert matched the
// trusted set. A rekey epoch starts unverified, so after its promotion this
// reads false until its own cert is checked. `noCommitment` is true exactly
// when the trusted set is empty, so callers can distinguish "no commitment
// held yet" (verification should skip without latching) from "have a
// commitment not yet checked" (verification should run). Not sticky: if an
// empty-chain contract is later followed by one with a cert, noCommitment
// flips off and verification runs against the new commitment. A send does not
// pair this with a separately read cipher; it uses `sealingState`.
func (self *peerEncryptionSession) CertVerificationState() (verified bool, noCommitment bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	verified = self.establishedEpoch != nil && self.establishedEpoch.certVerified
	return verified, len(self.trustedPeerCertPems) == 0
}

// MarkCertVerified rechecks the current sealing epoch before recording its
// certificate match. Kept for callers of the earlier argument-free method.
func (self *peerEncryptionSession) MarkCertVerified() {
	sealing := self.sealingState()
	if sealing.cipher == nil || !sealing.requiresCertificateMatch() {
		return
	}
	expected := self.trustedPeerCertSnapshot()
	if len(expected) == 0 {
		return
	}
	if ok, err := verifyPeerCertificateAgainstContract(self.peerCertificatesOfEpoch(sealing.epoch), expected); err == nil && ok {
		self.markCertVerifiedForEpoch(sealing.epoch)
	}
}

// Records that e's own peer certificate matched the trusted set. Only e is
// marked, whether or not it is still established: a rekey promoted after the
// check stays unverified, so its certificate is checked before it seals.
func (self *peerEncryptionSession) markCertVerifiedForEpoch(e *tlsHandshakeEpoch) {
	if e == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	e.certVerified = true
}

// AddTrustedPeerCertChain extends the session's trusted peer cert set with
// `chain` (PEM-encoded, leaf first), gated on a signature check. `chainSig`
// must be the peer's Ed25519 signature over the canonical encoding of `chain`
// (concatenation of PEM blocks), made under the peer's long-lived client
// identity key. The verifier is the session's currently-known peer public
// client key (`peerClientPublicKey`, set via `SetPeerClientPublicKey`).
//
// All four states are handled:
//   - empty chain → no-op (no commitment to add).
//   - non-empty chain + no peer key yet → no-op; the chain is dropped (the
//     commitment is unverifiable until the peer key is delivered). A later
//     contract with both pieces succeeds.
//   - non-empty chain + peer key known + signature absent → no-op, log a
//     warning. Pre-identity-rollout peers may not carry sigs yet; once they do,
//     the cert is admitted.
//   - non-empty chain + peer key known + signature verifies → admit all PEM
//     blocks into `trustedPeerCertPems`.
//   - non-empty chain + peer key known + signature fails → log and drop.
//     Signals a substitution attempt (platform-authored MITM) or a misbehaving
//     peer; either way we refuse to extend trust to this cert.
//
// Skipping (rather than latching failure) on the "no-op" cases is deliberate: a
// single missing piece doesn't poison the session, and a later contract that
// has everything still works. Hard-failure is reserved for an actively-bad
// signature.
func (self *peerEncryptionSession) AddTrustedPeerCertChain(chain [][]byte, chainSig []byte) {
	if len(chain) == 0 {
		return
	}
	peerPub := func() ed25519.PublicKey {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if len(self.peerClientPublicKey) != ed25519.PublicKeySize {
			return nil
		}
		return append(ed25519.PublicKey(nil), self.peerClientPublicKey...)
	}()
	if peerPub == nil {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof(
				"[tls]%s contract cert chain dropped: peer client public key not yet known\n",
				self.logTag,
			)
		}
		return
	}
	if len(chainSig) == 0 {
		self.client.log.Errorf(
			"[tls]%s contract cert chain dropped: no client-key signature provided\n",
			self.logTag,
		)
		return
	}
	if !VerifyCertChainSignature(peerPub, chain, chainSig) {
		self.client.log.Errorf(
			"[tls]%s contract cert chain dropped: client-key signature verification FAILED\n",
			self.logTag,
		)
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.trustedPeerCertPems == nil {
		self.trustedPeerCertPems = map[string]bool{}
	}
	for _, blockPem := range chain {
		if len(blockPem) == 0 {
			continue
		}
		self.trustedPeerCertPems[string(blockPem)] = true
	}
}

// trustedPeerCertSnapshot returns a copy of the session's trusted PEM
// blocks suitable for handing to `verifyPeerCertificateAgainstContract`.
func (self *peerEncryptionSession) trustedPeerCertSnapshot() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.trustedPeerCertPems) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(self.trustedPeerCertPems))
	for blockPem := range self.trustedPeerCertPems {
		out = append(out, []byte(blockPem))
	}
	return out
}

// Release drops one reference. When the count reaches zero the session is
// closed and unregistered immediately: a per-peer session exists only while
// some send or receive sequence is using it, and those sequences idle out on
// their own timers, so they are the session's lifecycle. A later sequence
// re-creates the session (and, for the client role, re-runs the handshake) on
// demand. The map delete happens here under the manager lock, atomically with
// the ref reaching zero, so a concurrent `acquireSession` can never adopt a
// session being torn down (the revival race that produced "no encryption
// session for peer").
func (self *peerEncryptionSession) Release() {
	if self == nil {
		return
	}
	free := func() bool {
		self.manager.stateLock.Lock()
		defer self.manager.stateLock.Unlock()

		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refs--
		self.lastActivityTime = time.Now()
		if 0 < self.refs {
			return false
		}
		// Keep the session alive while a handshake is in flight: tearing it down
		// cancels the epoch ctx and aborts the handshake. Leaving it registered
		// is the important part — the next send reuses it instead of creating a
		// fresh session, which the peer would see as a brand new ClientHello and
		// reset to, churning the handshake forever.
		if self.handshakeInFlightLocked() {
			return false
		}
		// Established/idle with no refs. IdleTimeout semantics:
		//   < 0  keep the session in memory forever (never idle-reap),
		//   > 0  keep it registered; the Run loop's CancelIfIdle reaps it once
		//        it has been idle (unreferenced) for IdleTimeout,
		//   == 0 reap immediately here at refs==0.
		// Keeping it registered (the non-zero cases) lets the next burst reuse the
		// live cipher instead of churning a fresh handshake, and avoids the two
		// peers reaping independently and desyncing.
		idleTimeout := time.Duration(0)
		if self.settings != nil {
			idleTimeout = self.settings.IdleTimeout
		}
		if idleTimeout != 0 {
			return false
		}
		key := sessionKey{peerId: self.peerId, companion: self.companion, role: self.role}
		if self.manager.sessions[key] == self {
			delete(self.manager.sessions, key)
		}
		return true
	}()
	self.notifyIdleStateChanged()
	if free {
		self.close()
	}
}

// handshakeInFlightLocked reports whether the current epoch is still
// establishing TLS plus its identity proof. The session must not be torn down
// in this state. establishmentDone makes a missing proof bounded by TlsTimeout;
// the fallback preserves hand-built legacy test epochs.
func (self *peerEncryptionSession) handshakeInFlightLocked() bool {
	e := self.epoch
	if e == nil || e == self.establishedEpoch {
		return false
	}
	if e.establishmentDone != nil {
		return !isClosed(e.establishmentDone)
	}
	return e.handshakeErr == nil && !e.identityFailed
}

// handshakeEnd returns the channels one of which closes when the handshake in
// flight ends or is replaced, and nil without one.
func (self *peerEncryptionSession) handshakeEnd() (established <-chan struct{}, canceled <-chan struct{}) {
	if self == nil {
		return nil, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.handshakeInFlightLocked() || self.epoch.ctx.Err() != nil {
		return nil, nil
	}
	return self.epoch.establishmentDone, self.epoch.ctx.Done()
}

// CancelIfIdle reaps the session if it has no references, no in-flight
// handshake, and has been idle (unreferenced) for at least
// EncryptionSettings.IdleTimeout. Called periodically from Run, mirroring the
// resident idle poll in server/connect/resident.go. Returns true if the session
// was reaped or was already cancelled.
//
// The map delete happens under the manager lock, atomically with the refs/idle
// check, so a concurrent acquireSession can never adopt a session being torn
// down (the revival race that produced "no encryption session for peer").
func (self *peerEncryptionSession) CancelIfIdle() bool {
	if self == nil || self.manager == nil {
		return true
	}
	select {
	case <-self.ctx.Done():
		return true
	default:
	}
	idleTimeout := time.Duration(0)
	if self.settings != nil {
		idleTimeout = self.settings.IdleTimeout
	}

	// Hold the manager lock across the entire refs/idle check and the map delete
	// (mirroring Release), so a concurrent acquireSession can't read this session
	// out of the map and retain it while it is being torn down, and so the delete
	// doesn't race acquireSession's getOrCreateWithLock on the sessions map. The
	// prior `Lock(); Unlock()` released the manager lock immediately, leaving the
	// delete guarded only by the per-session lock — a concurrent map write. close()
	// runs after the manager lock is dropped.
	free := func() bool {
		self.manager.stateLock.Lock()
		defer self.manager.stateLock.Unlock()

		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if 0 < self.refs {
			return false
		}
		if self.handshakeInFlightLocked() {
			return false
		}
		if 0 < idleTimeout && time.Now().Sub(self.lastActivityTime) < idleTimeout {
			return false
		}
		key := sessionKey{peerId: self.peerId, companion: self.companion, role: self.role}
		if self.manager.sessions[key] == self {
			delete(self.manager.sessions, key)
		}
		return true
	}()
	if free {
		self.close()
	}
	return free
}

// retain bumps the reference count and marks activity. Always called by the
// manager under its stateLock (in `acquireSession`), so the get-or-create and
// the retain are atomic — closing the revival race where a session could be
// torn down between being handed out and retained. Marking activity here (with
// Release) is what makes the next burst's acquire reset the idle clock, so a
// reused session is never reaped out from under it.
func (self *peerEncryptionSession) retain() {
	self.stateLock.Lock()
	self.refs++
	self.lastActivityTime = time.Now()
	self.stateLock.Unlock()
	self.notifyIdleStateChanged()
}

// close cancels the session context and tears down TLS state. Idempotent.
// Cancelling the session ctx cascades to every epoch's child ctx, so their
// goroutines exit. The session's `Run` goroutine observes ctx.Done() and
// returns; its supervisor in the manager then unregisters the session (a
// no-op if Release already did). A closing session emits nothing on the
// wire — there is no explicit TLS close. A later SendSequence that
// re-acquires the peer starts a fresh session and handshake.
func (self *peerEncryptionSession) close() {
	self.closeWithCause(tlsSessionRetired)
}

// Set the owning cause before transport close wakes the TLS reader.
func (self *peerEncryptionSession) closeWithCause(owner *tlsCancellationOwner) {
	self.cancelCause(owner)
	self.closeTls()
}

// EncryptionSessionManager owns per-peer TLS sessions for the local Client.
// Sessions are keyed by `(peerId, companion, role)` (see the file header) —
// independent of transport, route, stream, or contract — so a client can hold
// up to four sessions per peer. Send/receive sequences of a given
// (companion, role) share that session and its cipher; a session lives only
// while some sequence references it (the sequences idle out on their own
// timers, so they are the session's lifecycle).
type EncryptionSessionManager struct {
	ctx              context.Context
	cancel           context.CancelFunc
	client           *Client
	clientKeyManager *ClientKeyManager
	settings         *EncryptionSettings

	// `serverTlsConfig` is the receiver-role TLS config used by every per-peer
	// session this manager owns. It carries one persistent X.509 certificate
	// (`selfCertPem` below) — the local client's public identity for all
	// sequence-level TLS sessions, independent of provide mode or peer. The cert
	// is generated at construction (or inherited from `settings.ServerTlsConfig`
	// if the caller supplied one) and republished to the platform via
	// `EncryptedKey` so contracts whose destination is this client carry it as a
	// commitment.
	serverTlsConfig *tls.Config
	clientTlsConfig *tls.Config
	// PEM-encoded chain of the local cert (leaf first). Published via
	// `EncryptedKey`. Empty when encryption is disabled.
	selfCertPem [][]byte
	// PEM-encoded private key (PKCS#8, single block) matching the leaf cert in
	// `selfCertPem`. Held so persistence callers can read the matched pair back
	// through `ProvideTlsCertificatePem()` / `ProvideTlsPrivateKeyPem()` and load
	// it on a subsequent run. Empty when encryption is disabled or when the
	// caller provided a `tls.Config` whose certificate has no exposed private
	// key (e.g. a `GetCertificate` callback).
	selfPrivateKeyPem []byte

	controlSyncEncryptedKey *ControlSync

	// fired (outside locks) whenever the established + identity-verified
	// peer set may have changed; consumers re-read `PeerIdentities`
	peerIdentityChangeCallbacks *CallbackList[func()]
	encryptionEventCallbacks    *CallbackList[func(*EncryptionEvent)]

	// the platform's listings of peers' keys, shared by this client's
	// sessions (PQ-IDENTITY.md §3.5); its lock is a leaf
	peerClientKeyListings peerClientKeyListingCache
	// verified epochs by identity mode, and epochs failed for post-quantum
	// identity (PeerIdentityModeStats)
	identityModeHybridCount        atomic.Uint64
	identityModeClassicalCount     atomic.Uint64
	postQuantumIdentityFailedCount atomic.Uint64

	stateLock sync.Mutex
	closed    bool
	sessions  map[sessionKey]*peerEncryptionSession
	// live sessions an undecryptable wrap created to carry its nack, bounded by
	// UnknownWrapNackMaxSessionCount
	unknownWrapNackSessionCount int
	liveSessionCount            int
	workers                     *lifecycleAdmission
	// Nil test barrier pauses a publisher or session supervisor after cleanup
	// and before joined completion.
	beforeWorkerDoneForTest func(string)
	// Nil test barriers expose session admission and manager join entry.
	beforeSessionAdmissionLockForTest func()
	beforeCloseWaitForTest            func()
}

func NewEncryptionSessionManager(ctx context.Context, client *Client, clientKeyManager *ClientKeyManager, settings *EncryptionSettings) *EncryptionSessionManager {
	if settings == nil {
		settings = DefaultEncryptionSettings()
	}
	managerCtx, cancel := context.WithCancelCause(ctx)
	m := &EncryptionSessionManager{
		ctx:              managerCtx,
		cancel:           func() { cancel(tlsManagerRetired) },
		client:           client,
		clientKeyManager: clientKeyManager,
		settings:         settings,
		sessions:         map[sessionKey]*peerEncryptionSession{},
		workers:          newLifecycleAdmission(),

		peerIdentityChangeCallbacks: NewCallbackList[func()](),
		encryptionEventCallbacks:    NewCallbackList[func(*EncryptionEvent)](),
	}
	if settings.Mode != EncryptionModeOff {
		serverTlsConfig, selfCertPem, selfPrivateKeyPem, err := resolveReceiveTlsConfig(
			settings.ServerTlsConfig,
			settings.ProvideTlsCertificatePem,
			settings.ProvideTlsPrivateKeyPem,
		)
		if err != nil {
			client.log.Errorf("[tls]%s could not initialize server TLS config: %s\n", client.ClientTag(), err)
		} else {
			m.serverTlsConfig = serverTlsConfig
			m.selfCertPem = selfCertPem
			m.selfPrivateKeyPem = selfPrivateKeyPem
		}
		m.clientTlsConfig = resolveSendTlsConfig(settings.ClientTlsConfig)
		// Mutual TLS: the TLS-client side presents the same self cert the
		// TLS-server side does, so the peer (acting as TLS-server for this
		// session) can hand the cert to its sequence-level verifier. Roles are
		// lex-assigned on ClientId, so verification must work in either
		// direction. Preserve any Certificates the caller's ClientTlsConfig
		// already carries; only fill in from the manager's self cert.
		if m.clientTlsConfig != nil && len(m.clientTlsConfig.Certificates) == 0 &&
			m.serverTlsConfig != nil && 0 < len(m.serverTlsConfig.Certificates) {
			m.clientTlsConfig.Certificates = append(
				[]tls.Certificate(nil),
				m.serverTlsConfig.Certificates...,
			)
		}
		m.controlSyncEncryptedKey = NewControlSync(managerCtx, client, "encrypted-key")
		// Publish the cert so every contract whose destination is this client
		// carries it. ControlSync retries until the platform acks. The publisher
		// waits on `client.ReadyNotify()` before its first send: this constructor
		// runs inside `NewClientWithTag`, before `initBuffers` wires up
		// `sendBuffer`, so sending immediately would race (or precede) the buffer
		// construction.
		if 0 < len(m.selfCertPem) {
			m.startWorker("encrypted key publish", m.publishEncryptedKey)
		}
	}
	return m
}

// startWorker admits one manager publisher or session supervisor.
func (self *EncryptionSessionManager) startWorker(name string, run func()) bool {
	if !self.workers.start() {
		return false
	}
	go func() {
		defer self.workers.finish()
		HandleError(run)
		if self.beforeWorkerDoneForTest != nil {
			self.beforeWorkerDoneForTest(name)
		}
	}()
	return true
}

// publishEncryptedKey sends an `EncryptedKey` control message to the
// platform with this manager's persistent cert chain. Idempotent on the
// platform side — every call replaces the stored cert for this client.
// Uses `ControlSync` so the publish retries until acked.
//
// Started as a goroutine from `NewEncryptionSessionManager`. Waits on the
// client's `ReadyNotify()` before its first send so the client is fully wired
// (especially `sendBuffer`) before any control traffic leaves; without this
// gate the send path can race the buffer wiring in `Client.initBuffers`.
func (self *EncryptionSessionManager) publishEncryptedKey() {
	if self.controlSyncEncryptedKey == nil {
		return
	}
	select {
	case <-self.client.ReadyNotify():
	case <-self.ctx.Done():
		return
	}
	if self.settings.beforeEncryptedKeyPublishForTest != nil {
		self.settings.beforeEncryptedKeyPublishForTest()
	}

	selfCertPem := self.SelfCertPem()

	// Sign the cert chain with our long-lived client identity key. Senders that
	// fetch our public client key out-of-band can then verify the cert chain the
	// platform attached to a contract was authentically committed by us —
	// substituting the cert without forging this signature requires our private
	// key.
	var certSig []byte
	if self.clientKeyManager != nil && 0 < len(selfCertPem) {
		certSig = self.clientKeyManager.SignCertChain(selfCertPem)
	}
	frame, err := ToFrame(&protocol.EncryptedKey{
		ProvideTlsCertificate:         selfCertPem,
		ClientKeySignedTlsCertificate: certSig,
	}, self.client.settings.ProtocolVersion)
	if err != nil {
		self.client.log.Errorf("[tls]%s could not build EncryptedKey frame: %s\n", self.client.ClientTag(), err)
		return
	}
	self.controlSyncEncryptedKey.Send(frame, nil, nil)
}

// SelfCertPem returns the PEM-encoded chain of the local cert (leaf first)
// that this manager publishes via `EncryptedKey`. Returns nil when
// encryption is disabled or cert setup failed.
func (self *EncryptionSessionManager) SelfCertPem() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return cloneByteSlices(self.selfCertPem)
}

// ProvideTlsCertificatePem returns the local TLS cert chain as a single
// concatenated PEM byte slice (one or more `-----BEGIN CERTIFICATE-----`
// blocks, leaf first). Pair with `ProvideTlsPrivateKeyPem` to persist and
// reload the cert across restarts via
// `EncryptionSettings.ProvideTlsCertificatePem` / `ProvideTlsPrivateKeyPem`.
// Returns nil when encryption is disabled or cert setup failed.
func (self *EncryptionSessionManager) ProvideTlsCertificatePem() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if len(self.selfCertPem) == 0 {
		return nil
	}
	var n int
	for _, b := range self.selfCertPem {
		n += len(b)
	}
	out := make([]byte, 0, n)
	for _, b := range self.selfCertPem {
		out = append(out, b...)
	}
	return out
}

// ProvideTlsPrivateKeyPem returns the PEM-encoded PKCS#8 private key
// matching the leaf of `ProvideTlsCertificatePem()`. Empty when
// encryption is disabled, when the cert was supplied via a
// `tls.Config` with no exposed private key (e.g. `GetCertificate`
// callback), or when cert setup failed.
func (self *EncryptionSessionManager) ProvideTlsPrivateKeyPem() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return bytes.Clone(self.selfPrivateKeyPem)
}

// ServerTlsConfig returns the TLS config used by every per-peer session
// this manager owns when it takes the TLS-server role.
func (self *EncryptionSessionManager) ServerTlsConfig() *tls.Config {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.serverTlsConfig == nil {
		return nil
	}
	return self.serverTlsConfig.Clone()
}

// ClientTlsConfig returns the TLS config used by every per-peer session
// this manager owns when it takes the TLS-client role.
func (self *EncryptionSessionManager) ClientTlsConfig() *tls.Config {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.clientTlsConfig == nil {
		return nil
	}
	return self.clientTlsConfig.Clone()
}

// sessionTlsConfigWithLock snapshots the TLS config a new session in `role`
// should present, from the manager's current key material. Caller holds
// stateLock. Mirrors the prior on-demand ClientTlsConfig/ServerTlsConfig
// resolution, but taken once at session creation so the handshake-build path
// never reaches back into the manager (see `peerEncryptionSession.tlsConfig`).
// A later `SetProvideTlsKeyMaterial` rotation swaps the manager's configs and so
// is picked up by sessions created afterward; live sessions keep the identity
// they were created with. Server role returns nil when no cert is configured —
// the misconfigured case the epoch build fails closed on.
//
// Under EncryptionModeRequired the snapshot keeps only the post-quantum groups
// of its curve preferences, in either role and whatever config the manager
// holds (a caller's, a rotation's or the default), so crypto/tls neither offers
// nor selects a classical group. A config left with no post-quantum group fails
// every handshake, closed.
func (self *EncryptionSessionManager) sessionTlsConfigWithLock(role sequenceTlsRole) *tls.Config {
	var config *tls.Config
	switch role {
	case sequenceTlsRoleClient:
		if self.clientTlsConfig != nil {
			config = self.clientTlsConfig.Clone()
		} else {
			config = resolveSendTlsConfig(self.settings.ClientTlsConfig)
		}
	case sequenceTlsRoleServer:
		if self.serverTlsConfig != nil {
			config = self.serverTlsConfig.Clone()
		}
	}
	if config != nil && self.settings.Mode == EncryptionModeRequired {
		curves := config.CurvePreferences
		if len(curves) == 0 {
			// crypto/tls reads an empty list as its own defaults
			curves = DefaultSequencePostQuantumCurves
		}
		postQuantumCurves := []tls.CurveID{}
		for _, curve := range curves {
			if isPostQuantumKeyExchange(curve) {
				postQuantumCurves = append(postQuantumCurves, curve)
			}
		}
		if len(postQuantumCurves) == 0 {
			// an empty list would read as the defaults again
			return nil
		}
		config.CurvePreferences = postQuantumCurves
	}
	return config
}

// SetProvideTlsKeyMaterial replaces the local sequence-level TLS identity
// and republishes the EncryptedKey commitment.
func (self *EncryptionSessionManager) SetProvideTlsKeyMaterial(certPem []byte, keyPem []byte) error {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	if len(certPem) == 0 && len(keyPem) == 0 {
		return nil
	}
	if len(certPem) == 0 || len(keyPem) == 0 {
		return fmt.Errorf("provide TLS certificate and private key must both be set")
	}

	serverTlsConfig, selfCertPem, selfPrivateKeyPem, err := resolveReceiveTlsConfig(
		self.settings.ServerTlsConfig,
		certPem,
		keyPem,
	)
	if err != nil {
		return err
	}

	clientTlsConfig := resolveSendTlsConfig(self.settings.ClientTlsConfig)
	if clientTlsConfig != nil && len(clientTlsConfig.Certificates) == 0 &&
		serverTlsConfig != nil && 0 < len(serverTlsConfig.Certificates) {
		clientTlsConfig.Certificates = append(
			[]tls.Certificate(nil),
			serverTlsConfig.Certificates...,
		)
	}

	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return errors.New("encryption session manager closed")
	}
	self.serverTlsConfig = serverTlsConfig
	self.clientTlsConfig = clientTlsConfig
	self.selfCertPem = selfCertPem
	self.selfPrivateKeyPem = bytes.Clone(selfPrivateKeyPem)
	self.stateLock.Unlock()

	if 0 < len(selfCertPem) {
		self.startWorker("encrypted key publish", self.publishEncryptedKey)
	}
	return nil
}

func (self *EncryptionSessionManager) Settings() *EncryptionSettings {
	return self.settings
}

// RequireEncryption reports whether the manager runs in
// `EncryptionModeRequired`, i.e. application data must never flow in plaintext
// to or from a peer for which a session is expected. The send and receive
// fail-closed gates consult this; peers exempted by SendNoSession /
// ReceiveNoSession (control-plane, self) are unaffected because no session is
// expected for them.
func (self *EncryptionSessionManager) RequireEncryption() bool {
	return self.settings != nil && self.settings.Mode == EncryptionModeRequired
}

// ServesPostQuantumEncryption reports whether this manager answers a peer that
// requires a post-quantum session (`EncryptionModeRequired`): the session
// layer is on, the identity such a peer verifies the session against is set
// up (the published TLS certificate, signed with the client identity key),
// and the receiver-role TLS config offers the X25519MLKEM768 hybrid. Every
// `Provide` the contract manager sends advertises it. Provider discovery
// narrows a client that requires post-quantum encryption to modern providers,
// and the advertisement is what makes a provider holding only a Network key
// modern, since the capability probe cannot reach it; a request that sets
// `post_quantum_encryption` keeps only advertising providers. It is a claim
// for discovery, never for admission: the requiring peer still verifies every
// session it seals with.
func (self *EncryptionSessionManager) ServesPostQuantumEncryption() bool {
	if self.settings == nil || self.settings.Mode == EncryptionModeOff || self.clientKeyManager == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed || self.serverTlsConfig == nil || len(self.selfCertPem) == 0 {
		return false
	}
	// an empty list is the crypto/tls default, which leads with the hybrid
	curves := self.serverTlsConfig.CurvePreferences
	return len(curves) == 0 || slices.Contains(curves, tls.X25519MLKEM768)
}

// SendNoSession reports whether a SendSequence to `destinationId` should run
// without a per-peer encryption session — i.e. in plaintext, even when
// `Encrypt` is true. This is the encryption analog of
// `ContractManager.SendNoContract`: control-plane traffic is never encrypted. A
// session is suppressed when either endpoint is the control/platform client —
// this local client (`client.ClientId() == ControlId`) or the destination
// (`destinationId == ControlId`). `NewSendSequence` is the hook point: when this
// returns true it acquires no session, so writes flow unwrapped.
func (self *EncryptionSessionManager) SendNoSession(destinationId Id) bool {
	return self.client.ClientId() == ControlId || destinationId == ControlId
}

// ReceiveNoSession reports whether a ReceiveSequence from `sourceId` should
// accept data without a per-peer encryption session — a session is neither
// created nor required to receive. This is the encryption analog of
// `ContractManager.ReceiveNoContract`: control-plane traffic is never
// encrypted. A session is suppressed when either endpoint is the control
// client — this local client (`client.ClientId() == ControlId`) or the source
// (`sourceId == ControlId`). `NewReceiveSequence` is the hook point: when this
// returns true it acquires no session, and inbound frames from the source are
// taken in plaintext via the receive path's dual wrapped/unwrapped handling.
func (self *EncryptionSessionManager) ReceiveNoSession(sourceId Id) bool {
	return self.client.ClientId() == ControlId || sourceId == ControlId
}

// acquireSession returns the ref-incremented (peerId, companion, role)
// session, creating it if needed, without starting a handshake. Returns nil
// when encryption is disabled or peerId is the zero Id (control destinations).
// The get-or-create and the retain run under the manager lock so a
// concurrent `Release` can't tear the session down between the two — the
// revival race that produced "no encryption session for peer".
func (self *EncryptionSessionManager) acquireSession(peerId Id, role sequenceTlsRole, companion bool) *peerEncryptionSession {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	if (peerId == Id{}) {
		return nil
	}
	if self.beforeSessionAdmissionLockForTest != nil {
		self.beforeSessionAdmissionLockForTest()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	session := self.getOrCreateWithLock(peerId, role, companion)
	if session == nil {
		return nil
	}
	session.retain()
	return session
}

// Acquire returns the (peerId, companion, role) session for a ReceiveSequence.
// Receive sequences follow the peer's handshake — they never initiate or
// restart one — so no epoch is started here; a server-role session's epoch is
// created when the peer's ClientHello arrives. Increments the reference count;
// callers call `session.Release()`. Returns nil when encryption is disabled or
// `peerId` is the zero Id (e.g., control destinations).
func (self *EncryptionSessionManager) Acquire(peerId Id, role sequenceTlsRole, companion bool) *peerEncryptionSession {
	return self.acquireSession(peerId, role, companion)
}

// AcquireForSend returns the (peerId, companion, role) session for a
// SendSequence. A client-role send sequence restarts the handshake — a fresh
// epoch handshakes in the background while the established cipher keeps serving.
// That is the recovery mechanism: every new client send re-initiates, so a peer
// that lost its responder session rebuilds it on the next burst. A server-role
// send sequence never restarts; it only carries EncryptedControl and
// server-session replies, otherwise following the peer's ClientHello.
//
// `forceStream` and `networkPeer` are the acquiring sequence's routing and
// contract-policy options. They are recorded as carrier options (see
// `carrierForceStream` and `carrierNetworkPeer`) BEFORE the handshake restart
// so even the first ClientHello rides the same send sequence and requests the
// same contract class as the acquiring sequence's data.
func (self *EncryptionSessionManager) AcquireForSend(
	peerId Id,
	role sequenceTlsRole,
	companion bool,
	forceStream bool,
	networkPeer bool,
) *peerEncryptionSession {
	return self.acquireForLogicalLaneSend(
		peerId,
		role,
		companion,
		forceStream,
		networkPeer,
		0,
		false,
	)
}

// acquireForLogicalLaneSend shares the existing peer/session cipher across
// bounded data lanes. Capability is learned only from a successful lane-zero
// delivery, so a nonzero lane never needs to start another handshake epoch;
// doing so for each newly active flow would turn lane isolation into rekey
// traffic on the constrained uplink. Nor does a sequence that joinsHandshake,
// opened to carry the identity proof of a handshake its session already has. A
// session that has none, new because the proof's own has ended, still starts
// one, so what follows the proof onto the sequence never lacks it.
func (self *EncryptionSessionManager) acquireForLogicalLaneSend(
	peerId Id,
	role sequenceTlsRole,
	companion bool,
	forceStream bool,
	networkPeer bool,
	logicalLane uint32,
	joinsHandshake bool,
) *peerEncryptionSession {
	session := self.acquireSession(peerId, role, companion)
	if session == nil {
		return nil
	}
	session.carrierForceStream.Store(forceStream)
	session.carrierNetworkPeer.Store(networkPeer)
	if role == sequenceTlsRoleClient && logicalLane == 0 &&
		(!joinsHandshake || session.currentEpoch() == nil) {
		session.restartHandshake()
	}
	return session
}

// getOrCreate returns the (peerId, companion, role) session, creating and
// supervising it if absent. Takes the manager's stateLock internally.
func (self *EncryptionSessionManager) getOrCreate(peerId Id, role sequenceTlsRole, companion bool) *peerEncryptionSession {
	if self.beforeSessionAdmissionLockForTest != nil {
		self.beforeSessionAdmissionLockForTest()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.getOrCreateWithLock(peerId, role, companion)
}

const defaultPeerSessionLimit = 4096

// A zero setting from an older configuration still gets a finite bound.
func (self *EncryptionSettings) sessionLimit() int {
	if self.MaxSessionCount > 0 {
		return self.MaxSessionCount
	}
	return defaultPeerSessionLimit
}

// getOrCreateWithLock returns the (peerId, companion, role) session, creating
// and supervising it if absent. Caller holds stateLock.
func (self *EncryptionSessionManager) getOrCreateWithLock(peerId Id, role sequenceTlsRole, companion bool) *peerEncryptionSession {
	if self.closed {
		return nil
	}
	key := sessionKey{peerId: peerId, companion: companion, role: role}
	if s, ok := self.sessions[key]; ok {
		return s
	}
	if self.settings.sessionLimit() <= self.liveSessionCount && !self.retireIdleSessionWithLock() {
		return nil
	}
	s := newPeerEncryptionSession(self.ctx, self, self.client, peerId, role, self.settings, self.sessionTlsConfigWithLock(role), companion)
	if !self.workers.start() {
		s.close()
		return nil
	}
	self.liveSessionCount++
	self.sessions[key] = s
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[tls]%s opened session for peer %s as %s c=%t\n", self.client.ClientTag(), peerId, role, companion)
	}
	go func() {
		defer self.workers.finish()
		defer func() {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				// a session retired for capacity left the count then
				if !s.capacityRetired {
					self.liveSessionCount--
				}
				if self.sessions[key] == s {
					delete(self.sessions, key)
				}
				// counted once, when the session ends, whoever removed it
				// from the map
				if s.unknownWrapNackCreated {
					self.unknownWrapNackSessionCount -= 1
				}
			}()
			// a removed session may shrink the established + verified peer set
			self.peerIdentityChanged()
		}()
		s.Run()
		if self.beforeWorkerDoneForTest != nil {
			self.beforeWorkerDoneForTest("encryption session")
		}
	}()
	return s
}

// retireIdleSessionWithLock makes room at the session limit: it retires the
// least recently active session that no sequence references and that has no
// handshake in flight, which its idle reaper would retire once IdleTimeout
// passed, and reports whether there was one. Sessions outlive their sequences
// by IdleTimeout, so without this a client whose peers come and go would
// refuse every new peer's session, and with it the peer's sequences, for
// that long once the limit is reached. A referenced or establishing session
// is never retired, so with every session in use the caller is refused as
// before. The retired session leaves the map and the live count at once, so
// the caller's session takes its place; its supervisor tears it down on its
// own goroutine and does not count it out again. A peer still sealing to it
// re-handshakes through the unknown-wrap nack, as after an idle reap. Caller
// holds stateLock.
func (self *EncryptionSessionManager) retireIdleSessionWithLock() bool {
	var retireKey sessionKey
	var retireSession *peerEncryptionSession
	var retireActivityTime time.Time
	for key, s := range self.sessions {
		if s.capacityRetired {
			continue
		}
		idle, activityTime := func() (bool, time.Time) {
			s.stateLock.Lock()
			defer s.stateLock.Unlock()
			return s.refs <= 0 && !s.handshakeInFlightLocked(), s.lastActivityTime
		}()
		if idle && (retireSession == nil || activityTime.Before(retireActivityTime)) {
			retireKey = key
			retireSession = s
			retireActivityTime = activityTime
		}
	}
	if retireSession == nil {
		return false
	}
	delete(self.sessions, retireKey)
	retireSession.capacityRetired = true
	self.liveSessionCount -= 1
	// the supervisor's Run returns on the cancel and closes the transport
	retireSession.cancelCause(tlsSessionRetired)
	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[tls]%s retired idle session for peer %s as %s c=%t for capacity\n",
			self.client.ClientTag(), retireSession.peerId, retireSession.role, retireSession.companion)
	}
	return true
}

// Lookup returns the existing (peerId, companion, role) session without
// changing its reference count, or nil if none exists or encryption is
// disabled.
func (self *EncryptionSessionManager) Lookup(peerId Id, role sequenceTlsRole, companion bool) *peerEncryptionSession {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sessions[sessionKey{peerId: peerId, companion: companion, role: role}]
}

// sessionsForPeer returns the existing sessions for `peerId` across both roles
// and both companion modes (client first). The unwrap path uses it to
// trial-decrypt a wrapped frame that carries no role hint. Does not change
// reference counts.
func (self *EncryptionSessionManager) sessionsForPeer(peerId Id) []*peerEncryptionSession {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var out []*peerEncryptionSession
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		for _, companion := range []bool{false, true} {
			if s, ok := self.sessions[sessionKey{peerId: peerId, companion: companion, role: role}]; ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// sessionsForPeerRole returns the existing sessions for `peerId` and `role`
// across both companion modes (non-companion first). The unwrap path uses it
// to trial-decrypt a wrapped frame that carries a role hint but no companion
// hint — both companion sessions of the complement role are candidates.
func (self *EncryptionSessionManager) sessionsForPeerRole(peerId Id, role sequenceTlsRole) []*peerEncryptionSession {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var out []*peerEncryptionSession
	for _, companion := range []bool{false, true} {
		if s, ok := self.sessions[sessionKey{peerId: peerId, companion: companion, role: role}]; ok {
			out = append(out, s)
		}
	}
	return out
}

// DeliverEncryptedControl routes an inbound EncryptedControl to the local
// session keyed by `(peerId, ec.companion, role)` — where `role` is the
// complement of the sender's role, computed by the caller — creating it if
// necessary (handshake bytes can arrive before any local sequence is up). The
// identity companion comes from the control itself, so a created server session
// echoes it on replies and the initiator's reply state matches.
func (self *EncryptionSessionManager) DeliverEncryptedControl(peerId Id, role sequenceTlsRole, ec *protocol.EncryptedControl) {
	if self.settings.Mode == EncryptionModeOff {
		return
	}
	if (peerId == Id{}) {
		return
	}
	session := self.getOrCreate(peerId, role, ec.GetCompanion())
	if session == nil {
		return
	}
	session.DeliverEncryptedControl(ec)
}

// Close prevents later publishers and sessions, then requests teardown without
// waiting. Called when the Client is shutting down.
func (self *EncryptionSessionManager) Close() {
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return
	}
	self.closed = true
	sessions := make([]*peerEncryptionSession, 0, len(self.sessions))
	for _, session := range self.sessions {
		sessions = append(sessions, session)
	}
	self.stateLock.Unlock()

	self.cancel()
	self.workers.close()
	if self.controlSyncEncryptedKey != nil {
		self.controlSyncEncryptedKey.Close()
	}
	for _, session := range sessions {
		session.close()
	}
}

// closeAndWait joins publishers, session supervisors, and every session-owned
// handshake/control/key-fetch worker, or returns when ctx expires.
func (self *EncryptionSessionManager) closeAndWait(ctx context.Context) error {
	self.Close()
	if self.beforeCloseWaitForTest != nil {
		self.beforeCloseWaitForTest()
	}
	var result error
	if self.controlSyncEncryptedKey != nil {
		if err := self.controlSyncEncryptedKey.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if err := waitForLifecycleDone(
		ctx,
		self.workers.Done(),
		"encryption session manager workers",
	); err != nil {
		result = errors.Join(result, err)
	}
	return result
}

// PeerIdentity is a peer with an established, identity-verified e2e session:
// the session cipher completed its handshake and the peer proved possession
// of its long-lived identity key over the session channel.
type PeerIdentity struct {
	PeerId Id
	// the peer's long-lived Ed25519 public identity key
	PublicKey []byte
	// how the session verified it: hybrid when it also checked the
	// post-quantum key the platform lists for the peer (PQ-IDENTITY.md)
	IdentityMode PeerIdentityMode
	// the platform-listed hash of the post-quantum key the peer proved
	// (`protocol.ClientPostQuantumKeyHash`); nil unless hybrid
	PostQuantumKeyHash []byte
}

// Whether this identity speaks for its peer over prior, what another verified
// session with the same peer proved. The weaker mode does, as in
// PeerEncryptionStates: a peer never reads as post-quantum verified while a
// session with it checked Ed25519 alone. Between equal modes the lower key
// does, then the lower key hash, so the same sessions always give the same
// identity, in whatever order a map yields them.
func (self *PeerIdentity) speaksOver(prior *PeerIdentity) bool {
	return cmp.Or(
		cmp.Compare(self.IdentityMode, prior.IdentityMode),
		bytes.Compare(self.PublicKey, prior.PublicKey),
		bytes.Compare(self.PostQuantumKeyHash, prior.PostQuantumKeyHash),
	) < 0
}

// The identities in peer id order, the same for the same peers at every read:
// the apps list them as they read them.
func peerIdentitiesByPeerId(byPeer map[Id]*PeerIdentity) []*PeerIdentity {
	peerIdentities := slices.Collect(maps.Values(byPeer))
	slices.SortFunc(peerIdentities, func(a *PeerIdentity, b *PeerIdentity) int {
		return a.PeerId.Cmp(b.PeerId)
	})
	return peerIdentities
}

// verifiedPeerIdentity returns the peer identity key when this session has an
// established cipher whose epoch completed the peer identity proof.
func (self *peerEncryptionSession) verifiedPeerIdentity() (ed25519.PublicKey, bool) {
	identity, ok := self.verifiedPeerIdentityDetail()
	if !ok {
		return nil, false
	}
	return identity.PublicKey, true
}

// verifiedPeerIdentity, with how the established epoch verified it.
func (self *peerEncryptionSession) verifiedPeerIdentityDetail() (*PeerIdentity, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.establishedEpoch == nil || !self.establishedEpoch.peerIdentityVerified {
		return nil, false
	}
	if len(self.peerClientPublicKey) == 0 {
		return nil, false
	}
	identity := &PeerIdentity{
		PeerId:       self.peerId,
		PublicKey:    append(ed25519.PublicKey(nil), self.peerClientPublicKey...),
		IdentityMode: self.establishedEpoch.identityMode,
	}
	if identity.IdentityMode == PeerIdentityModeNone {
		identity.IdentityMode = PeerIdentityModeClassical
	}
	if identity.IdentityMode == PeerIdentityModeHybrid && self.verifiedPeerPostQuantumKey != nil {
		hash := self.verifiedPeerPostQuantumKey.Hash()
		identity.PostQuantumKeyHash = hash[:]
	}
	return identity, true
}

// PeerIdentities returns the peers with an established, identity-verified
// session, deduplicated by peer id across roles and companion modes
// (PeerIdentity.speaksOver), in peer id order.
func (self *EncryptionSessionManager) PeerIdentities() []*PeerIdentity {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	sessions := func() []*peerEncryptionSession {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		out := make([]*peerEncryptionSession, 0, len(self.sessions))
		for _, s := range self.sessions {
			out = append(out, s)
		}
		return out
	}()
	byPeer := map[Id]*PeerIdentity{}
	for _, session := range sessions {
		identity, ok := session.verifiedPeerIdentityDetail()
		if !ok {
			continue
		}
		if prior, ok := byPeer[session.peerId]; !ok || identity.speaksOver(prior) {
			byPeer[session.peerId] = identity
		}
	}
	return peerIdentitiesByPeerId(byPeer)
}

// AddPeerIdentityChangeCallback registers a callback fired whenever the
// established + identity-verified peer set may have changed. Consumers
// re-read `PeerIdentities`. Returns an unsubscribe function.
func (self *EncryptionSessionManager) AddPeerIdentityChangeCallback(callback func()) func() {
	callbackId := self.peerIdentityChangeCallbacks.Add(callback)
	return func() {
		self.peerIdentityChangeCallbacks.Remove(callbackId)
	}
}

// AddEncryptionEventCallback registers a callback for per-peer encryption
// lifecycle events (sealed, establishment/identity failures, Required-mode
// blocks and discards). Events are edge-triggered and deduplicated (see the
// per-type docs on EncryptionEventType); read `PeerEncryptionStates` for the
// current state. Callbacks run outside the manager and session locks. Returns
// an unsubscribe function.
func (self *EncryptionSessionManager) AddEncryptionEventCallback(callback func(*EncryptionEvent)) func() {
	callbackId := self.encryptionEventCallbacks.Add(callback)
	return func() {
		self.encryptionEventCallbacks.Remove(callbackId)
	}
}

// encryptionEvent dispatches one event to the registered callbacks. Called
// outside the manager and session locks.
func (self *EncryptionSessionManager) encryptionEvent(event *EncryptionEvent) {
	for _, callback := range self.encryptionEventCallbacks.Get() {
		HandleError(func() {
			callback(event)
		})
	}
}

// notifySessionSealed fires `EncryptionEventSealed` for a session that just
// became established + identity-verified, deduplicated per peer: if another
// session for the same peer was already sealed, the event is suppressed (the
// peer's sealed edge already fired). Also resets the session's Required-gate
// event dedup flags and failure reason, so a post-seal regression is reported
// again. Called outside the manager and session locks.
func (self *EncryptionSessionManager) notifySessionSealed(session *peerEncryptionSession) {
	alreadySealed := false
	for _, other := range self.sessionsForPeer(session.peerId) {
		if other == session {
			continue
		}
		if _, ok := other.verifiedPeerIdentity(); ok {
			alreadySealed = true
			break
		}
	}
	func() {
		session.stateLock.Lock()
		defer session.stateLock.Unlock()
		session.requiredSendBlockedNotified = false
		session.requiredReceiveDiscardedNotified = false
		session.lastEstablishFailureReason = ""
	}()
	if !alreadySealed {
		self.encryptionEvent(&EncryptionEvent{
			PeerId: session.peerId,
			Type:   EncryptionEventSealed,
		})
	}
}

// PeerEncryptionStates returns the aggregated per-peer encryption status
// across every registered session, deduplicated by peer id (roles and
// companion modes fold into one entry per peer). Empty when encryption is
// off. The complement of the event stream: events are edges, this is state.
func (self *EncryptionSessionManager) PeerEncryptionStates() []*PeerEncryptionState {
	if self.settings.Mode == EncryptionModeOff {
		return nil
	}
	sessions := func() []*peerEncryptionSession {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		out := make([]*peerEncryptionSession, 0, len(self.sessions))
		for _, s := range self.sessions {
			out = append(out, s)
		}
		return out
	}()
	byPeer := map[Id]*PeerEncryptionState{}
	for _, session := range sessions {
		sealed, establishing, keyExchange, identityMode, failureReason := session.encryptionStateSnapshot()
		state, ok := byPeer[session.peerId]
		if !ok {
			state = &PeerEncryptionState{
				PeerId: session.peerId,
			}
			byPeer[session.peerId] = state
		}
		state.Sealed = state.Sealed || sealed
		state.Establishing = state.Establishing || establishing
		if state.KeyExchange == 0 && sealed {
			state.KeyExchange = keyExchange
		}
		// the weakest sealed session speaks for the peer
		if sealed && (state.IdentityMode == PeerIdentityModeNone || identityMode < state.IdentityMode) {
			state.IdentityMode = identityMode
		}
		if state.FailureReason == "" {
			state.FailureReason = failureReason
		}
	}
	out := make([]*PeerEncryptionState, 0, len(byPeer))
	for _, state := range byPeer {
		out = append(out, state)
	}
	return out
}

// called outside the manager and session locks
func (self *EncryptionSessionManager) peerIdentityChanged() {
	for _, callback := range self.peerIdentityChangeCallbacks.Get() {
		HandleError(func() {
			callback()
		})
	}
}

// resolveSendTlsConfig returns a usable TLS config for the TLS-client side,
// falling back to the permissive default.
func resolveSendTlsConfig(cfg *tls.Config) *tls.Config {
	if cfg != nil {
		return cfg.Clone()
	}
	return DefaultSequenceClientTlsConfig()
}

// resolveReceiveTlsConfig returns a usable TLS config for the TLS-server
// side along with the PEM-encoded chain (leaf first) of the cert it
// will present and the PEM-encoded private key matching the leaf.
// Resolution precedence:
//
//  1. `cfg.Certificates` (or `cfg.GetCertificate`) — a caller-supplied full
//     `tls.Config` wins; the leaf cert/key are exported for persistence callers
//     via the returned PEM values.
//  2. `certPem` + `keyPem` — pre-loaded PEM bytes (e.g. from a previous run
//     saved by `Client.EncryptionSessionManager().ProvideTlsCertificatePem()` /
//     `ProvideTlsPrivateKeyPem()`). Parsed into a `tls.Certificate` and folded
//     into a default config.
//  3. Otherwise, generate a fresh ephemeral self-signed cert via
//     `DefaultSequenceServerTlsConfig`.
func resolveReceiveTlsConfig(cfg *tls.Config, certPem, keyPem []byte) (*tls.Config, [][]byte, []byte, error) {
	if cfg != nil && (0 < len(cfg.Certificates) || cfg.GetCertificate != nil) {
		out := cfg.Clone()
		_, exportedKey := exportCertAndKeyPem(out.Certificates)
		return out, certificateToPemChain(out.Certificates), exportedKey, nil
	}
	if 0 < len(certPem) && 0 < len(keyPem) {
		cert, err := tls.X509KeyPair(certPem, keyPem)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("load provide tls cert/key: %w", err)
		}
		if cert.Leaf == nil && 0 < len(cert.Certificate) {
			if leaf, leafErr := x509.ParseCertificate(cert.Certificate[0]); leafErr == nil {
				cert.Leaf = leaf
			}
		}
		out := &tls.Config{
			Certificates:     []tls.Certificate{cert},
			ClientAuth:       tls.RequireAnyClientCert,
			MinVersion:       tls.VersionTLS13,
			NextProtos:       []string{"urnetwork/sequence"},
			CurvePreferences: append([]tls.CurveID(nil), DefaultSequencePostQuantumCurves...),
			// No resumption on per-peer sessions; suppress post-handshake
			// NewSessionTicket records (see DefaultSequenceServerTlsConfig).
			SessionTicketsDisabled: true,
		}
		if cfg != nil {
			if 0 < cfg.MinVersion {
				out.MinVersion = cfg.MinVersion
			}
			if 0 < len(cfg.NextProtos) {
				out.NextProtos = cfg.NextProtos
			}
			if cfg.ClientAuth != tls.NoClientCert {
				out.ClientAuth = cfg.ClientAuth
			}
		}
		return out, certificateToPemChain(out.Certificates), keyPem, nil
	}
	out, err := DefaultSequenceServerTlsConfig()
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg != nil {
		if 0 < cfg.MinVersion {
			out.MinVersion = cfg.MinVersion
		}
		if 0 < len(cfg.NextProtos) {
			out.NextProtos = cfg.NextProtos
		}
		if cfg.ClientAuth != tls.NoClientCert {
			out.ClientAuth = cfg.ClientAuth
		}
	}
	_, generatedKey := exportCertAndKeyPem(out.Certificates)
	return out, certificateToPemChain(out.Certificates), generatedKey, nil
}

// exportCertAndKeyPem returns the leaf cert chain and private key of `certs[0]`
// as PEM bytes, suitable for persistence and later reload through
// `resolveReceiveTlsConfig`. Returns nil for the key if the cert has no private
// key set (e.g. the caller supplied a `tls.Config` with only a `GetCertificate`
// callback).
func exportCertAndKeyPem(certs []tls.Certificate) (certPem []byte, keyPem []byte) {
	if len(certs) == 0 {
		return nil, nil
	}
	cert := certs[0]
	for _, der := range cert.Certificate {
		certPem = append(certPem, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	if cert.PrivateKey != nil {
		if der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey); err == nil {
			keyPem = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		}
	}
	return certPem, keyPem
}

// certificateToPemChain extracts the PEM-encoded chain of the first
// `tls.Certificate` in `certs`, leaf first. Returns nil when `certs` is
// empty or has no DER blocks. Each entry is one PEM block, suitable for
// publishing via `EncryptedKey` and round-tripping through
// `parsePemCertificates` on the verifier side.
func certificateToPemChain(certs []tls.Certificate) [][]byte {
	if len(certs) == 0 {
		return nil
	}
	cert := certs[0]
	out := make([][]byte, 0, len(cert.Certificate))
	for _, der := range cert.Certificate {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	return out
}

func cloneByteSlices(in [][]byte) [][]byte {
	if len(in) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(in))
	for _, b := range in {
		out = append(out, bytes.Clone(b))
	}
	return out
}

// The completion line names the negotiated key-exchange group, so a session
// can be read as post-quantum or classical from the log.
func logTlsHandshake(log Logger, tag string, keyExchange tls.CurveID, err error) {
	if err != nil {
		if log.V(1).Enabled() {
			log.Infof("[tls]%s handshake error = %s\n", tag, err)
		}
	} else {
		if log.V(1).Enabled() {
			log.Infof("[tls]%s handshake complete group=%s\n", tag, tlsKeyExchangeName(keyExchange))
		}
	}
}

// logTlsHandshakePeerCert logs the peer's leaf certificate observed after the
// TLS handshake on the client-role side. Useful when triaging
// `verifyPeerCertAgainstContract` failures: this line shows which cert the peer
// presented, the mismatch log which cert the contract committed to.
func logTlsHandshakePeerCert(log Logger, tag string, peerCerts []*x509.Certificate) {
	if len(peerCerts) == 0 {
		if log.V(1).Enabled() {
			log.Infof("[tls]%s peer presented no certificate\n", tag)
		}
		return
	}
	if log.V(1).Enabled() {
		log.Infof("[tls]%s peer leaf subject=%q (chain length=%d)\n", tag, peerCerts[0].Subject.String(), len(peerCerts))
	}
}

// Testing_DropSessions tears down every session for `peerId` regardless of
// reference count or idle state, modeling a peer-facing total state loss (the
// mirror image of the peer's own process restart: here the LOCAL side forgets
// the peer). Test fixtures use it to construct the asymmetric epoch desync —
// one side holds an established cipher while the other has nothing — that a
// peer instance restart creates mid-transfer.
func (self *EncryptionSessionManager) Testing_DropSessions(peerId Id) {
	if self == nil {
		return
	}
	var dropped []*peerEncryptionSession
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for key, session := range self.sessions {
			if key.peerId == peerId {
				dropped = append(dropped, session)
				delete(self.sessions, key)
			}
		}
	}()
	for _, session := range dropped {
		session.close()
	}
}

// ---- undecryptable-wrap nack (EncryptedControlUnknownWrapNack) ------------
//
// The event-driven half of epoch-desync recovery. A peer that lost its
// responder session (process restart) or holds a stale epoch cannot read the
// sealer's wraps; without feedback the sealer only re-initiates through its
// send-sequence lifecycle, which stalls an active flow for the full
// AckTimeout (see TestEncryptedPeerSessionLossRecovery). The receiver nacks
// the unknown wrap with the epoch it can read or is actively establishing
// (none = unset), and the sealer restarts its handshake only when the peer has
// no live generation. Corruption in flight and ordinary establishment races
// echo a real epoch and are ignored.

func (self *peerEncryptionSession) unknownWrapNackMinInterval() time.Duration {
	if self.settings != nil && 0 < self.settings.UnknownWrapNackMinInterval {
		return self.settings.UnknownWrapNackMinInterval
	}
	return 1 * time.Second
}

func (self *peerEncryptionSession) unknownWrapNackRestartCooldown() time.Duration {
	if self.settings != nil && 0 < self.settings.UnknownWrapNackRestartCooldown {
		return self.settings.UnknownWrapNackRestartCooldown
	}
	return 2 * time.Second
}

// NotifyUndecryptableWrap reports that a wrapped frame from `peerId`, pinned
// by its wire hints to the (complement(senderRole), companion) local session,
// could not be opened by any local cipher. The local session nacks the sealer,
// rate-limited per session.
//
// A wrap no session opens proves nothing about who sent it, and the nack is
// not free: its session, the send sequence that carries it, and the contract
// that sequence asks the platform for are all state for `peerId`. So the
// session is created when absent -- exactly the session the peer's coming
// re-handshake will drive -- only for an authenticated platform relay, and only while the sessions this path created number fewer
// than UnknownWrapNackMaxSessionCount. Otherwise the wrap is nacked through a
// session that already exists, or not at all, and the sealer recovers through
// its sequence lifecycle. A client with encryption off never nacks: it can
// neither open a wrap nor answer the handshake a nack asks for.
func (self *EncryptionSessionManager) NotifyUndecryptableWrap(
	peerId Id,
	senderRole sequenceTlsRole,
	companion bool,
	allowPlatformRecovery bool,
) {
	if self == nil || peerId == (Id{}) {
		return
	}
	if self.settings.Mode == EncryptionModeOff {
		return
	}
	role := senderRole.complement()
	if self.beforeSessionAdmissionLockForTest != nil {
		self.beforeSessionAdmissionLockForTest()
	}
	session := func() *peerEncryptionSession {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if session, ok := self.sessions[sessionKey{peerId: peerId, companion: companion, role: role}]; ok {
			return session
		}
		if !allowPlatformRecovery {
			return nil
		}
		if min(self.settings.UnknownWrapNackMaxSessionCount, self.settings.sessionLimit()/4) <= self.unknownWrapNackSessionCount {
			return nil
		}
		session := self.getOrCreateWithLock(peerId, role, companion)
		if session != nil {
			session.unknownWrapNackCreated = true
			self.unknownWrapNackSessionCount += 1
		}
		return session
	}()
	if session == nil {
		return
	}
	session.sendUnknownWrapNack()
}

// sendUnknownWrapNack emits one rate-limited EncryptedControlUnknownWrapNack
// carrying the epoch this session can currently read or is actively
// establishing (unset when neither exists). Naming the in-flight generation
// distinguishes the normal window where the initiator seals first from a peer
// that actually lost its responder state. Sent fire-and-forget on the
// session's own EC carrier: if the send fails, the next undecryptable wrap
// re-nacks after the interval — the signal is a latency optimization, and the
// sequence-lifecycle recovery remains the backstop.
//
// The session's supervisor (Run) sends it, so a nack starts no goroutine: a
// nack's own worker lived until its carrier took it, and a carrier slow to
// take one held a worker for every nack the interval let through meanwhile. A
// nack due while one waits for the carrier is sent after it, and a later one
// replaces it until then, so the next nack sent names the session's current
// epoch. The caller, the receive loop, never waits.
func (self *peerEncryptionSession) sendUnknownWrapNack() {
	var knownEpochId Id
	emit := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		now := time.Now()
		if now.Sub(self.lastUnknownWrapNackTime) < self.unknownWrapNackMinInterval() {
			return false
		}
		self.lastUnknownWrapNackTime = now
		if self.establishedEpoch != nil {
			knownEpochId = self.establishedEpoch.epochId
		} else if self.handshakeInFlightLocked() {
			knownEpochId = self.epoch.epochId
		}
		return true
	}()
	if !emit {
		return
	}
	ec := &protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlUnknownWrapNack,
		SessionRole: self.role.toProtobuf(),
		Companion:   self.companion,
	}
	if knownEpochId != (Id{}) {
		ec.EpochId = knownEpochId.Bytes()
	}
	self.stampPostQuantumIdentityRequest(ec)
	if self.unknownWrapNackForTest != nil {
		self.unknownWrapNackForTest(ec)
	}
	if self.client == nil || self.client.sendBuffer == nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.pendingUnknownWrapNack = ec
	}()
	select {
	case self.unknownWrapNackReady <- struct{}{}:
	default:
	}
}

// sendPendingUnknownWrapNack makes one attempt to send the pending nack, on
// Run: it waits until the send path takes the nack or refuses it, as each
// attempt of the nack's own worker did, and a refused nack is attempted again
// on Run's next turn, as the worker attempted it again until it was taken or
// the session ended. Between attempts Run reaps an idle session, as it did
// while the worker waited. A panic of the send is logged and leaves Run
// running, as it left the worker's session.
func (self *peerEncryptionSession) sendPendingUnknownWrapNack() {
	ec := func() *protocol.EncryptedControl {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		ec := self.pendingUnknownWrapNack
		self.pendingUnknownWrapNack = nil
		return ec
	}()
	if ec == nil {
		return
	}
	retry := false
	HandleError(func() {
		// unlike the epoch-bound handshake carrier, a failed nack send never
		// closes the session — see sendUnknownWrapNack
		_, retry = self.client.sendBuffer.sendEncryptedControlOnce(
			self.ctx,
			self.peerId,
			self.role,
			ec,
			self.companion,
			self.carrierCompanion,
			self.carrierForceStream.Load(),
			self.carrierNetworkPeer.Load(),
		)
	})
	if !retry {
		return
	}
	// refused while the session and its carrier live: the next attempt is on
	// Run's next turn, after its idle check, unless a later nack replaced
	// this one
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.pendingUnknownWrapNack == nil {
			self.pendingUnknownWrapNack = ec
		}
	}()
	select {
	case self.unknownWrapNackReady <- struct{}{}:
	default:
	}
}

// handleUnknownWrapNack is the sealing side of the exchange: the peer cannot
// read this session's wraps. When the nack is genuine desync evidence — this
// side has an established epoch, the nack names a different epoch (or none),
// and the cooldown has passed — the dead epochs are DEMOTED (cancelled;
// Cipher() returns nil) and a fresh handshake starts immediately. The mode
// contracts then produce the correct recovery on their own:
//
//   - Opportunistic: with the cipher down, resends re-wrap at write time as
//     plaintext (the mode's fail-open contract), so the peer — who accepts
//     plaintext — delivers and acks the backlog, the in-sequence ClientHello
//     delivers behind it, and the re-established epoch re-seals from there.
//     No wedge, no loss. This narrows §8.5-1's plaintext removal to routine
//     rekeys: plaintext recurs ONLY on positive peer-lost-the-session
//     evidence, which is opportunistic's baseline anyway. A forged nack can
//     force this window (rate-limited); opportunistic never claimed
//     active-injection resistance — Required exists for that.
//   - Required: the entry gate holds new application packs at cipher-nil and
//     the write backstop refuses sequenced backlog, so nothing is ever
//     plaintext. The backlog fails at once, and the next send opens a
//     sequence and a handshake of its own. One nack is honoured per
//     cooldown. A nack never leads to a downgrade.
//
// Restarting the handshake WITHOUT demoting cannot work here: rekey
// continuity would keep sealing the backlog under the dead epoch, the
// receiver — unable to sequence frames it cannot decrypt — holds every
// in-order delivery (including the recovery ClientHello, and on any recreated
// sequence the first application pack re-wedges ahead of it) behind a gap
// that never fills (the §8.1 head-of-line shape; both observed directly).
// Client-role only: in TLS only the client can initiate.
func (self *peerEncryptionSession) handleUnknownWrapNack(nackEpochId Id) {
	var backlog *SendBuffer
	if self.RequireEncryption() && self.client != nil && self.client.sendBuffer != nil {
		// the backlog ends with its epochs in one step: no send finds or opens
		// a sequence in between
		backlog = self.client.sendBuffer
		backlog.mutex.Lock()
		defer backlog.mutex.Unlock()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.role != sequenceTlsRoleClient {
		return
	}
	if self.establishedEpoch == nil {
		// pre-establishment retries are owned by the initial-retry machinery
		return
	}
	if nackEpochId != (Id{}) {
		// The peer reports a REAL readable epoch. Whether it matches our
		// established epoch (corruption in flight / stale-or-forged nack) or
		// is an older client-minted generation (the peer is transiently
		// lagging an in-flight rekey), the peer is alive and on a generation
		// we minted, and the new epoch's ClientHello is already riding the
		// reliable EncryptedControl sequence toward it — convergence is
		// guaranteed without our intervention. Demoting here is not just
		// redundant, it MOVES THE TARGET: it tears down the healthy new
		// epoch and starts a newer one, so the peer's in-flight catch-up is
		// now itself stale. Under a slow transport (QUIC-over-DNS) that
		// oscillates into repeated rehandshakes and occasionally overruns a
		// first-attempt deadline (the Dns*Encrypted Required retry pattern).
		// Only an EMPTY nacked epoch — the peer has NO established epoch, so
		// no ClientHello is coming and it cannot converge on its own — earns
		// a demote-and-rehandshake below.
		return
	}
	now := time.Now()
	if now.Before(self.nextUnknownWrapNackRestartTime) {
		// a recovery is (still) in progress; give it the full cooldown
		// before escalating with a fresh demote+handshake
		return
	}
	self.nextUnknownWrapNackRestartTime = now.Add(self.unknownWrapNackRestartCooldown())
	if self.client != nil && self.client.log.V(1).Enabled() {
		self.client.log.Infof(
			"[tls]%s unknown-wrap nack (peer epoch %s vs established %s): demoting dead epoch and re-handshaking\n",
			self.logTag, nackEpochId, self.establishedEpoch.epochId,
		)
	}
	// demote everything the peer provably cannot read; the peer lost (or
	// never had) the state to decrypt these epochs, so their decrypt
	// direction is equally dead
	if self.epoch != nil && self.epoch != self.establishedEpoch {
		self.epoch.cancel()
	}
	if self.priorEstablishedEpoch != nil {
		self.priorEstablishedEpoch.cancel()
		self.priorEstablishedEpoch = nil
	}
	self.establishedEpoch.cancel()
	self.establishedEpoch = nil
	if self.RequireEncryption() {
		self.epoch = nil
		self.notifyRequiredCipherChangedWithLock()
		if backlog != nil {
			backlog.cancelSessionSendSequencesWithLock(self)
		}
		return
	}
	self.buildAndStartEpochWithLock()
}

// maybeFetchPeerClientPublicKeyForIdentity resolves the peer's identity key
// through the session's out-of-band fetcher when NO contract has supplied
// one. The identity-proof design verifies "against the sender's public client
// key (fetched out-of-band, not from the platform-authored contract)" — see
// the EncryptedControlIdentityProof proto doc — but the implementation only
// used the fetcher as a post-contract cross-check, leaving a peer with no
// contract-carried key (certless or contract-free relationships) with NO
// identity path at all. Under EncryptionModeRequired that is a permanent
// establishment failure: the proof buffers forever behind "peer client
// public key not yet known" (observed as 5/5 timeouts in every
// contractTestNone+Encrypted integration config; Opportunistic masked it as
// silent plaintext). The fetched key commits through the same first-set-wins
// path as a contract-carried key and shares the same platform trust root;
// hardening beyond that trust root (the multi-operator quorum) is
// DESIGNNOTES2 Finding 2, unchanged by this.
//
// Rate-limited and single-flight: the verify gate retries on every proof
// resend, and a fetch against an unpublished peer must not turn that into a
// request storm.
func (self *peerEncryptionSession) maybeFetchPeerClientPublicKeyForIdentity() {
	if self.peerClientPublicKeyFetcher == nil {
		return
	}
	start := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if 0 < len(self.peerClientPublicKey) {
			return false
		}
		if self.peerKeyFetchInFlight {
			return false
		}
		now := time.Now()
		if now.Before(self.nextPeerKeyFetchTime) {
			return false
		}
		self.peerKeyFetchInFlight = true
		self.nextPeerKeyFetchTime = now.Add(1 * time.Second)
		return true
	}()
	if !start {
		return
	}
	self.startWorker("identity key fetch", func() {
		defer func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.peerKeyFetchInFlight = false
		}()
		fetched, err := self.peerClientPublicKeyFetcher(self.ctx)
		if err != nil {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[key]%s identity key fetch failed: %s\n", self.logTag, err)
			}
			return
		}
		if len(fetched) == 0 {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[key]%s identity key fetch: peer has not published a key\n", self.logTag)
			}
			return
		}
		// commits through the same first-set-wins path as a contract-carried
		// key (the redundant cross-check it spawns compares the key against
		// itself and stays silent)
		self.SetPeerClientPublicKey(fetched)
	})
}

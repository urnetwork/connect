package connect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"reflect"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/proto"
)

// Orders the built-in security policy rules.
// Every reviewed change to what the built-in policy admits or drops must
// raise it by one: adding a detector or an exception, changing a
// hand-maintained exception table (the Steam and Telegram snapshots), or
// changing a default setting. Never lower it. With the raise, pin the new
// generation's rules digest in securityPolicyRulesPins
// (ip_provider_diagnostics_test.go); TestSecurityPolicyRulesGenerationPin
// fails and prints the digest when a default setting or a hand-maintained
// exception table changed without one. Providers report the generation in
// IpProviderDiagnostics so a client can tell a provider with older rules from
// one with newer rules, which SecurityPolicyHash cannot: a digest has no
// order, and it differs between devices of one build because MaxFlows scales
// with memory.
//
// The feed-generated tables, the CFAA blocklists and the Meta prefixes of the
// WhatsApp exception, are refreshed by every release build and are identified
// only by the hash. A release orders them by itself, and raising the
// generation for a registry refresh would mark every provider not yet on that
// release as older to the clients that are, so the client preference would
// arm on any drop at most of the fleet (docs/IP_SECURITY.md §2.4.2).
//
// Generation 3 (2026-11-09): the special-purpose registry tables of the
// public-destination rule (ip_security_public.go) and the provider-local
// guard (ip_security_local.go).
//
// Generation 4 (2026-11-09): the service anycast addresses, port control,
// TURN and DNS-SD service registration, are provider-local
// (ip_security_local.go, providerLocalAnycastAddrs).
// Generation 5 rechecks the numeric destination when a provider opens its egress socket.
//
// Generation 6 (2026-12-08): the provider-local guard covers what is the
// provider's own, not what is next to it. An IPv4 interface subnet is local
// only when it is /28 or narrower, otherwise the address alone; an IPv6
// interface prefix wider than the guard's /56 is kept only down to /48; and a
// provider-local or service anycast destination is a drop, not an incident
// (ip_security_local.go, providerLocalNetworksSettings).
const SecurityPolicyRulesGeneration uint64 = 6

// The rules generation a policy enforces:
// SecurityPolicyRulesGeneration for the built-in policy in either direction,
// whatever its memory-scaled settings, and 0 (unknown) for a disabled or
// custom policy.
func SecurityPolicyGeneration(policy SecurityPolicy) uint64 {
	switch concrete := policy.(type) {
	case *reverseSecurityPolicy:
		return SecurityPolicyGeneration(concrete.policy)
	case *securityPolicy:
		return SecurityPolicyRulesGeneration
	default:
		return 0
	}
}

// SecurityPolicyIdentity lets a custom provider policy publish an identity
// for its effective rules. The value should change whenever enforcement
// changes and should not contain secrets.
type SecurityPolicyIdentity interface {
	SecurityPolicyHash() string
}

// SecurityPolicyHash returns a stable digest for the effective policy. The
// built-in digest includes every policy setting and the feed-generated
// tables (the CFAA blocklists and the Meta prefixes). Opaque custom policies
// may implement SecurityPolicyIdentity; the fallback identifies their
// concrete type and build, which is deliberately less authoritative but still
// detects stale binaries.
//
// Every provider build computes it, so the identity streams into the digest
// without copying the feed tables (securityPolicyIdentityWriter).
func SecurityPolicyHash(policy SecurityPolicy) string {
	if identity, ok := policy.(SecurityPolicyIdentity); ok {
		if value := identity.SecurityPolicyHash(); value != "" {
			return value
		}
	}
	digest := sha256.New()
	writeSecurityPolicyIdentity(digest, policy)
	return hex.EncodeToString(digest.Sum(nil))
}

// Writes what identifies the policy's effective rules to digest: for the
// built-in policy, in either direction, every setting and the feed-generated
// tables; for a disabled policy its kind; for any other policy its type and
// build.
func writeSecurityPolicyIdentity(digest io.Writer, policy SecurityPolicy) {
	identity := &securityPolicyIdentityWriter{digest: digest}
	identity.writePolicy(policy)
}

// The scratch a policy identity is copied through on its way to the digest.
// Its size only sets how many writes the 400 KB of feed tables take; the
// digest is the same for any size.
const securityPolicyIdentityScratchByteCount = 1024

// Streams a policy identity into a digest through one fixed scratch buffer.
// io.WriteString copies a whole string when the writer is not an
// io.StringWriter, which a sha256 digest is not, so writing the CFAA tables
// (about 400 KB of constants) that way allocated their size again on every
// provider build, all of it garbage. Copied through the scratch, the tables
// and the Meta prefixes allocate nothing; what is left is the settings' json.
// The bytes written are exactly those io.WriteString wrote.
type securityPolicyIdentityWriter struct {
	digest  io.Writer
	scratch [securityPolicyIdentityScratchByteCount]byte
}

// Writes value through the scratch, at most a scratch at a time.
func (self *securityPolicyIdentityWriter) writeString(value string) {
	for 0 < len(value) {
		n := copy(self.scratch[:], value)
		self.digest.Write(self.scratch[:n])
		value = value[n:]
	}
}

// Writes the prefix as prefix.String() spells it, then a newline.
func (self *securityPolicyIdentityWriter) writePrefixLine(prefix netip.Prefix) {
	self.digest.Write(appendSecurityPolicyIdentityPrefixLine(self.scratch[:0], prefix))
}

// Appends prefix.String() and a newline to b. AppendTo spells a valid prefix
// as String does; the zero prefix, which AppendTo leaves empty, is spelled by
// String itself.
func appendSecurityPolicyIdentityPrefixLine(b []byte, prefix netip.Prefix) []byte {
	if prefix.IsValid() {
		b = prefix.AppendTo(b)
	} else {
		b = append(b, prefix.String()...)
	}
	return append(b, '\n')
}

func (self *securityPolicyIdentityWriter) writePolicy(policy SecurityPolicy) {
	self.writeString("urnetwork-security-policy-v1\x00")
	switch concrete := policy.(type) {
	case *reverseSecurityPolicy:
		self.writeString("reverse\x00")
		self.writePolicy(concrete.policy)
	case *securityPolicy:
		self.writeString("builtin\x00")
		configuration := struct {
			Cfaa *CfaaSecurityPolicySettings `json:"cfaa"`
			Dmca *DmcaSecurityPolicySettings `json:"dmca"`
			Web  *WebStandardSettings        `json:"web"`
			// the provider role's guard; absent in the client role, whose
			// digest is unchanged by it
			Local *ProviderLocalSecurityPolicySettings `json:"local,omitempty"`
		}{
			Cfaa: concrete.cfaa.settings,
			Dmca: concrete.dmca.settings,
			Web:  concrete.dmca.web.settings,
		}
		if concrete.providerLocal != nil {
			configuration.Local = concrete.providerLocal.settings
		}
		encoded, err := json.Marshal(configuration)
		if err != nil {
			panic(err)
		}
		self.digest.Write(encoded)
		self.writeString("\x00cfaa4\x00")
		self.writeString(cfaaBlockedPrefixData)
		self.writeString("\x00cfaa6\x00")
		self.writeString(cfaaBlockedPrefix6Data)
		self.writeString("\x00meta\x00")
		for _, prefix := range metaNetworkPrefixes {
			self.writePrefixLine(prefix)
		}
	case *disableSecurityPolicy:
		self.writeString("disabled\x00")
	default:
		self.writeString("opaque\x00")
		self.writeString(reflect.TypeOf(policy).String())
		self.writeString("\x00")
		self.writeString(BuildVersion())
	}
}

// ProviderDiagnostics is the latest identity and source-scoped security
// enforcement telemetry published by one provider exit.
type ProviderDiagnostics struct {
	BuildVersion       string
	SecurityPolicyHash string
	// 0 is unknown: the provider predates the field or runs a policy that is
	// not the built-in one
	SecurityPolicyGeneration uint64
	// The provider counts the remote client's outbound packets as its
	// ingress (it runs Reverse of the client policy), so BlockIngress* are
	// this client's packets the provider policy dropped on the way out, and
	// BlockEgress* are return packets dropped on the way back.
	BlockIngressPacketCount int64
	BlockIngressByteCount   int64
	BlockEgressPacketCount  int64
	BlockEgressByteCount    int64
	Sequence                int64
}

type providerSourceDiagnostics struct {
	blockIngressPacketCount uint64
	blockIngressByteCount   uint64
	blockEgressPacketCount  uint64
	blockEgressByteCount    uint64
	sequence                uint64
	publishedSequence       uint64
}

func (self *RemoteUserNatProvider) ensureSourceDiagnosticsWithLock(sourceId Id) *providerSourceDiagnostics {
	if self.sourceDiagnostics == nil {
		self.sourceDiagnostics = map[Id]*providerSourceDiagnostics{}
	}
	state := self.sourceDiagnostics[sourceId]
	if state == nil {
		if self.memoryBudget() != nil && len(self.sourceDiagnostics) >= self.sourceLifecycleMaxCount() {
			// Advisory records can be evicted; authoritative tombstones cannot.
			for id := range self.sourceDiagnostics {
				delete(self.sourceDiagnostics, id)
				break
			}
		}
		// Sequence 1 publishes provider identity before any block occurs.
		state = &providerSourceDiagnostics{sequence: 1}
		self.sourceDiagnostics[sourceId] = state
	}
	return state
}

func (self *RemoteUserNatProvider) recordProviderBlock(
	sourceId Id,
	ingress bool,
	packetCount int,
	byteCount ByteCount,
) {
	if packetCount <= 0 || byteCount < 0 {
		return
	}
	self.stateLock.Lock()
	state := self.ensureSourceDiagnosticsWithLock(sourceId)
	if ingress {
		state.blockIngressPacketCount += uint64(packetCount)
		state.blockIngressByteCount += uint64(byteCount)
	} else {
		state.blockEgressPacketCount += uint64(packetCount)
		state.blockEgressByteCount += uint64(byteCount)
	}
	state.sequence++
	self.stateLock.Unlock()
}

func (self *RemoteUserNatProvider) providerDiagnosticsMessage(sourceId Id) *protocol.IpProviderDiagnostics {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	state := self.ensureSourceDiagnosticsWithLock(sourceId)
	if state.publishedSequence == state.sequence {
		return nil
	}
	message := &protocol.IpProviderDiagnostics{
		BuildVersion:            self.buildVersion,
		SecurityPolicyHash:      self.securityPolicyHash,
		BlockIngressPacketCount: state.blockIngressPacketCount,
		BlockIngressByteCount:   state.blockIngressByteCount,
		BlockEgressPacketCount:  state.blockEgressPacketCount,
		BlockEgressByteCount:    state.blockEgressByteCount,
		Sequence:                state.sequence,
	}
	// an unknown generation stays absent, as from a provider that predates it
	if self.securityPolicyGeneration != 0 {
		message.SecurityPolicyGeneration = proto.Uint64(self.securityPolicyGeneration)
	}
	return message
}

func (self *RemoteUserNatProvider) markProviderDiagnosticsPublished(sourceId Id, sequence uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if state := self.sourceDiagnostics[sourceId]; state != nil && state.publishedSequence < sequence {
		state.publishedSequence = sequence
	}
}

// Takes back a publication that did not reach the peer, so the next Pack from
// the source publishes it again, unless a later one was published since.
func (self *RemoteUserNatProvider) unmarkProviderDiagnosticsPublished(sourceId Id, sequence uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if state := self.sourceDiagnostics[sourceId]; state != nil && state.publishedSequence == sequence {
		state.publishedSequence = 0
	}
}

// publishProviderDiagnostics is deliberately nonblocking. Identity publishes
// once per source; counters republish only after a block changes them.
//
// They describe the provider and what it dropped of the peer's traffic, so they
// go sealed wherever the peer's session forms or has formed
// (`withholdReadableOption`). The first Pack of a peer that seals can reach here
// before this side seals: this side's epoch establishes at the peer's identity
// proof, and seals only once the send path has reported this side's own proof
// taken, which the peer can have verified, and answered, first. Nothing goes in
// that moment, and the peer's next Pack publishes again.
func (self *RemoteUserNatProvider) publishProviderDiagnostics(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
) {
	source = source.LocalMask()
	message := self.providerDiagnosticsMessage(source.SourceId)
	if message == nil || self.client == nil {
		return
	}
	// Diagnostics are rare lifecycle telemetry, not packet data. Use an
	// ordinary GC-owned protobuf buffer so an asynchronously closing first-send
	// sequence cannot transiently retain a message-pool root across provider
	// lifecycle accounting.
	messageBytes, err := proto.Marshal(message)
	if err != nil {
		return
	}
	frame := &protocol.Frame{
		MessageType:  protocol.MessageType_IpIpProviderDiagnostics,
		MessageBytes: messageBytes,
	}
	returnProvideMode := self.sourceReturnProvideMode(source.SourceId, provideMode)
	returnTransferKey := providerReplyTransferKey(transferKey, returnProvideMode)
	returnOptions := providerReturnTransferOptions(
		self.client.settings.DefaultTransferOpts,
		returnProvideMode,
		returnTransferKey,
	)
	// marked first, since the acknowledgement can run before the send returns
	self.markProviderDiagnosticsPublished(source.SourceId, message.Sequence)
	if !self.client.SendWithTimeout(
		frame,
		source.SourceId,
		func(err error) {
			if errors.Is(err, errSendPackReadableWithheld) {
				self.unmarkProviderDiagnosticsPublished(source.SourceId, message.Sequence)
			}
		},
		0,
		returnOptions,
		returnTransferKey,
		Ctx(self.ctx),
		withholdReadableOption{},
	) {
		self.unmarkProviderDiagnosticsPublished(source.SourceId, message.Sequence)
	}
}

func providerDiagnosticsFromProtocol(message *protocol.IpProviderDiagnostics) *ProviderDiagnostics {
	if message == nil {
		return nil
	}
	return &ProviderDiagnostics{
		BuildVersion:             message.BuildVersion,
		SecurityPolicyHash:       message.SecurityPolicyHash,
		SecurityPolicyGeneration: message.GetSecurityPolicyGeneration(),
		BlockIngressPacketCount:  int64(message.BlockIngressPacketCount),
		BlockIngressByteCount:    int64(message.BlockIngressByteCount),
		BlockEgressPacketCount:   int64(message.BlockEgressPacketCount),
		BlockEgressByteCount:     int64(message.BlockEgressByteCount),
		Sequence:                 int64(message.Sequence),
	}
}

package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// sshPacket is one unencrypted packet of ssh's binary protocol (RFC 4253,
// section 6): its length, the padding's length, the payload and the padding.
func sshPacket(payload []byte) []byte {
	padding := 8 - (5+len(payload))%8
	if padding < 4 {
		padding += 8
	}
	packet := binary.BigEndian.AppendUint32(nil, uint32(1+len(payload)+padding))
	return appTestCat(packet, []byte{byte(padding)}, payload, make([]byte, padding))
}

// sshClientOpening is what a client sends first: its version line, its key
// exchange lists with SSH_MSG_KEXINIT (20), and its half of the exchange with
// SSH_MSG_KEX_ECDH_INIT (30).
func sshClientOpening() [][]byte {
	lists := append([]byte{20}, appTestBytes("cookie", 16)...)
	for _, names := range []string{
		"curve25519-sha256", "ssh-ed25519", "aes128-gcm@openssh.com", "aes128-gcm@openssh.com",
		"hmac-sha2-256", "hmac-sha2-256", "none", "none", "", "",
	} {
		lists = binary.BigEndian.AppendUint32(lists, uint32(len(names)))
		lists = append(lists, names...)
	}
	lists = append(lists, 0, 0, 0, 0, 0)
	exchange := binary.BigEndian.AppendUint32([]byte{30}, 32)
	exchange = append(exchange, appTestBytes("exchange", 32)...)
	return [][]byte{[]byte("SSH-2.0-Go\r\n"), sshPacket(lists), sshPacket(exchange)}
}

// Git hosts take ssh on 443 for networks that drop 22. A public exit passes it
// there from its first packet through a long transfer, on the sender's side
// and on the provider's, and drops it on 22.
func TestSshPassesOnHttpsPortAlone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payloads := append([][]byte{nil}, sshClientOpening()...)
	for i := range 64 {
		payloads = append(payloads, appTestBytes(fmt.Sprintf("ssh-%d", i), 1200))
	}
	for _, c := range []struct {
		port int
		want SecurityPolicyResult
	}{
		{port: 443, want: SecurityPolicyResultAllow},
		{port: 22, want: SecurityPolicyResultDrop},
	} {
		sender, provider, clientId := DefaultSecurityPolicy(ctx), DefaultProviderSecurityPolicy(ctx), NewId()
		for i, payload := range payloads {
			path := appTestPath(IpProtocolTcp, 42200, c.port, i == 0)
			if r, err := sender.InspectEgress(protocol.ProvideMode_Public, path, payload); err != nil || r != c.want {
				t.Errorf("port %d, packet %d: the sender's policy answers %v, %v", c.port, i, r, err)
			}
			if r, err := inspectAndRefreshIngressForSenderBorrowed(provider, clientId, protocol.ProvideMode_Public, *path, payload); err != nil || r != c.want {
				t.Errorf("port %d, packet %d: the provider's policy answers %v, %v", c.port, i, r, err)
			}
		}
	}
}

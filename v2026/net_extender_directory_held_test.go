package connect

import (
	"fmt"
	"net/netip"
	"runtime"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The directory's count of what it holds (HeldByteCount) covers what its
// entries keep on the heap, within a quarter over: 256 each of records listing
// one address and two, revoked identities with their record and address,
// revocations alone, and bootstrap addresses, in a directory with no caps.
func TestExtenderDirectoryHeldByteCountCoversWhatItKeeps(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const count = 256
	var heldByteCount ByteCount
	keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			settings.MaxActiveRecordCount = 0
			settings.MaxAddressCount = 0
			settings.MaxRevokedRecordCount = 0
			settings.MaxExpiredRecordCount = 0
		})
		ip := func(group int, i int) string {
			return netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 8: byte(group), 14: byte(i >> 8), 15: byte(i)}).String()
		}
		// each message as it arrives on the wire, decoded inside the measure as
		// the feed decodes it, so what the directory keeps of it is counted
		messageBytes := [][]byte{}
		add := func(message *protocol.ExtenderGossipMessage) {
			b, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			messageBytes = append(messageBytes, b)
		}
		addRecord := func(publicKey []byte, addresses ...*protocol.ExtenderAddress) {
			add(&protocol.ExtenderGossipMessage{Message: &protocol.ExtenderGossipMessage_Record{
				Record: signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), addresses...),
			}})
		}
		addRevocation := func(publicKey []byte) {
			add(&protocol.ExtenderGossipMessage{Message: &protocol.ExtenderGossipMessage_Revocation{
				Revocation: signTestRevocation(t, rootPrivateKey, publicKey, clock.Now().Add(time.Second)),
			}})
		}
		for i := range count {
			addRecord(newTestExtenderKey(t), testExtenderAddress(ip(1, i)))
			addRecord(newTestExtenderKey(t), testExtenderAddress(ip(2, i)), testExtenderAddress(fmt.Sprintf("192.0.2.%d", i)))
			revokedPublicKey := newTestExtenderKey(t)
			addRecord(revokedPublicKey, testExtenderAddress(ip(3, i)))
			addRevocation(revokedPublicKey)
			addRevocation(newTestExtenderKey(t))
		}
		bootstrapIps := []netip.Addr{}
		for i := range count {
			bootstrapIps = append(bootstrapIps, netip.MustParseAddr(ip(4, i)))
		}
		emptyByteCount := directory.HeldByteCount()

		before := scratchDeviceSettledHeap()
		for _, b := range messageBytes {
			message := &protocol.ExtenderGossipMessage{}
			if err := proto.Unmarshal(b, message); err != nil {
				t.Fatal(err)
			}
			if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
				t.Fatal(err)
			}
		}
		for _, bootstrapIp := range bootstrapIps {
			directory.AddBootstrap(bootstrapIp, ExtenderSourceDns)
		}
		after := scratchDeviceSettledHeap()
		runtime.KeepAlive(messageBytes)
		heldByteCount = directory.HeldByteCount() - emptyByteCount
		return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
	})
	t.Logf("%d entries of each kind: kept %d bytes, counted %d", count, keptByteCount, heldByteCount)
	if heldByteCount < keptByteCount {
		t.Errorf("the count %d is under the %d bytes the directory keeps", heldByteCount, keptByteCount)
	}
	if 5*mostKeptByteCount < 4*heldByteCount {
		t.Errorf("the count %d is more than a quarter over the %d bytes the directory keeps", heldByteCount, mostKeptByteCount)
	}
}

package connect

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Several calls at once through one phone whose memory is full: every packet comes through,
// in the order in which they came.
func TestCallsAtOnceAllComeThrough(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const callCount = 5
		budget := NewTransferMemoryBudget(mib(2))
		settings := DefaultLocalUserNatSettings()
		settings.MemoryBudget, settings.Log = budget, NewNoopLogger()
		settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("nothing is outside")
			},
		}
		nat, err := TryNewLocalUserNat(t.Context(), "calls-at-once", settings)
		if err != nil {
			t.Fatal(err)
		}
		defer nat.CloseAndWait(context.Background())
		provider := newNatProviderMemory(t, newNatProviderMemoryClient(t), nat, func(settings *RemoteUserNatProviderSettings) {
			settings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		})
		provider.localUserNatUnsub()
		fill := budget.Available() - 20_000
		if !budget.TryReserve(fill) {
			t.Fatal("premise: the memory did not fill")
		}
		defer budget.Release(fill)
		sources, want, through := map[Id]int{}, []int{}, []int{}
		goOn := make(chan struct{})
		provider.beforeLocalUserNatAdmissionForTest = func(sourceId Id, _ [][]byte) {
			through = append(through, sources[sourceId])
			if len(through) == 1 {
				<-goOn
			}
		}
		for call := range callCount {
			source := SourceId(NewId())
			sources[source.SourceId] = call
			want = append(want, call)
			go func() {
				packet := MessagePoolCopy(ipOosUdpPacket(udpTestPath(4), make([]byte, 240)))
				defer MessagePoolReturn(packet)
				frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: packet}
				provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Network})
			}()
			synctest.Wait()
		}
		if len(through) != 1 {
			t.Errorf("premise: %d packets are through while the first is on its way, want only that", len(through))
		}
		close(goOn)
		synctest.Wait()
		if !slices.Equal(through, want) {
			t.Errorf("the packets of the calls %v went on, want %v", through, want)
		}
	})
}

// An upload through the same phone comes through before a call that came after it.
func TestUploadComesThroughBesideCalls(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(2))
		f := newReliableTcpIngressFixtureWithPath(t, reliableDeliveryTestPath(4), budget)
		sequence := f.runningReceiveSequence()
		(<-f.tcp.sendItems).release()
		fill := budget.Available() - 20_000
		if !budget.TryReserve(fill) {
			t.Fatal("premise: the memory did not fill")
		}
		defer budget.Release(fill)
		calls, goOn := 0, make(chan struct{})
		defer close(goOn)
		f.provider.beforeLocalUserNatAdmissionForTest = func(Id, [][]byte) {
			calls += 1
			<-goOn
		}
		call := func() {
			go func() {
				packet := MessagePoolCopy(ipOosUdpPacket(udpTestPath(4), make([]byte, 240)))
				defer MessagePoolReturn(packet)
				frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: packet}
				f.provider.ClientReceive(SourceId(NewId()), []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Network})
			}()
			synctest.Wait()
		}
		call()
		payload := []byte("a part of the upload")
		f.pack(sequence, 0, payload)
		synctest.Wait()
		call()
		if calls != 1 || len(f.tcp.sendItems) != 0 {
			t.Errorf("premise: %d calls and %d parts of the upload go on while the first call does, want only that", calls, len(f.tcp.sendItems))
		}
		goOn <- struct{}{}
		synctest.Wait()
		if calls != 2 {
			t.Errorf("%d calls went on, want both", calls)
		}
		select {
		case item := <-f.tcp.sendItems:
			if !bytes.Equal(item.tcp.payload, payload) {
				t.Errorf("the upload came with %q", item.tcp.payload)
			}
			item.release()
		default:
			t.Error("the upload did not come through before the second call")
		}
	})
}

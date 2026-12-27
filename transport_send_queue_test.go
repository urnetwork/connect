// What a small message waits for beside an upload on the same connection
// (PlatformTransportSettings.TransportSendBufferByteCount).
package connect

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

const (
	uploadTestLargeByteCount = 12000
	uploadTestLargeCount     = 64
	uploadTestLargeValue     = byte(1)
	uploadTestSmallValue     = byte(2)
)

// Sends one message whose first byte is value to a peer of its own, for as long
// as it takes to find a connection.
func writeTestSendQueueMessage(routes *RouteManager, value byte, byteCount int) error {
	writer := routes.OpenMultiRouteWriter(DestinationId(NewId()))
	defer routes.CloseMultiRouteWriter(writer)
	message := MessagePoolGet(byteCount)
	clear(message)
	message[0] = value
	accepted, err := writer.WriteDetailed(context.Background(), message, -1)
	if err == nil && !accepted {
		err = fmt.Errorf("message %d was refused", value)
	}
	if err != nil {
		MessagePoolReturn(message)
	}
	return err
}

// Fills the connection of routes with an upload until one more of its messages
// waits, then sends a small message. Returns once both wait, and what they end
// with. The connection's line stands still meanwhile.
func startTestUploadWithSmallMessage(t *testing.T, routes *RouteManager) (done chan error) {
	t.Helper()
	done = make(chan error, 2)
	go func() {
		writer := routes.OpenMultiRouteWriter(DestinationId(NewId()))
		defer routes.CloseMultiRouteWriter(writer)
		for range uploadTestLargeCount {
			message := MessagePoolGet(uploadTestLargeByteCount)
			clear(message)
			message[0] = uploadTestLargeValue
			if accepted, err := writer.WriteDetailed(context.Background(), message, -1); !accepted {
				MessagePoolReturn(message)
				done <- fmt.Errorf("the upload ended early: %v", err)
				return
			}
		}
		done <- nil
	}()
	synctest.Wait()
	go func() { done <- writeTestSendQueueMessage(routes, uploadTestSmallValue, 200) }()
	synctest.Wait()
	select {
	case err := <-done:
		t.Fatalf("a message found room on a full connection: %v", err)
	default:
	}
	return done
}

// Checks that every message arrived once and that the small one was behind no
// more of the upload than the connection may take, and the one message of the
// upload that waited before it. order has the first byte of each message the
// line carried after it stood still.
func checkTestUploadOrder(t *testing.T, byteLimit ByteCount, order []byte) {
	t.Helper()
	smallIndex := -1
	for index, value := range order {
		if value == uploadTestSmallValue {
			smallIndex = index
		}
	}
	if len(order) != uploadTestLargeCount+1 || smallIndex < 0 {
		t.Fatalf("the line carried %d messages, the small one at %d, want %d", len(order), smallIndex, uploadTestLargeCount+1)
	}
	ahead := ByteCount(smallIndex * uploadTestLargeByteCount)
	if most := byteLimit + 2*uploadTestLargeByteCount; most < ahead {
		t.Errorf("limit %d: the small message was behind %d bytes of the upload, want at most %d", byteLimit, ahead, most)
	}
}

// Beside an upload, a small message enters an H1 line after what the
// connection may take, whatever the size of the upload's messages.
func TestPlatformH1SmallMessageBesideAnUpload(t *testing.T) {
	resetH1UpgradeTestState(t)
	for _, h1Plus := range []bool{true, false} {
		for _, byteLimit := range []ByteCount{kib(8), kib(16), kib(32)} {
			t.Run(fmt.Sprintf("h1plus=%t/limit=%d", h1Plus, byteLimit), func(t *testing.T) {
				MessagePoolReturn(MessagePoolGet(1))
				synctest.Test(t, func(t *testing.T) {
					fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
						settings.EnableH1Plus = h1Plus
						settings.TransportBufferSize = DefaultPlatformTransportSettings().TransportBufferSize
						settings.TransportSendBufferByteCount = byteLimit
					})
					// the peer stops reading behind the first message
					if err := writeTestSendQueueMessage(fixture.routes, 3, 64); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					done := startTestUploadWithSmallMessage(t, fixture.routes)
					close(fixture.peerReadResume)
					for range 2 {
						if err := <-done; err != nil {
							t.Fatal(err)
						}
					}
					synctest.Wait()
					checkTestUploadOrder(t, byteLimit, messageFirstBytes(fixture.payloadMessagesSnapshot())[1:])
				})
			})
		}
	}
}

// The same on H3, with one stream and with datagrams beside it.
func TestPlatformH3SmallMessageBesideAnUpload(t *testing.T) {
	for _, streamOnly := range []bool{true, false} {
		for _, byteLimit := range []ByteCount{kib(8), kib(16), kib(32)} {
			t.Run(fmt.Sprintf("streamOnly=%t/limit=%d", streamOnly, byteLimit), func(t *testing.T) {
				h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
					newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
					release := make(chan struct{})
					// written by one writer at a time, and read once all are done
					sent := make(chan byte, 2*uploadTestLargeCount)
					fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
						settings.TransportSendBufferByteCount = byteLimit
						settings.beforeH3StreamWriteForTest = func() { <-release }
						settings.H3SendLaneObserver = func(message []byte, _ bool) { sent <- message[0] }
					})
					if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
						t.Fatal("the connection was not made")
					}
					done := startTestUploadWithSmallMessage(t, fixture.routes)
					close(release)
					for range 2 {
						if err := <-done; err != nil {
							t.Fatal(err)
						}
					}
					if took := fixture.waitFor(time.Minute, func() bool { return len(sent) == uploadTestLargeCount+1 }); took < 0 {
						t.Fatalf("the line carried %d messages", len(sent))
					}
					order := []byte{}
					for range len(sent) {
						order = append(order, <-sent)
					}
					checkTestUploadOrder(t, byteLimit, order)
				})
			})
		}
	}
}

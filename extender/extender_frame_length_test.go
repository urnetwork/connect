// The 4-byte length before an extender frame is unsigned. A length past the
// frame's bound is told apart from a header or refused before anything is
// allocated for it, whatever the size of an int.

package extender

import (
	"bufio"
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Lengths no frame has: just past a header's bound, and each side of the
// largest int of 32 bits.
func testOverlongFrameLengths(maxByteCount uint32) []uint32 {
	return []uint32{maxByteCount + 1, math.MaxInt32, math.MaxInt32 + 1, math.MaxUint32 - 3, math.MaxUint32}
}

// A terminated stream whose first bytes are no header's length is http, which
// refuses a request that doesn't parse.
func TestExtenderStreamPastTheHeaderBoundIsHttp(t *testing.T) {
	for _, length := range testOverlongFrameLengths(uint32(connect.DefaultExtenderFormatSettings().MaxHeaderByteCount)) {
		server, recorder := newTestErrorServer(t, []string{"dest.example"}, nil)
		clientConn, serverConn := net.Pipe()
		clientConn.SetDeadline(time.Now().Add(30 * time.Second))
		served := make(chan any, 1)
		go func() {
			defer func() {
				r := recover()
				serverConn.Close()
				served <- r
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server.serveTerminatedConnection(ctx, cancel, serverConn, "", "")
		}()
		go func() {
			clientConn.Write(append(binary.BigEndian.AppendUint32(nil, length), "\r\n\r\n"...))
		}()
		response, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
		if err != nil {
			t.Errorf("a stream starting with %#x got no http answer: %v", length, err)
		} else {
			if response.StatusCode != http.StatusBadRequest {
				t.Errorf("a stream starting with %#x got status %d, want %d", length, response.StatusCode, http.StatusBadRequest)
			}
			response.Body.Close()
		}
		clientConn.Close()
		if r := <-served; r != nil {
			t.Errorf("a stream starting with %#x ended with %v", length, r)
		}
		for _, stage := range []string{"header body", "header decode"} {
			if reports := recorder.stageReports(stage); 0 < len(reports) {
				t.Errorf("a stream starting with %#x was read as a header: %v", length, reports[0].err)
			}
		}
	}
}

// The feed over a websocket refuses a frame past the feed's bound before it is
// complete, and sends nothing of it.
func TestLagFeedConnRefusesAnOverlongFrame(t *testing.T) {
	for _, length := range testOverlongFrameLengths(connect.ExtenderFeedMaxFrameByteCount) {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("a frame of %#x bytes ended with %v", length, r)
				}
			}()
			// refused before the websocket is reached, so there is none
			conn := &extenderLagFeedConn{}
			if n, err := conn.Write(binary.BigEndian.AppendUint32(nil, length)); err == nil {
				t.Errorf("a frame of %#x bytes was taken: %d", length, n)
			}
		}()
	}
}

package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

func TestProvideRegistrationContractReadiness(t *testing.T) {
	for _, test := range []struct {
		name                          string
		rejected, differentCredential bool
		wantHellos                    int64
	}{
		{name: "same credential"},
		{name: "different credential", differentCredential: true, wantHellos: 1},
		{name: "rejected registration", rejected: true, wantHellos: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var hellos, providePosts, contractPosts atomic.Int64
			response, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{
				{MessageType: protocol.MessageType_TransferCreateContractResult},
			}})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/hello":
					hellos.Add(1)
					_, _ = w.Write([]byte("{}"))
				case "/connect/control":
					var args ConnectControlArgs
					err := json.NewDecoder(request.Body).Decode(&args)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					raw, err := base64.StdEncoding.DecodeString(args.Pack)
					pack := &protocol.Pack{}
					if err != nil || proto.Unmarshal(raw, pack) != nil || len(pack.Frames) != 1 {
						http.Error(w, "invalid control pack", http.StatusBadRequest)
						return
					}
					switch pack.Frames[0].GetMessageType() {
					case protocol.MessageType_TransferProvide:
						providePosts.Add(1)
						if test.rejected {
							_, _ = w.Write([]byte(`{"error":{"message":"registration rejected"}}`))
							return
						}
						_, _ = w.Write([]byte(`{"pack":""}`))
					case protocol.MessageType_TransferCreateContract:
						contractPosts.Add(1)
						_ = json.NewEncoder(w).Encode(ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(response)})
					default:
						http.Error(w, "unexpected control frame", http.StatusBadRequest)
					}
				default:
					http.NotFound(w, request)
				}
			}))
			defer server.Close()
			strategy, direct := newDeliveryTestStrategy(t, nil)
			credential := rand.Text()
			provideControl := NewApiOutOfBandControl(t.Context(), strategy, credential, server.URL)
			defer provideControl.Close()
			if test.differentCredential {
				credential = rand.Text()
			}
			contractControl := NewApiOutOfBandControl(t.Context(), strategy, credential, server.URL)
			defer contractControl.Close()
			call := func(control *ApiOutOfBandControl, messageType protocol.MessageType) error {
				done := make(chan error, 1)
				control.SendControlWithCtx(t.Context(), []*protocol.Frame{{MessageType: messageType}},
					func(_ []*protocol.Frame, err error) { done <- err })
				select {
				case err := <-done:
					return err
				case <-t.Context().Done():
					return context.Cause(t.Context())
				}
			}
			if err := call(provideControl, protocol.MessageType_TransferProvide); (err != nil) != test.rejected {
				t.Fatalf("registration error = %v, rejected = %t", err, test.rejected)
			}
			if providePosts.Load() != 1 || hellos.Load() != 0 {
				t.Fatalf("registration posts = %d, preflights = %d", providePosts.Load(), hellos.Load())
			}
			if err := call(contractControl, protocol.MessageType_TransferCreateContract); err != nil {
				t.Fatal(err)
			}
			if hellos.Load() != test.wantHellos || contractPosts.Load() != 1 || strategy.dialerDelivered(direct) {
				t.Fatalf("preflights = %d, want %d, contract posts = %d, delivered = %t",
					hellos.Load(), test.wantHellos, contractPosts.Load(), strategy.dialerDelivered(direct))
			}
		})
	}
}

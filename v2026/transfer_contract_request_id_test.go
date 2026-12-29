// A contract request carries a request id that the platform dedupes on. The
// id belongs to one operation for a contract need: it is kept for a retry of
// the need after a request got no answer, so the platform answers the retry
// with the contract the first request may have created, until the need gets
// an answer or reaches its deadline, and it is new for every other request.
package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

var errContractRequestIdTestLostAnswer = errors.New("synthetic lost contract answer")

// The request id of the fixture's request at index.
func contractRequestIdOf(t *testing.T, oob *pendingContractCreates, index int) []byte {
	t.Helper()
	oob.stateLock.Lock()
	defer oob.stateLock.Unlock()
	if len(oob.requests) <= index {
		t.Fatalf("request %d was never sent (%d sent)", index, len(oob.requests))
	}
	requestId := oob.requests[index].RequestId
	if len(requestId) != 16 {
		t.Fatalf("request %d carries a request id of %d bytes", index, len(requestId))
	}
	return requestId
}

// One synthetic CreateContractResult frame, which the test returns.
func contractRequestIdResultFrame(t *testing.T, result *protocol.CreateContractResult) *protocol.Frame {
	t.Helper()
	frame, err := ToFrame(result, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { MessagePoolReturn(frame.MessageBytes) })
	return frame
}

// A synthetic contract for `key` from `client`, as the platform answers.
func contractRequestIdContractFrame(t *testing.T, client *Client, key ContractKey) *protocol.Frame {
	t.Helper()
	storedBytes, err := ProtoMarshal(&protocol.StoredContract{
		ContractId:        NewId().Bytes(),
		SourceId:          client.ClientId().Bytes(),
		DestinationId:     key.Destination.DestinationId.Bytes(),
		TransferByteCount: uint64(client.ContractManager().settings.InitialContractTransferByteCount),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { MessagePoolReturn(storedBytes) })
	return contractRequestIdResultFrame(t, &protocol.CreateContractResult{Contract: &protocol.Contract{
		StoredContractBytes: storedBytes,
		ProvideMode:         protocol.ProvideMode_Network,
	}})
}

// A request that got no answer, through a lost answer or the answer that its
// id is still being created, leaves its id to the same need's next request.
// Only then can the platform answer the retry with the contract the first
// request created instead of escrowing a second one.
func TestCreateContractRequestIdKeptForUnansweredRetry(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}

	manager.CreateContract(key, 0, 1024)
	first := contractRequestIdOf(t, oob, 0)
	oob.complete(0, errContractRequestIdTestLostAnswer)

	manager.CreateContract(key, 0, 1024)
	if retry := contractRequestIdOf(t, oob, 1); !bytes.Equal(retry, first) {
		t.Fatal("the retry of a request whose answer was lost carries a new request id")
	}
	// neither contract nor error: the platform is still creating the id
	oob.completeFrames(1, []*protocol.Frame{contractRequestIdResultFrame(t, &protocol.CreateContractResult{})}, nil)

	manager.CreateContract(key, 0, 1024)
	if retry := contractRequestIdOf(t, oob, 2); !bytes.Equal(retry, first) {
		t.Fatal("the retry after an in-progress answer carries a new request id")
	}
	// a successful round trip also clears the process-wide backend failure
	// streak the lost answer started
	oob.completeFrames(2, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// An answer, a contract or an error, retires the id: the need's next request
// is a new request, which the platform must not answer with the contract the
// answered one created. Each answer is followed by one more request, so
// answer i is request 2i and the request after it is 2i+1.
func TestCreateContractRequestIdRetiredByAnswer(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	contractError := protocol.ContractError_Setup
	answers := []*protocol.Frame{
		contractRequestIdContractFrame(t, client, key),
		contractRequestIdResultFrame(t, &protocol.CreateContractResult{Error: &contractError}),
	}
	for index, answer := range answers {
		manager.CreateContract(key, 0, 1024)
		answered := contractRequestIdOf(t, oob, 2*index)
		oob.completeFrames(2*index, []*protocol.Frame{answer}, nil)
		manager.CreateContract(key, 0, 1024)
		if next := contractRequestIdOf(t, oob, 2*index+1); bytes.Equal(next, answered) {
			t.Fatalf("answer %d did not retire its request id", index)
		}
		oob.completeFrames(2*index+1, []*protocol.Frame{contractRequestIdResultFrame(t, &protocol.CreateContractResult{Error: &contractError})}, nil)
	}
	if count := oob.count(); count != 2*len(answers) {
		t.Fatalf("%d requests, want %d", count, 2*len(answers))
	}
}

// A local control answer discarded after its request ended had its contracts
// closed, so the request was answered and its id is retired.
func TestCreateContractRequestIdRetiredByDiscardedAnswer(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	manager.CreateContract(key, 0, 1024)
	discarded := contractRequestIdOf(t, oob, 0)
	oob.complete(0, errors.Join(errOobResultDiscarded, context.DeadlineExceeded))
	manager.CreateContract(key, 0, 1024)
	if next := contractRequestIdOf(t, oob, 1); bytes.Equal(next, discarded) {
		t.Fatal("a discarded answer left its request id to a retry, which the platform answers with the closed contract")
	}
	oob.completeFrames(1, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// Another need, another sequence index, another key or another size, never
// shares an id: not with a need whose request is in flight, and not with one
// whose request ended unanswered and keeps its id for a retry. Every need
// here is in flight at once, all end unanswered, and then each need's retry
// carries its own kept id, never another need's, and a new need gets a new
// id.
func TestCreateContractRequestIdNewForAnotherNeed(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	initial := manager.settings.InitialContractTransferByteCount
	needs := []struct {
		key       ContractKey
		index     uint64
		byteCount ByteCount
	}{
		{key: key, index: 0, byteCount: 1024},
		// another sequence index
		{key: key, index: 1, byteCount: 1024},
		// another key
		{key: ContractKey{Destination: DestinationId(NewId())}, index: 0, byteCount: 1024},
		// another size
		{key: key, index: 0, byteCount: 4 * initial},
	}
	for _, need := range needs {
		manager.CreateContract(need.key, need.index, need.byteCount)
	}
	kept := map[string]int{}
	for index := range needs {
		kept[string(contractRequestIdOf(t, oob, index))] = index
	}
	if len(kept) != len(needs) {
		t.Fatalf("%d needs in flight at once shared request ids: %d distinct", len(needs), len(kept))
	}
	for index := range needs {
		oob.complete(index, errContractRequestIdTestLostAnswer)
	}

	// the retries, in reverse order, so a need whose retry took another
	// need's kept id would be caught by the id it carries
	for i := len(needs) - 1; 0 <= i; i -= 1 {
		manager.CreateContract(needs[i].key, needs[i].index, needs[i].byteCount)
		retryIndex := 2*len(needs) - 1 - i
		owner, ok := kept[string(contractRequestIdOf(t, oob, retryIndex))]
		if !ok {
			t.Fatalf("need %d's retry did not carry its unanswered id", i)
		}
		if owner != i {
			t.Fatalf("need %d's retry carried need %d's unanswered id", i, owner)
		}
	}
	// an unanswered id followed by a different need: a new id
	manager.CreateContract(ContractKey{Destination: DestinationId(NewId())}, 0, 1024)
	if _, ok := kept[string(contractRequestIdOf(t, oob, 2*len(needs)))]; ok {
		t.Fatal("a new need carried another need's unanswered id")
	}
	// a completed round trip clears the process-wide failure streak
	for index := len(needs); index <= 2*len(needs); index += 1 {
		oob.completeFrames(index, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
	}
}

// An id kept for an unanswered need is never sent by another need, even when
// the kept request has ended: a successor index of the same key, or a larger
// reservation of the same key and index. Each request ends before the next is
// made.
func TestCreateContractRequestIdUnansweredNotReusedByAnotherNeed(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	initial := manager.settings.InitialContractTransferByteCount

	// a successor index of the same key
	manager.CreateContract(key, 0, 1024)
	kept := contractRequestIdOf(t, oob, 0)
	oob.complete(0, errContractRequestIdTestLostAnswer)
	manager.CreateContract(key, 1, 1024)
	if next := contractRequestIdOf(t, oob, 1); bytes.Equal(next, kept) {
		t.Fatal("a successor index sent the unanswered need's request id")
	}
	oob.complete(1, errContractRequestIdTestLostAnswer)

	// a larger reservation for the same index
	other := ContractKey{Destination: DestinationId(NewId())}
	manager.CreateContract(other, 0, 4*initial)
	kept = contractRequestIdOf(t, oob, 2)
	oob.complete(2, errContractRequestIdTestLostAnswer)
	manager.CreateContract(other, 0, 8*initial)
	if next := contractRequestIdOf(t, oob, 3); bytes.Equal(next, kept) {
		t.Fatal("a larger reservation sent the unanswered need's request id")
	}
	oob.complete(3, errContractRequestIdTestLostAnswer)

	// a completed round trip clears the process-wide failure streak
	manager.CreateContract(key, 2, 1024)
	oob.completeFrames(4, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// A queue generation retired by a route promotion can still have its request
// in flight when the replacement asks for the same need. The replacement gets
// a new id: with the old one, the platform would answer both with one
// contract, which the retired generation closes while the replacement uses it.
// The old request's end leaves the replacement's id alone.
func TestCreateContractRequestIdNotSharedWithRequestInFlight(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	manager.CreateContract(key, 0, 1024)
	retired := contractRequestIdOf(t, oob, 0)
	manager.FlushContractQueue(key, false)
	manager.CreateContract(key, 0, 1024)
	replacement := contractRequestIdOf(t, oob, 1)
	if bytes.Equal(replacement, retired) {
		t.Fatal("two requests in flight share a request id")
	}
	oob.complete(0, errContractRequestIdTestLostAnswer)
	oob.complete(1, errContractRequestIdTestLostAnswer)
	manager.CreateContract(key, 0, 1024)
	if retry := contractRequestIdOf(t, oob, 2); !bytes.Equal(retry, replacement) {
		t.Fatal("the retry did not keep the replacement's request id")
	}
	oob.completeFrames(2, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// An id is kept for CreateContractRequestIdTimeout from its first send. Past
// it, the platform's record is gone too, and the retry gets a new id. The
// kept id's first send is moved back past the timeout instead of waiting.
func TestCreateContractRequestIdExpires(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}

	manager.CreateContract(key, 0, 1024)
	first := contractRequestIdOf(t, oob, 0)
	oob.complete(0, errContractRequestIdTestLostAnswer)
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		if len(manager.createContractRequestIds) != 1 {
			t.Fatalf("one unanswered need keeps %d ids", len(manager.createContractRequestIds))
		}
		for _, entry := range manager.createContractRequestIds {
			entry.createTime = entry.createTime.Add(-manager.settings.CreateContractRequestIdTimeout)
		}
	}()
	manager.CreateContract(key, 0, 1024)
	if retry := contractRequestIdOf(t, oob, 1); bytes.Equal(retry, first) {
		t.Fatal("an id past its timeout was kept")
	}
	oob.completeFrames(1, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// At CreateContractRequestIdMaxCount the id kept longest is dropped for a new
// need's, and the need that lost its id gets a new one.
func TestCreateContractRequestIdBounded(t *testing.T) {
	settings := DefaultClientSettings()
	settings.ContractManagerSettings.CreateContractRequestIdMaxCount = 1
	client, oob := newPendingContractClient(t, settings)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	manager.CreateContract(key, 0, 1024)
	first := contractRequestIdOf(t, oob, 0)
	oob.complete(0, errContractRequestIdTestLostAnswer)
	manager.CreateContract(key, 1, 1024)
	oob.complete(1, errContractRequestIdTestLostAnswer)
	manager.CreateContract(key, 0, 1024)
	if retry := contractRequestIdOf(t, oob, 2); bytes.Equal(retry, first) {
		t.Fatal("an id dropped at the bound was kept")
	}
	oob.completeFrames(2, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		if 1 < len(manager.createContractRequestIds) {
			t.Fatalf("the bound of one keeps %d ids", len(manager.createContractRequestIds))
		}
	}()
}

// A non-positive timeout sends no request id, as a release before request ids.
func TestCreateContractRequestIdOff(t *testing.T) {
	settings := DefaultClientSettings()
	settings.ContractManagerSettings.CreateContractRequestIdTimeout = 0
	client, oob := newPendingContractClient(t, settings)
	key := ContractKey{Destination: DestinationId(NewId())}
	client.ContractManager().CreateContract(key, 0, 1024)
	oob.stateLock.Lock()
	requestId := oob.requests[0].RequestId
	oob.stateLock.Unlock()
	if len(requestId) != 0 {
		t.Fatal("a request carries an id with request ids off")
	}
	oob.completeFrames(0, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// A local control answer that arrives after its request ended is closed and
// discarded, and the error says so (errOobResultDiscarded) when the answer
// held a contract or an error. A late answer that the id is still being
// created answered nothing, and neither did a request that ended with no
// answer: neither is marked, so the request's id is kept for a retry.
func TestPrivateLocalOobDiscardedAnswerIsMarked(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		api, strategy := authObservationTestApi(t.Context(), nil, true, serialTestRoundTripper(func(*http.Request) (*http.Response, error) {
			t.Error("local control escaped to HTTP")
			return nil, errors.New("forbidden")
		}))
		defer api.Close()
		strategy.settings.RequestTimeout = 3 * time.Second
		source, destination, contract := NewId(), NewId(), NewId()
		token := lateLocalJwt(t, source)
		resultPack := func(result *protocol.CreateContractResult) *ConnectControlResult {
			frame, err := ToFrame(result, DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			defer MessagePoolReturn(frame.MessageBytes)
			pack, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{frame}})
			if err != nil {
				t.Fatal(err)
			}
			return &ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(pack)}
		}
		contractError := protocol.ContractError_Setup
		cases := []struct {
			name string
			// nil: the request ends with no answer
			answer func() *ConnectControlResult
			marked bool
		}{
			{name: "contract", answer: func() *ConnectControlResult { return lateLocalResult(t, source, destination, contract) }, marked: true},
			{name: "error", answer: func() *ConnectControlResult { return resultPack(&protocol.CreateContractResult{Error: &contractError}) }, marked: true},
			{name: "in progress", answer: func() *ConnectControlResult { return resultPack(&protocol.CreateContractResult{}) }, marked: false},
			{name: "none", answer: nil, marked: false},
		}
		var answer func() *ConnectControlResult
		control := NewApiOutOfBandControlWithLocalControl(t.Context(), strategy, token, "https://local.invalid", privateLocalControl(func(ctx context.Context, jwt string, args *ConnectControlArgs) (*ConnectControlResult, error) {
			switch lateLocalMessages(t, args)[0].(type) {
			case *protocol.CreateContract:
				<-ctx.Done()
				if answer == nil {
					return nil, ctx.Err()
				}
				return answer(), nil
			default:
				return &ConnectControlResult{}, nil
			}
		}))
		for _, c := range cases {
			answer = c.answer
			frame, err := ToFrame(&protocol.CreateContract{DestinationId: destination.Bytes(), TransferByteCount: 1024, RequestId: NewId().Bytes()}, DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			control.SendControl([]*protocol.Frame{frame}, func(frames []*protocol.Frame, err error) {
				done <- err
			})
			err = <-done
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: cancellation identity lost: %v", c.name, err)
			}
			if marked := errors.Is(err, errOobResultDiscarded); marked != c.marked {
				t.Fatalf("%s: discarded answer marked %t, want %t", c.name, marked, c.marked)
			}
		}
		if err := control.CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// A result with neither a contract nor an error, the answer that an earlier
// copy of the request's id is still creating, resolves nothing for the
// whole-work owner: that copy may admit a contract this answer does not
// carry, so the cut stays incomplete, as after a lost answer.
func TestWholeWorkActualInProgressCreateResultCannotCertifyEmptyOwner(t *testing.T) {
	oob := &wholeWorkTestOob{entered: make(chan struct{}), ordinary: NewNoContractClientOob()}
	client := newWholeWorkTestClient(t, oob, nil)
	manager := client.ContractManager()
	manager.CreateContract(ContractKey{Destination: DestinationId(NewId())}, 0, 100)
	<-oob.entered
	frame, err := ToFrame(&protocol.CreateContractResult{}, manager.settings.ProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	oob.stateLock.Lock()
	callback := oob.callback
	oob.stateLock.Unlock()
	callback([]*protocol.Frame{frame}, nil)
	MessagePoolReturn(frame.MessageBytes)
	cut, err := manager.OriginalWorkCut(t.Context(), 9, 124, [32]byte{88})
	if err != nil || cut.Complete {
		t.Fatal("an in-progress answer became an empty complete window", cut, err)
	}
}

// Ending a need's operation drops its id: the need's next request is a new
// operation with a new id, a request still in flight with the old id finishes
// without keeping it, and another need keeps its own.
func TestCreateContractRequestIdEndedWithItsNeed(t *testing.T) {
	client, oob := newPendingContractClient(t, nil)
	manager := client.ContractManager()
	key := ContractKey{Destination: DestinationId(NewId())}
	manager.CreateContract(key, 0, 1024)
	ended := contractRequestIdOf(t, oob, 0)
	manager.CreateContract(key, 1, 1024)
	other := contractRequestIdOf(t, oob, 1)
	oob.complete(1, errContractRequestIdTestLostAnswer)

	// the need's wait reached its deadline while its request was in flight,
	// and that request then ended with no answer
	manager.endCreateContractNeed(key, 0)
	oob.complete(0, errContractRequestIdTestLostAnswer)

	manager.CreateContract(key, 0, 1024)
	if next := contractRequestIdOf(t, oob, 2); bytes.Equal(next, ended) {
		t.Fatal("a request for a need whose operation ended carried the ended id")
	}
	manager.CreateContract(key, 1, 1024)
	if retry := contractRequestIdOf(t, oob, 3); !bytes.Equal(retry, other) {
		t.Fatal("ending one need's operation dropped another need's id")
	}
	// a completed round trip clears the process-wide failure streak
	oob.completeFrames(2, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
	oob.completeFrames(3, []*protocol.Frame{contractRequestIdContractFrame(t, client, key)}, nil)
}

// Answers each contract request at once as a lost answer: the request may
// have run, and its answer never arrives. Records each request's id. Other
// control is answered empty. Takes the input frames.
type lostContractCreates struct {
	stateLock  sync.Mutex
	requestIds [][]byte
}

func (self *lostContractCreates) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	var request *protocol.CreateContract
	for _, frame := range frames {
		message, err := FromFrame(frame)
		MessagePoolReturn(frame.MessageBytes)
		if err == nil {
			if create, ok := message.(*protocol.CreateContract); ok {
				request = create
			}
		}
	}
	if request == nil {
		callback(nil, nil)
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requestIds = append(self.requestIds, request.RequestId)
	}()
	go callback(nil, errContractRequestIdTestLostAnswer)
}

// A real send sequence's contract wait is one operation for its need. Every
// answer is lost, so the wait retries under one id until its deadline, then
// reports its message failed, and the operation ends with its id: the next
// message's wait for the same need is a new operation, with a new id, and no
// request after the deadline carries the old one. The wait's deadline (10 s)
// is shorter than the id's own bound (CreateContractRequestIdTimeout, 30 s),
// so only the wait's end can retire the id. Virtual time runs the retries.
func TestSendSequenceContractRequestIdEndsAtItsDeadline(t *testing.T) {
	GetMessagePoolAggregateStats()
	// the lost answers start a process-wide failure streak; clear it after
	defer noteBackendSuccess()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		oob := &lostContractCreates{}
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.ControlPingTimeout = 0
		// virtual time starts before production's historical activation date
		settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
		settings.SendBufferSettings.CreateContractTimeout = 10 * time.Second
		// the process-wide gate would skip the retries the lost answers trip it for
		settings.SendBufferSettings.backendDegradedForTest = func() bool { return false }
		destination := NewId()
		client := NewClient(ctx, NewId(), oob, settings)
		route := make(chan []byte, 16)
		client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})
		defer func() {
			cancel()
			client.Cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
			for {
				select {
				case packet := <-route:
					MessagePoolReturn(packet)
				default:
					return
				}
			}
		}()
		requestIds := func() [][]byte {
			oob.stateLock.Lock()
			defer oob.stateLock.Unlock()
			return append([][]byte{}, oob.requestIds...)
		}
		send := func(content string) chan error {
			frame, err := ToFrame(&protocol.SimpleMessage{Content: content}, DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			acked := make(chan error, 1)
			if !client.SendWithTimeout(frame, destination, func(err error) { acked <- err }, -1) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("the sequence did not admit the message")
			}
			return acked
		}

		if err := <-send("first"); err == nil {
			t.Fatal("a message was acknowledged without a contract")
		}
		failed := requestIds()
		if len(failed) < 2 {
			t.Fatalf("the failed wait sent %d requests, want its retries too", len(failed))
		}
		for index, requestId := range failed {
			if len(requestId) != 16 || !bytes.Equal(requestId, failed[0]) {
				t.Fatalf("request %d of one failed wait carried another id", index)
			}
		}

		// The sequence reports the failure before it closes, and a message sent
		// before then joins it and fails with it, with no wait of its own.
		synctest.Wait()
		send("second")
		synctest.Wait()
		after := requestIds()[len(failed):]
		if len(after) == 0 {
			t.Fatal("the next message's wait sent no request")
		}
		for index, requestId := range after {
			if len(requestId) != 16 || bytes.Equal(requestId, failed[0]) {
				t.Fatalf("request %d after the failed wait's deadline carried its id", index)
			}
		}
	})
}

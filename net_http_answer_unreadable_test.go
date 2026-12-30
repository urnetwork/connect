package connect

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

type answerUnreadableTestResult struct {
	Id    *Id  `json:"id"`
	Count int  `json:"count"`
	Ready bool `json:"ready"`
}

// One answer's end: what the call returned, and what its callback was handed.
type answerUnreadableTestEnd struct {
	result         *answerUnreadableTestResult
	err            error
	callbackResult *answerUnreadableTestResult
	callbackErr    error
	callbackCount  int
}

// The end of a call that is answered with body, by each way to make one.
func answerUnreadableTestEnds(t *testing.T, body string) map[string]*answerUnreadableTestEnd {
	const requestUrl = "https://api.example/synthetic"
	ends := map[string]*answerUnreadableTestEnd{}
	call := func(name string, run func(callback ApiCallback[*answerUnreadableTestResult]) (*answerUnreadableTestResult, error)) {
		end := &answerUnreadableTestEnd{}
		end.result, end.err = run(NewApiCallback(func(result *answerUnreadableTestResult, err error) {
			end.callbackResult = result
			end.callbackErr = err
			end.callbackCount += 1
		}))
		ends[name] = end
	}
	call("get", func(callback ApiCallback[*answerUnreadableTestResult]) (*answerUnreadableTestResult, error) {
		return HttpGetWithRawFunction(t.Context(), func(ctx context.Context, requestUrl string, byJwt string) ([]byte, error) {
			return []byte(body), nil
		}, requestUrl, "", &answerUnreadableTestResult{}, callback)
	})
	call("post", func(callback ApiCallback[*answerUnreadableTestResult]) (*answerUnreadableTestResult, error) {
		return HttpPostWithRawFunction(t.Context(), func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
			return []byte(body), nil
		}, requestUrl, map[string]any{}, "", &answerUnreadableTestResult{}, callback)
	})
	call("stream", func(callback ApiCallback[*answerUnreadableTestResult]) (*answerUnreadableTestResult, error) {
		return HttpPostWithStreamFunction(t.Context(), func(ctx context.Context, requestUrl string, requestBody io.Reader, byJwt string) ([]byte, error) {
			return []byte(body), nil
		}, requestUrl, strings.NewReader("synthetic"), "", &answerUnreadableTestResult{}, callback)
	})
	return ends
}

// An answer whose json does not decode ends its call with an
// HttpAnswerUnreadableError and no result, whether Go's decoder or a type's
// own refused it, as an id's does, and keeps the decoder's words.
func TestHttpAnswerThatDoesNotDecodeIsUnreadable(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "an id of another length", body: `{"id":"synthetic"}`},
		{name: "an id that is not hex", body: `{"id":"zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz"}`},
		{name: "a field of another type", body: `{"count":"synthetic"}`},
		{name: "a value of another shape", body: `["synthetic"]`},
	}
	for _, c := range cases {
		decoded := &answerUnreadableTestResult{}
		decoderErr := json.Unmarshal([]byte(c.body), &decoded)
		if decoderErr == nil {
			t.Fatalf("%s: decodes", c.name)
		}
		for way, end := range answerUnreadableTestEnds(t, c.body) {
			var unreadable *HttpAnswerUnreadableError
			if !errors.As(end.err, &unreadable) {
				t.Errorf("%s, %s: the call ended with %T %v, want an unreadable answer", c.name, way, end.err, end.err)
				continue
			}
			if end.err.Error() != decoderErr.Error() {
				t.Errorf("%s, %s: the error reads %q, want the decoder's %q", c.name, way, end.err, decoderErr)
			}
			if end.result != nil || end.callbackResult != nil || end.callbackErr != end.err || end.callbackCount != 1 {
				t.Errorf("%s, %s: returned %v, and the callback ran %d times with %v, %v", c.name, way, end.result, end.callbackCount, end.callbackResult, end.callbackErr)
			}
		}
	}

	// the decoder's typed error is still found through it
	var typeError *json.UnmarshalTypeError
	if err := answerUnreadableTestEnds(t, `{"count":"synthetic"}`)["post"].err; !errors.As(err, &typeError) || typeError.Field != "count" {
		t.Errorf("the decoder's own error is lost: %v", err)
	}
}

// A body that is not json keeps the decoder's error as it is, and an answer
// that decodes has none.
func TestHttpAnswerThatIsNotJsonIsNotUnreadable(t *testing.T) {
	for _, body := range []string{`<html>synthetic</html>`, `{"count":`, ``} {
		for way, end := range answerUnreadableTestEnds(t, body) {
			var unreadable *HttpAnswerUnreadableError
			if _, ok := end.err.(*json.SyntaxError); !ok || errors.As(end.err, &unreadable) {
				t.Errorf("%q, %s: the call ended with %T %v, want the decoder's syntax error", body, way, end.err, end.err)
			}
		}
	}
	for way, end := range answerUnreadableTestEnds(t, `{"id":"01234567-89ab-cdef-0123-456789abcdef","count":7,"ready":true}`) {
		if end.err != nil || end.result == nil || end.result.Count != 7 || end.result.Id == nil || end.callbackErr != nil {
			t.Errorf("%s: a good answer ended with %+v, %v", way, end.result, end.err)
		}
	}
}

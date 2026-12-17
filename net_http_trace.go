package connect

import (
	"context"
	"net/http/httptrace"
)

// net_http_trace.go -- a request's client trace ends at the request.
//
// A client trace (httptrace) is a value of its request's context, and the
// request's dial runs under that context. A request the dial makes on the way,
// a name lookup over DoH, would run under the same trace, and its connection
// and its headers would read as those of the request that waits for the dial:
// the api race read such a lookup as a dialer that had connected, so alt
// whodis was not started on a network where only it works and DoH answers, a
// preferred route's dial lost the bound that leaves the others their share, and
// the hedge that opens them never ran (2026-12-03). So a request made to serve
// another is made under untracedContext.

// The context without the client trace it carries, if any: its other values,
// its deadline and its cancel are ctx's. A trace set under it traces as usual.
func untracedContext(ctx context.Context) context.Context {
	if httptrace.ContextClientTrace(ctx) == nil {
		return ctx
	}
	return &clientTraceFilterContext{Context: ctx}
}

// Hides the client trace of its parent, by the trace's type, since its key is
// httptrace's own.
type clientTraceFilterContext struct {
	context.Context
}

func (self *clientTraceFilterContext) Value(key any) any {
	value := self.Context.Value(key)
	if _, ok := value.(*httptrace.ClientTrace); ok {
		return nil
	}
	return value
}

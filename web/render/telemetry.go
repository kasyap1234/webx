package render

import (
	"fmt"
	"strings"
	"sync"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const maxConsoleLines = 200 // bound: chatty pages shouldn't OOM a job

// telemetry records Network/Console events for one render. Events arrive on
// rod's event goroutine while the render proceeds, so results are copied out
// under the lock by finish — never shared with the Result mid-render.
type telemetry struct {
	mu      sync.Mutex
	pending map[proto.NetworkRequestID]*NetRequest
	done    []NetRequest
	console []string
}

// startTelemetry wires listeners when the request wants them, else returns
// nil (finish is nil-safe). go-rod's EachEvent returns the drain loop itself:
// it must run in a goroutine or undelivered events backpressure the page's
// CDP stream and hang navigation. The loop ends with the page's context,
// i.e. when the render finishes or its deadline fires.
func startTelemetry(page *rod.Page, req Request) *telemetry {
	if !req.NetworkCapture && !req.ConsoleCapture {
		return nil
	}
	t := &telemetry{pending: map[proto.NetworkRequestID]*NetRequest{}}
	var handlers []any
	if req.NetworkCapture {
		handlers = append(handlers, t.onRequest, t.onResponse)
	}
	if req.ConsoleCapture {
		handlers = append(handlers, t.onConsole)
	}
	go page.EachEvent(handlers...)()
	return t
}

func (t *telemetry) onRequest(e *proto.NetworkRequestWillBeSent) {
	t.mu.Lock()
	t.pending[e.RequestID] = &NetRequest{
		Method: e.Request.Method, URL: e.Request.URL, ResourceType: string(e.Type),
	}
	t.mu.Unlock()
}

func (t *telemetry) onResponse(e *proto.NetworkResponseReceived) {
	t.mu.Lock()
	if r, ok := t.pending[e.RequestID]; ok {
		r.Status = e.Response.Status
		r.MimeType = e.Response.MIMEType
		t.done = append(t.done, *r)
		delete(t.pending, e.RequestID)
	}
	t.mu.Unlock()
}

func (t *telemetry) onConsole(e *proto.RuntimeConsoleAPICalled) {
	line := formatConsole(e)
	if line == "" {
		return
	}
	t.mu.Lock()
	if len(t.console) < maxConsoleLines {
		t.console = append(t.console, line)
	}
	t.mu.Unlock()
}

func formatConsole(e *proto.RuntimeConsoleAPICalled) string {
	var b strings.Builder
	for _, a := range e.Args {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(fmt.Sprint(a.Value.Val()))
	}
	if b.Len() == 0 {
		return ""
	}
	return string(e.Type) + " " + b.String()
}

// finish copies what was captured into res.
func (t *telemetry) finish(res *Result) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	res.NetworkRequests = append([]NetRequest(nil), t.done...)
	res.Console = append([]string(nil), t.console...)
}

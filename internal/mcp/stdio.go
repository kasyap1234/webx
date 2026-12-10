package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
)

// Serve runs a server built from o over stdio.
func Serve(ctx context.Context, o Options, r io.Reader, w io.Writer) error {
	return New(o).Serve(ctx, r, w)
}

// Serve reads newline-delimited JSON-RPC from r and writes responses to w
// until EOF. Each request runs in its own goroutine so a slow crawl never
// blocks a ping or a cancellation; writes are serialized by a mutex so
// messages never interleave. In-flight requests finish before Serve returns
// (piped one-shot use depends on it), unless ctx is cancelled.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
	out := &lineWriter{enc: json.NewEncoder(w)}
	ss := newSession(handshakeFallback, false)
	notify := func(method string, params any) {
		out.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '{' { // batch or garbage: not cancellable, handled off-loop
			raw := bytes.Clone(line)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if resp := s.handleRaw(ctx, raw, ss, notify); resp != nil {
					out.write(resp)
				}
			}()
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			out.write(errResp(nil, codeParse, "parse error", nil))
			continue
		}
		if req.ID == nil {
			ss.notification(&req) // inline: cancels must land before later reads
			continue
		}
		if req.Method == "initialize" { // cheap and order-sensitive: negotiate before reading on
			out.write(s.handle(ctx, &req, ss, notify))
			continue
		}
		// Register inline too, so a cancel arriving right behind the request
		// always finds it.
		rctx, inf, done, ok := ss.begin(ctx, req.ID)
		if !ok {
			out.write(errResp(req.ID, codeInvalidRequest, "duplicate in-flight request id", nil))
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer done()
			resp := s.handle(rctx, &req, ss, notify)
			if resp != nil && !inf.cancelled.Load() { // spec: no response to a cancelled request
				out.write(resp)
			}
		}()
	}
	return sc.Err()
}

// lineWriter serializes JSON messages onto one stream.
type lineWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (l *lineWriter) write(v any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.enc.Encode(v)
}

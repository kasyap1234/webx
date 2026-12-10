package serve

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Regression: a failed listen must stop the workers instead of leaving Run
// waiting on them until the drain deadline.
func TestRunListenFailureStopsWorkers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	st := mustStore(t)
	done := make(chan error, 1)
	go func() { done <- New(st, Options{}).Run(context.Background(), ln.Addr().String(), 1) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run should report the listen error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run hung after listen failure")
	}
}

// Regression: an open SSE stream must not hold shutdown for the full HTTP
// grace — the request context is cancelled when shutdown begins.
func TestRunShutdownEndsSSE(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	st := mustStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- New(st, Options{}).Run(ctx, addr, 0) }() // 0 workers: the job stays queued
	var resp *http.Response
	for i := 0; i < 50; i++ {
		resp, err = http.Post("http://"+addr+"/crawl", "application/json", strings.NewReader(`{"url":"`+publicSeed+`"}`))
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	var sub struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sub)
	resp.Body.Close()
	ev, err := http.Get("http://" + addr + "/crawl/" + sub.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Body.Close()
	go func() { _, _ = io.Copy(io.Discard, ev.Body) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run waited on the SSE stream")
	}
}

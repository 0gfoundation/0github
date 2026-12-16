package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// Issue #53: when the gateway is told to stop, it waits for the request
// in flight and for maintenance to stop before it returns (and the
// backend is closed).
func TestServeWaitsForInFlight(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var handled, bgDone atomic.Bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		handled.Store(true)
		w.Write([]byte("done"))
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, srv, ln, func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond) // a pass finishing
			bgDone.Store(true)
		}, 5*time.Second)
	}()
	got := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	cancel()
	select {
	case err := <-served:
		t.Fatalf("serve returned with a request in flight: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if !handled.Load() || !bgDone.Load() {
		t.Fatalf("returned before the request (%v) or maintenance (%v) finished", handled.Load(), bgDone.Load())
	}
	if b := <-got; b != "done" {
		t.Fatalf("the request in flight got %q", b)
	}
}

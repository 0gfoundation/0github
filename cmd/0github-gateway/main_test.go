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

// Issue #53, follow-up: when the listener fails, requests in flight are
// drained all the same; and maintenance that will not stop is not waited
// for past the deadline.
func TestServeDrainsOnListenerFailure(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var handled atomic.Bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		handled.Store(true)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- serve(context.Background(), srv, ln, func(context.Context) {}, 5*time.Second) }()
	go http.Get("http://" + ln.Addr().String())
	<-started
	ln.Close() // the listener fails
	select {
	case <-served:
		t.Fatal("serve returned with a request in flight")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-served
	if !handled.Load() {
		t.Fatal("returned before the request finished")
	}

	// Maintenance stuck (a lock, a git process): serve returns at the
	// deadline.
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	stuck := make(chan struct{})
	defer close(stuck)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, &http.Server{Handler: http.NotFoundHandler()}, ln2, func(context.Context) { <-stuck }, 300*time.Millisecond)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve waited for stuck maintenance past its deadline")
	}
}

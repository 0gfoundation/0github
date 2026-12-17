package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

type shutdownScans struct {
	store.Streams
	maintenance, reseal func(context.Context) error
}

func (s shutdownScans) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	switch {
	case string(prefix) == "org/":
		return nil, s.maintenance(ctx)
	case s.reseal != nil && strings.HasPrefix(string(prefix), "r/"):
		return nil, s.reseal(ctx)
	}
	return s.Streams.Scan(ctx, id, prefix)
}

// Issue #53: when the gateway is told to stop, it waits for the request
// in flight and for maintenance to stop before it returns (and the
// backend is closed).
func TestServeWaitsForInFlight(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	maintStarted := make(chan struct{})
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
	defer cancel()
	served := make(chan error, 1)
	s := &gateway.Server{Streams: shutdownScans{maintenance: func(ctx context.Context) error {
		close(maintStarted)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // a pass finishing
		bgDone.Store(true)
		return ctx.Err()
	}}}
	go func() { served <- serve(ctx, srv, ln, s, time.Hour, 2, 5*time.Second) }()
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
	<-maintStarted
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
	go func() { served <- serve(context.Background(), srv, ln, &gateway.Server{}, 0, 0, 5*time.Second) }()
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
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stuckStarted := make(chan struct{})
	stuck := make(chan struct{})
	defer close(stuck)
	done := make(chan error, 1)
	s := &gateway.Server{Streams: shutdownScans{maintenance: func(ctx context.Context) error {
		close(stuckStarted)
		<-stuck
		return ctx.Err()
	}}}
	go func() {
		done <- serve(ctx, &http.Server{Handler: http.NotFoundHandler()}, ln2, s, time.Hour, 2, 300*time.Millisecond)
	}()
	<-stuckStarted
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve waited for stuck maintenance past its deadline")
	}
}

func TestServeCancelsRequestReSealWhileMaintenanceIsStuck(t *testing.T) {
	for _, stopBy := range []string{"signal", "listener failure"} {
		t.Run(stopBy, func(t *testing.T) {
			ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
			defer end()
			kv, err := local.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			reg := org.Registry{Streams: kv, ID: store.StreamID{1}}
			rec := org.Record{Name: "alice", Account: "acct-alice", Stream: store.StreamID{2}}
			owner := org.MemberRec{User: crypto.PubkeyToAddress(key.PublicKey).Hex()}
			if err := reg.Create(ctx, rec, owner); err != nil {
				t.Fatal(err)
			}
			maintStarted, releaseMaint := make(chan struct{}), make(chan struct{})
			resealStarted, resealCanceled, releaseReseal := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblockMaint := sync.OnceFunc(func() { close(releaseMaint) })
			unblockReseal := sync.OnceFunc(func() { close(releaseReseal) })
			s := &gateway.Server{Registry: reg.ID, Key: key, CacheDir: t.TempDir(), Streams: shutdownScans{
				Streams: kv,
				maintenance: func(ctx context.Context) error {
					close(maintStarted)
					<-releaseMaint // the storage call ignores cancellation
					return ctx.Err()
				},
				reseal: func(ctx context.Context) error {
					close(resealStarted)
					select {
					case <-ctx.Done():
						close(resealCanceled)
						<-releaseReseal
						return ctx.Err()
					case <-releaseReseal:
						return errors.New("test released the re-seal before cancellation")
					}
				},
			}}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			serveCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			var serveErr error
			go func() {
				defer close(done)
				serveErr = serve(serveCtx, &http.Server{Handler: s.Handler()}, ln, s, time.Hour, 2, 5*time.Second)
			}()
			defer func() {
				cancel()
				unblockMaint()
				unblockReseal()
				<-done
			}()
			c, err := gateway.NewClient("http://"+ln.Addr().String(), key, "alice/app", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Create(ctx, org.Private); err != nil {
				t.Fatal(err)
			}
			const member = "0x0000000000000000000000000000000000000002"
			if err := c.SetOrgMember(ctx, "alice", member, "member"); err != nil {
				t.Fatal(err)
			}
			if err := c.SetOrgMember(ctx, "alice", member, "none"); err != nil {
				t.Fatal(err)
			}
			if err := c.Protect(ctx, "refs/heads/main", true); err != nil {
				t.Fatal(err)
			}
			wait := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("waiting for %s: %v", what, ctx.Err())
				}
			}
			wait(maintStarted, "maintenance to block")
			wait(resealStarted, "the request's re-seal to block")
			if stopBy == "signal" {
				cancel()
			} else if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-resealCanceled:
			case <-done:
				t.Fatalf("serve exited before canceling the re-seal: %v", serveErr)
			case <-ctx.Done():
				t.Fatal("maintenance blocked cancellation of the re-seal")
			}
			unblockMaint()
			select {
			case <-done:
				t.Fatalf("serve exited before the re-seal finished: %v", serveErr)
			case <-time.After(100 * time.Millisecond):
			}
			unblockReseal()
			wait(done, "serve to finish")
			if stopBy == "signal" {
				if serveErr != nil {
					t.Fatal(serveErr)
				}
			} else if !errors.Is(serveErr, net.ErrClosed) {
				t.Fatalf("want the listener failure, got %v", serveErr)
			}
		})
	}
}

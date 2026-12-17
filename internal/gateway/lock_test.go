package gateway

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// preparedLocks counts the preparation locks s keeps.
func preparedLocks(s *Server) int {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	n := 0
	for k := range s.locks {
		if strings.HasPrefix(k, "prepared:") {
			n++
		}
	}
	return n
}

// Issue #103: preparations made, downloaded and expired leave no locks
// behind.
func TestPreparedLocksReclaimed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 1)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		r.pushes(r.alice, 1)
		pr, err := r.alice.Repack(ctx, false)
		if err != nil || pr.Prepared == nil || seen[pr.Prepared.ID] {
			t.Fatalf("prepare %d: %+v %v", i, pr, err)
		}
		seen[pr.Prepared.ID] = true
		var b bytes.Buffer
		if err := r.alice.do(ctx, "GET", r.alice.repoPath("/repack/"+pr.Prepared.ID), nil, "", false, nil, &b); err != nil {
			t.Fatal(err)
		}
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	later := time.Now().Add(preparedTTL + time.Hour)
	r.gw.Now = func() time.Time { return later }
	r.gw.sweepPrepared(ctx)
	for id := range seen {
		if _, err := os.Stat(r.gw.preparedPath(tg, id)); !os.IsNotExist(err) {
			t.Fatalf("preparation %s kept: %v", id, err)
		}
	}
	if n := preparedLocks(r.gw); n != 0 {
		t.Fatalf("%d preparation locks kept after they expired", n)
	}
}

// Issue #103: callers for one key exclude one another, a waiter already
// queued included, while the table keeps no idle key.
func TestLockExcludesQueuedWaiter(t *testing.T) {
	s := &Server{}
	refs := func() int {
		s.locksMu.Lock()
		defer s.locksMu.Unlock()
		if l := s.locks["k"]; l != nil {
			return l.refs
		}
		return 0
	}
	waitRefs := func(n int) {
		for deadline := time.Now().Add(5 * time.Second); refs() != n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d callers of the lock, want %d", refs(), n)
			}
		}
	}
	var holding atomic.Int32
	enter := func() {
		if holding.Add(1) != 1 {
			t.Error("two callers hold one key's lock")
		}
	}
	leave := func() { holding.Add(-1) }

	unlock := s.lock("k")
	enter()
	waiterIn, waiterGo, waiterDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { // queued while the lock is held
		u := s.lock("k")
		enter()
		close(waiterIn)
		<-waiterGo
		leave()
		u()
		close(waiterDone)
	}()
	waitRefs(2)
	leave()
	unlock() // the waiter gets the lock; the entry must stay
	<-waiterIn
	lateIn := make(chan struct{})
	go func() { // a new caller, while the waiter holds it
		u := s.lock("k")
		enter()
		close(lateIn)
		leave()
		u()
	}()
	waitRefs(2)
	select {
	case <-lateIn:
		t.Fatal("a new caller got the lock its queued waiter holds")
	case <-time.After(20 * time.Millisecond):
	}
	close(waiterGo)
	<-waiterDone
	<-lateIn
	waitRefs(0)

	// Many callers on a few keys: still exclusive, and nothing kept.
	var wg sync.WaitGroup
	counts := make([]int, 4)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k := i % len(counts)
			for j := 0; j < 100; j++ {
				u := s.lock(string(rune('a' + k)))
				counts[k]++ // the race detector flags a lapse
				u()
			}
		}(i)
	}
	wg.Wait()
	for k, n := range counts {
		if n != 16*100 {
			t.Fatalf("key %d counted %d", k, n)
		}
	}
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	if len(s.locks) != 0 {
		t.Fatalf("idle locks kept: %d", len(s.locks))
	}
}

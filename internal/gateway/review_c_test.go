package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Review of #87: a re-seal asked for under a newer epoch while one is
// running here is not dropped: the running one runs again when done, and
// the repository ends under the newest epoch with no further write.
func TestRewriteAskedAgainWhileRunning(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	paused, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	capped := &capStreams{Streams: r.s}
	capped.after = func() {
		if once.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	}
	r.gw.Streams, r.gw.rewriteKeys, r.gw.noBackground = capped, 8, false
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	r.gw.rewriteLater(tg)
	<-paused // the first rewrite has committed one batch under epoch 2
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "member")
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
	tg3, _ := r.gw.resolve(ctx, "alice", "app")
	if tg3.epoch == tg.epoch {
		t.Fatal("no newer epoch")
	}
	r.gw.rewriteLater(tg3) // a write under the newer epoch asks again
	close(release)
	r.gw.WaitBackground()
	r.gw.Streams = r.s
	if got, _ := r.gw.resolve(ctx, "alice", "app"); got.rr.Epoch != tg3.epoch {
		t.Fatalf("record at epoch %d, organization at %d", got.rr.Epoch, tg3.epoch)
	}
	if e := epochs(t, r); len(e) != 1 || e[tg3.epoch] == 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// Review of #87: maintenance re-seals the private repositories of an
// organization that gave no maintenance key, too.
func TestMaintenanceReSealsWithoutKey(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	if err := r.gw.Maintain(ctx, 2); err != nil {
		t.Fatal(err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if tg.rr.Epoch != tg.epoch {
		t.Fatalf("record at epoch %d, organization at %d", tg.rr.Epoch, tg.epoch)
	}
	if e := epochs(t, r); len(e) != 1 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// stuckScans blocks scans of the repository's values until ctx ends.
type stuckScans struct {
	store.Streams
	started chan struct{}
	once    atomic.Bool
}

func (s *stuckScans) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if string(prefix[:2]) == "r/" {
		if s.once.CompareAndSwap(false, true) {
			close(s.started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Streams.Scan(ctx, id, prefix)
}

// Review of #53: stopping ends the re-seals requests started and waits
// for them; none starts after.
func TestStopBackgroundEndsReSeals(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	removedFromBigRepo(t, r)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	stuck := &stuckScans{Streams: r.s, started: make(chan struct{})}
	r.gw.Streams, r.gw.noBackground = stuck, false
	r.gw.rewriteLater(tg)
	<-stuck.started
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.gw.StopBackground(sctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	r.gw.Streams = r.s
	r.gw.rewriteLater(tg)
	done := make(chan struct{})
	go func() { r.gw.WaitBackground(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a re-seal started after the stop")
	}
	if e := epochs(t, r); e[1] == 0 {
		t.Fatalf("a re-seal ran after the stop: %v", e)
	}
}

// pausedDeletes holds each Delete, once started, until release closes:
// a delete in flight at the storage layer.
type pausedDeletes struct {
	store.Blobs
	started chan string
	release chan struct{}
}

func (p *pausedDeletes) Delete(ctx context.Context, id string) error {
	p.started <- id
	<-p.release
	return p.Blobs.Delete(ctx, id)
}

type pausedAgent struct {
	Agent
	p *pausedDeletes
}

func (a pausedAgent) Delete(ctx context.Context, id string) error { return a.p.Delete(ctx, id) }

// orphanPack stores a pack of a new commit with alice's key and records it
// as an orphan old enough to delete: its commit, pack and id.
func orphanPack(t *testing.T, r *rig) (string, *helper.PackFile, string) {
	t.Helper()
	ctx := context.Background()
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	id, _ := r.s.As(r.aliceS).Put(ctx, p.Path)
	rec := mustOrg(t, r, "alice")
	if err := r.s.Update(ctx, func(tx store.MultiTx) error { return org.Orphan(tx, *rec, id, 0) }); err != nil {
		t.Fatal(err)
	}
	return c1, p, id
}

// Review of #15: a delete that started on a fresh claim, and is still
// running when the grace period has passed, holds off a push of the same
// content: the push is refused, not published and then deleted. Once the
// cleanup has forgotten the pack, the push lands and the pack reads.
func TestDeleteInFlightHoldsOffPush(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(map[bool]string{false: "maintenance", true: "admin"}[admin], func(t *testing.T) {
			r := newRig(t)
			ctx := context.Background()
			r.gw.Grace = 10 * time.Second
			r.alice.Create(ctx, "public")
			c1, p, id := orphanPack(t, r)
			tg, _ := r.gw.resolve(ctx, "alice", "app")
			paused := &pausedDeletes{started: make(chan string, 1), release: make(chan struct{})}
			done := make(chan error, 1)
			if admin {
				paused.Blobs = r.alice.Uploads
				r.alice.Uploads = paused
				go func() { _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); done <- err }()
			} else {
				r.maintenance()
				if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
					t.Fatal(err)
				}
				agent, _, _ := r.gw.agent(ctx, mustOrg(t, r, "alice"))
				paused.Blobs = agent
				go func() { _, err := r.gw.sweep(ctx, tg, pausedAgent{agent, paused}); done <- err }()
			}
			if got := <-paused.started; got != id {
				t.Fatalf("deleting %s", got)
			}
			later := time.Now().Add(15 * time.Second)
			r.gw.Now = func() time.Time { return later }
			wantRefused(t, r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}), "being cleaned up")
			close(paused.release)
			if err := <-done; err != nil {
				t.Fatalf("cleanup: %v", err)
			}
			if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
				t.Fatalf("push after the cleanup: %s", got)
			}
			var b bytes.Buffer
			if err := r.alice.GetPack(ctx, id, &b); err != nil {
				t.Fatalf("the published pack: %v", err)
			}
		})
	}
}

// Review of #51: a cleanup whose delete failed leaves the pack claimed; a
// retry at once does not answer as clean: it reports the pack pending.
func TestCleanupRetryReportsPending(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.gw.Grace = 10 * time.Second
	r.alice.Create(ctx, "public")
	_, _, id := orphanPack(t, r)
	up := r.alice.Uploads
	r.alice.Uploads = failingDeletes{up}
	_, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "stays claimed") {
		t.Fatalf("first cleanup: %v", err)
	}
	r.alice.Uploads = up
	_, err = r.alice.AdminRepack(ctx, false, true, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "claimed by an earlier cleanup") {
		t.Fatalf("a retry at once: %v", err)
	}
	later := time.Now().Add(time.Minute)
	r.gw.Now = func() time.Time { return later }
	if _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); err != nil {
		t.Fatalf("a retry after the grace period: %v", err)
	}
	if up, _ := r.s.Uploaders(ctx, id); len(up) != 0 {
		t.Fatal("the pack is still stored")
	}
}

type failingDeletes struct{ store.Blobs }

func (failingDeletes) Delete(context.Context, string) error { return errors.New("relayer down") }

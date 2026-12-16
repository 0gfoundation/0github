package gateway

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/store"
)

// failingOrphanScans fails the scans of organizations' orphan records:
// listing what is due for deletion fails, nothing else.
type failingOrphanScans struct{ store.Streams }

func (f failingOrphanScans) Scan(ctx context.Context, s store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if string(prefix) == "orphan/" {
		return nil, errors.New("scan failed")
	}
	return f.Streams.Scan(ctx, s, prefix)
}

// Issue #51: an admin repack that commits, and then fails to list what is
// due, is answered as committed (with the cleanup's error beside it), not
// as failed; the client returns the result and a CleanupError.
func TestCommittedRepackReportsCleanupApart(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id, _ := stagePrepared(t, r)
	r.gw.Streams = failingOrphanScans{r.s}
	resp, err := commitPrepared(r, id, true)
	if err != nil {
		t.Fatalf("a committed repack answered as failed: %v", err)
	}
	if resp.Pack == nil || resp.Pack.ID != id || !strings.Contains(resp.CleanupError, "scan failed") {
		t.Fatalf("response: %+v", resp)
	}
	wantPacks(t, r, id)

	// Through the client: the result, and the cleanup's error.
	r.gw.Streams = r.s
	r.pushes(r.alice, 1)
	r.gw.Streams = failingOrphanScans{r.s}
	res, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
	var ce *CleanupError
	if !errors.As(err, &ce) || res == nil || res.Pack == nil {
		t.Fatalf("AdminRepack: %+v %v", res, err)
	}
	if !strings.Contains(err.Error(), "the repack is done") {
		t.Fatalf("error: %v", err)
	}
	wantPacks(t, r, res.Pack.ID)
}

// Issue #52: a prepared pack no admin commits is deleted after a day by
// maintenance, its pack id recorded as an orphan (the admin may have
// stored it); a newer preparation leaves an older one usable, and one made
// again gets its full time anew.
func TestPreparedPacksExpire(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 2)
	first, err := r.alice.Repack(ctx, false)
	if err != nil || first.Prepared == nil {
		t.Fatalf("prepare: %+v %v", first, err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	dir := filepath.Dir(r.gw.preparedPath(tg, first.Prepared.ID))
	r.pushes(r.alice, 1)
	second, _ := r.alice.Repack(ctx, false)
	if second.Prepared == nil || second.Prepared.ID == first.Prepared.ID {
		t.Fatalf("second preparation: %+v", second)
	}
	if ids, _ := os.ReadDir(dir); len(ids) != 2 {
		t.Fatalf("prepared after a newer preparation: %v", ids)
	}
	r.gw.sweepPrepared(ctx)
	if ids, _ := os.ReadDir(dir); len(ids) != 2 {
		t.Fatal("fresh preparations were swept")
	}
	later := time.Now().Add(preparedTTL + time.Hour)
	r.gw.Now = func() time.Time { return later }
	if err := r.gw.Maintain(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("abandoned preparations were kept: %v", err)
	}
	o, _ := org.Orphans(ctx, r.s, *mustOrg(t, r, "alice"))
	if o[first.Prepared.ID] == 0 || o[second.Prepared.ID] == 0 {
		t.Fatalf("expired preparations not recorded as orphans: %v", o)
	}
}

// Issue #52: preparing the same repack again, after its first preparation
// aged, gives it a full day from then.
func TestPreparedRetryRenewed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 2)
	first, err := r.alice.Repack(ctx, false)
	if err != nil || first.Prepared == nil {
		t.Fatalf("prepare: %+v %v", first, err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	dir := r.gw.preparedPath(tg, first.Prepared.ID)
	old := time.Now().Add(-preparedTTL - time.Hour) // the first preparation aged
	os.Chtimes(dir, old, old)
	again, err := r.alice.Repack(ctx, false)
	if err != nil || again.Prepared == nil || again.Prepared.ID != first.Prepared.ID {
		t.Fatalf("prepared again: %+v %v", again, err)
	}
	r.gw.sweepPrepared(ctx)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a preparation made again expired at once: %v", err)
	}
}

// Issue #52: an older preparation still commits after a newer one was
// made, while the packs it merged are live.
func TestOlderPreparationStillCommits(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id, _ := stagePrepared(t, r)
	r.pushes(r.alice, 1)
	if pr, err := r.alice.Repack(ctx, false); err != nil || pr.Prepared == nil {
		t.Fatalf("a newer preparation: %+v %v", pr, err)
	}
	if _, err := commitPrepared(r, id, true); err != nil {
		t.Fatalf("the older preparation: %v", err)
	}
}

// countingAgent counts its closes.
type countingAgent struct {
	Agent
	closed *atomic.Int32
}

func (a countingAgent) Close() error { a.closed.Add(1); return nil }

// Issue #54: every agent made from a key (a maintenance pass, a repack)
// is closed when done with.
func TestAgentsClosed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.alice.Create(ctx, "public")
	var made, closed atomic.Int32
	as := r.gw.As
	r.gw.As = func(k *ecdsa.PrivateKey) (Agent, error) {
		a, err := as(k)
		made.Add(1)
		return countingAgent{a, &closed}, err
	}
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	r.pushes(r.alice, 3)
	for range 2 {
		if err := r.gw.Maintain(ctx, 2); err != nil {
			t.Fatal(err)
		}
	}
	if made.Load() < 3 || closed.Load() != made.Load() {
		t.Fatalf("agents made %d, closed %d", made.Load(), closed.Load())
	}
}

// failGrantOnce is an agent whose first GrantWriter fails, as a set-up
// cut short after making its stream; it counts the streams it makes.
type failGrantOnce struct {
	Agent
	failed *atomic.Bool
	made   *atomic.Int32
}

func (a failGrantOnce) CreateStream(ctx context.Context, name string) (store.StreamID, error) {
	id, err := a.Agent.CreateStream(ctx, name)
	if err == nil {
		a.made.Add(1)
	}
	return id, err
}

func (a failGrantOnce) GrantWriter(ctx context.Context, s store.StreamID, p string) error {
	if a.failed.CompareAndSwap(false, true) {
		return errors.New("grant failed")
	}
	return a.Agent.GrantWriter(ctx, s, p)
}

// Issue #56: a set-up that made its stream and then failed is finished
// later with that stream, not with another the account would hold
// untracked.
func TestSetUpRetryReusesStream(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	var failed atomic.Bool
	var made atomic.Int32
	as := z.gw.As
	z.gw.As = func(k *ecdsa.PrivateKey) (Agent, error) {
		a, err := as(k)
		return failGrantOnce{a, &failed, &made}, err
	}
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	choose(t, carol, "carol")
	reg := z.gw.registry()
	rec, _ := reg.Lookup(ctx, "carol")
	if !rec.Pending() || rec.Made.IsZero() || made.Load() != 1 {
		t.Fatalf("after a failed set-up: %+v, %d streams made", rec, made.Load())
	}
	first := rec.Made
	if code, _, _ := carol.form("/carol/-/setup", map[string][]string{"csrf": {carol.csrf("/")}}); code != 303 {
		t.Fatalf("set-up: %d", code)
	}
	rec, _ = reg.Lookup(ctx, "carol")
	if rec.Pending() || rec.Stream != first || !rec.Made.IsZero() || made.Load() != 1 {
		t.Fatalf("after the retry: %+v, %d streams made", rec, made.Load())
	}
}

// Review of #52: a preparation renewed after a sweep found it expired,
// before the sweep acted on that, is kept: it still downloads.
func TestRenewedPreparationSurvivesSweep(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 2)
	first, err := r.alice.Repack(ctx, false)
	if err != nil || first.Prepared == nil {
		t.Fatalf("prepare: %+v %v", first, err)
	}
	id := first.Prepared.ID
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	dir := r.gw.preparedPath(tg, id)
	old := time.Now().Add(-preparedTTL - time.Hour)
	os.Chtimes(dir, old, old)
	r.gw.preparedExpiring = func(got string) {
		again, err := r.alice.Repack(ctx, false) // renewed, same id
		if err != nil || again.Prepared == nil || again.Prepared.ID != got {
			t.Errorf("prepared again: %+v %v", again, err)
		}
	}
	r.gw.sweepPrepared(ctx)
	r.gw.preparedExpiring = nil
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a renewed preparation was swept: %v", err)
	}
	if err := r.alice.do(ctx, "GET", r.alice.repoPath("/repack/"+id), nil, "", false, nil, io.Discard); err != nil {
		t.Fatalf("download after the sweep: %v", err)
	}
}

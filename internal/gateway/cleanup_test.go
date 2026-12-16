package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Deleting packs while pushes and repacks record the same content: claims,
// fences, and what a repack checks before it swaps its pack in.

// Issue #15, follow-up: a deletion claim is exclusive. Two cleanups that
// claim the same pack at once (two maintenance passes, two admins'
// repacks) get it once between them; otherwise the second deletes it after
// the first forgot it and a push recorded the same content again.
func TestDeletionClaimIsExclusive(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	id, err := r.s.As(r.aliceS).Put(ctx, p.Path)
	if err != nil {
		t.Fatal(err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")

	const n = 8
	var wg sync.WaitGroup
	got := make(chan int, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, err := r.gw.claimIDs(ctx, tg, []string{id})
			if err != nil {
				t.Error(err)
			}
			got <- len(ids)
		}()
	}
	wg.Wait()
	close(got)
	total := 0
	for k := range got {
		total += k
	}
	if total != 1 {
		t.Fatalf("%d of %d concurrent cleanups claimed the pack, want 1", total, n)
	}

	// The claimant deletes and forgets it; a push records the same
	// content again. The cleanups that lost the claim hold nothing to
	// delete, so the pack stays readable.
	if err := r.s.As(r.aliceS).Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := r.gw.forget(ctx, tg, []string{id}, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	var b bytes.Buffer
	if err := r.alice.GetPack(ctx, id, &b); err != nil || !bytes.HasPrefix(b.Bytes(), []byte("PACK")) {
		t.Fatalf("republished pack: %v", err)
	}

	// A claim older than the grace period is a deleter's that went
	// away: another cleanup may take it over.
	other := r.pack([]string{r.commit("g", "2\n")}, []string{c1})
	oid, _ := r.s.As(r.aliceS).Put(ctx, other.Path)
	if ids, _ := r.gw.claimIDs(ctx, tg, []string{oid}); len(ids) != 1 {
		t.Fatal("first claim")
	}
	if ids, _ := r.gw.claimIDs(ctx, tg, []string{oid}); len(ids) != 0 {
		t.Fatal("a held claim was taken")
	}
	r.gw.Now = func() time.Time { return time.Now().Add(2 * r.gw.grace()) }
	if ids, _ := r.gw.claimIDs(ctx, tg, []string{oid}); len(ids) != 1 {
		t.Fatal("an abandoned claim was not taken over")
	}
}

// stagePrepared has alice's admin repack prepare a merged pack and stores it
// with her key, as AdminRepack does, without committing it: the merged
// pack's id, and the repository's packs before.
func stagePrepared(t *testing.T, r *rig) (string, []repo.PackEntry) {
	t.Helper()
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 2)
	before, _ := r.alice.Load(ctx)
	pr, err := r.alice.Repack(ctx, false)
	if err != nil || pr.Prepared == nil {
		t.Fatalf("prepare: %+v %v", pr, err)
	}
	f := filepath.Join(t.TempDir(), "merged.pack")
	out, _ := os.Create(f)
	err = r.alice.do(ctx, http.MethodGet, r.alice.repoPath("/repack/"+pr.Prepared.ID), nil, "", false, nil, out)
	out.Close()
	if err != nil {
		t.Fatal(err)
	}
	if id, err := r.s.As(r.aliceS).Put(ctx, f); err != nil || id != pr.Prepared.ID {
		t.Fatalf("store: %s %v", id, err)
	}
	return pr.Prepared.ID, before.Packs
}

func commitPrepared(r *rig, id string, sweep bool) (*RepackResponse, error) {
	var resp RepackResponse
	err := r.alice.post(context.Background(), r.alice.repoPath("/repack/"+id), CommitRequest{NoSweep: !sweep}, &resp)
	return &resp, err
}

// wantPacks fails unless the repository's live packs are ids.
func wantPacks(t *testing.T, r *rig, ids ...string) {
	t.Helper()
	st, _ := r.alice.Load(context.Background())
	var got []string
	for _, p := range st.Packs {
		got = append(got, p.ID)
	}
	if strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("live packs %v, want %v", got, ids)
	}
}

func ids(packs []repo.PackEntry) []string {
	var out []string
	for _, p := range packs {
		out = append(out, p.ID)
	}
	return out
}

// Issue #15, follow-up: the merged pack an admin stored has the same bytes
// as a pack a cleanup claimed (an orphan, say). Committing it would leave
// a live pack the cleanup deletes: it is refused, and the merged packs
// stay live. Once the claim is released, it commits.
func TestPreparedRepackRefusesClaimedPack(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id, before := stagePrepared(t, r)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 1 {
		t.Fatalf("claim: %v %v", got, err)
	}
	if _, err := commitPrepared(r, id, true); err == nil || !strings.Contains(err.Error(), "being cleaned up") {
		t.Fatalf("committed a pack being deleted: %v", err)
	}
	wantPacks(t, r, ids(before)...)
	if err := r.gw.unclaim(ctx, tg, []string{id}); err != nil {
		t.Fatal(err)
	}
	if _, err := commitPrepared(r, id, true); err != nil {
		t.Fatal(err)
	}
	wantPacks(t, r, id)
}

// Issue #15, follow-up: a cleanup deletes and forgets the merged pack's
// content after the commit checked its upload. The fence moved: the commit
// is refused rather than record a pack that no longer exists.
func TestPreparedRepackFencedByDeletion(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id, before := stagePrepared(t, r)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	r.gw.Ledger = &hookLedger{Ledger: r.s, fn: func(got string) {
		if got != id {
			t.Errorf("hooked %s", got)
		}
		if c, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(c) != 1 {
			t.Errorf("claim: %v %v", c, err)
		}
		if err := r.s.As(r.aliceS).Delete(ctx, id); err != nil {
			t.Errorf("delete: %v", err)
		}
		if err := r.gw.forget(ctx, tg, []string{id}, ""); err != nil {
			t.Errorf("forget: %v", err)
		}
	}}
	if _, err := commitPrepared(r, id, true); err == nil || !strings.Contains(err.Error(), "cleaned up meanwhile") {
		t.Fatalf("committed a deleted pack: %v", err)
	}
	wantPacks(t, r, ids(before)...)
	for _, p := range before {
		var b bytes.Buffer
		if err := r.alice.GetPack(ctx, p.ID, &b); err != nil {
			t.Fatalf("a merged pack is unreadable: %v", err)
		}
	}
}

// hookBlobs runs fn once, the first time a pack's id is computed.
type hookBlobs struct {
	store.Blobs
	once sync.Once
	fn   func(id string)
}

func (h *hookBlobs) ID(ctx context.Context, path string) (string, error) {
	id, err := h.Blobs.ID(ctx, path)
	if err == nil {
		h.once.Do(func() { h.fn(id) })
	}
	return id, err
}

// Issue #15, follow-up: the maintenance key's repack, too, refuses to swap
// in a merged pack that a cleanup claimed.
func TestMaintenanceRepackRefusesClaimedPack(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.gw.Grace = time.Hour // a claim holds
	r.alice.Create(ctx, "public")
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	r.pushes(r.alice, 2)
	before, _ := r.alice.Load(ctx)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	var merged string
	r.gw.Blobs = &hookBlobs{Blobs: r.s, fn: func(id string) {
		merged = id
		if c, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(c) != 1 {
			t.Errorf("claim: %v %v", c, err)
		}
	}}
	if res, err := r.gw.repackRepo(ctx, tg, false, 2); err == nil || !strings.Contains(err.Error(), "being cleaned up") {
		t.Fatalf("swapped in a pack being deleted: %+v %v", res, err)
	}
	if merged == "" {
		t.Fatal("the hook did not run")
	}
	wantPacks(t, r, ids(before.Packs)...)
	r.gw.Blobs = r.s
	if err := r.gw.unclaim(ctx, tg, []string{merged}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.gw.repackRepo(ctx, tg, false, 2); err != nil {
		t.Fatal(err)
	}
	wantPacks(t, r, merged)
}

// Issue #18, follow-up: an admin repack with -no-sweep deletes nothing and
// claims nothing. A claim left behind would hold off pushes of the same
// content until it aged out.
func TestNoSweepRepackClaimsNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.gw.Grace = -time.Minute // the replaced packs are due at once
	id, before := stagePrepared(t, r)
	if _, err := commitPrepared(r, id, false); err != nil {
		t.Fatal(err)
	}
	wantPacks(t, r, id)
	rec := mustOrg(t, r, "alice")
	if marks, err := r.s.Scan(ctx, rec.Stream, []byte(deletingPrefix)); err != nil || len(marks) != 0 {
		t.Fatalf("deletion marks after a -no-sweep repack: %v %v", marks, err)
	}
	for _, p := range before {
		if up, _ := r.s.Uploaders(ctx, p.ID); len(up) == 0 {
			t.Fatalf("pack %s deleted without sweeping", p.ID)
		}
	}
	// With sweeping, the replaced packs are claimed for the admin to
	// delete.
	r.pushes(r.alice, 1)
	pr, err := r.alice.Repack(ctx, false)
	if err != nil || pr.Prepared == nil {
		t.Fatalf("prepare: %+v %v", pr, err)
	}
	res, err := r.alice.storePrepared(ctx, pr.Prepared, true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Due) == 0 {
		t.Fatal("nothing claimed with sweeping")
	}
}

// Issue #40, related: dropping an organization's stale maintenance key
// files reads the folder literally (a name with glob metacharacters), and
// touches only <org>-<address>.key files: not another organization's whose
// name starts with this one's, nor files of no organization.
func TestDropMaintKeysOnlyOwnFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keys[1]")
	os.MkdirAll(dir, 0o700)
	s := &Server{MaintDir: dir}
	addr := func(c byte) string { return "0x" + strings.Repeat(string(c), 40) }
	old := time.Now().Add(-2 * staleKeyAge)
	files := map[string]bool{ // name: dropped
		"acme-" + addr('a') + ".key":        true,  // acme's, stale
		"acme-" + addr('b') + ".key":        false, // acme's, kept
		"acme-x-" + addr('c') + ".key":      false, // acme-x's
		addr('d') + ".key":                  false, // no organization's
		"acme-" + addr('e') + ".key.backup": false,
	}
	for n := range files {
		p := filepath.Join(dir, n)
		os.WriteFile(p, []byte("k"), 0o600)
		os.Chtimes(p, old, old)
	}
	s.dropMaintKeys("acme", addr('b'), nil)
	for n, dropped := range files {
		_, err := os.Stat(filepath.Join(dir, n))
		if dropped != os.IsNotExist(err) {
			t.Errorf("%s: dropped %v, want %v", n, os.IsNotExist(err), dropped)
		}
	}
}

// Issue #55: the mirror records the tips it found complete, so a page
// view walks only what is new, not the whole history; a push moves the
// record to the new tip.
func TestMirrorRecordsCompleteTips(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	oids := r.pushes(r.alice, 2)
	marked := func() string {
		tg, _ := r.gw.resolve(ctx, "alice", "app")
		st, _ := tg.rp.Load(ctx)
		g, _, err := r.gw.mirror(ctx, tg, st)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := g.Output("for-each-ref", "--format=%(objectname)", "refs/0g/connected/")
		return out
	}
	if got := marked(); got != oids[1] {
		t.Fatalf("marked %q, want %s", got, oids[1])
	}
	more := r.pushes(r.alice, 1)
	if got := marked(); got != more[0] {
		t.Fatalf("after a push, marked %q, want %s", got, more[0])
	}
}

// claimIDs claims ids for a test's cleanup, answering those it claimed.
func (s *Server) claimIDs(ctx context.Context, t *target, ids []string) ([]string, error) {
	got, _, err := s.claim(ctx, t, ids, "test")
	return got, err
}

// unclaim drops the claims of ids, as a cleanup that knows its delete did
// not happen would.
func (s *Server) unclaim(ctx context.Context, t *target, ids []string) error {
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		for _, id := range ids {
			if err := tx.Delete(t.org.Stream, []byte(deletingPrefix+id)); err != nil {
				return err
			}
		}
		return nil
	})
}

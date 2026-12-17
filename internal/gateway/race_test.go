package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Races and failures through the gateway: what one request does while
// another (a deletion, a removal, a push) commits in the middle of it, and
// what a failed commit leaves behind.

// hookLedger runs fn once, the first time a push's upload is checked
// (Holds), after the check has read its answer.
type hookLedger struct {
	store.Ledger
	once sync.Once
	fn   func(id string)
}

func (h *hookLedger) Holds(ctx context.Context, id, account string) (bool, error) {
	held, err := h.Ledger.Holds(ctx, id, account)
	h.once.Do(func() { h.fn(id) })
	return held, err
}

// Issue #15, follow-up: maintenance claims, deletes and forgets a pack
// after a push checked its upload and before the push commits. The mark
// is gone by then, but the fence moved, and the push is refused rather
// than record a pack that no longer exists. Uploaded again, it lands.
func TestDeletionAfterUploadCheckFencesPush(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	r.gw.Ledger = &hookLedger{Ledger: r.s, fn: func(id string) {
		if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 1 {
			t.Errorf("claim: %v %v", got, err)
		}
		if started, err := r.gw.startDelete(ctx, tg, id, "test"); err != nil || !started {
			t.Errorf("start deletion: %v %v", started, err)
			return
		}
		if err := r.s.As(r.aliceS).Delete(ctx, id); err != nil {
			t.Errorf("delete: %v", err)
		}
		if err := r.gw.forget(ctx, tg, []string{id}, "test"); err != nil {
			t.Errorf("forget: %v", err)
		}
	}}
	wantRefused(t, r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}), "cleaned up while you pushed")
	if st, _ := r.alice.Load(ctx); len(st.Refs) != 0 || len(st.Packs) != 0 {
		t.Fatalf("the refused push left %+v", st)
	}
	if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("pushing again: %s", got)
	}
	st, _ := r.alice.Load(ctx)
	if up, _ := r.s.Uploaders(ctx, st.Packs[0].ID); len(up) == 0 {
		t.Fatal("the recorded pack is not stored")
	}
}

// Fences of deletions long past are dropped by a later deletion.
func TestOldDeletionFencesExpire(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	rec := mustOrg(t, r, "alice")
	forget := func(id string) {
		t.Helper()
		if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 1 {
			t.Fatalf("claim: %v %v", got, err)
		}
		if started, err := r.gw.startDelete(ctx, tg, id, "test"); err != nil || !started {
			t.Fatalf("start deletion: %v %v", started, err)
		}
		if err := r.gw.forget(ctx, tg, []string{id}, "test"); err != nil {
			t.Fatal(err)
		}
	}
	forget("aa")
	if v, found, _ := r.s.Read(ctx, rec.Stream, []byte(deletedPrefix+"aa")); !found || len(v) == 0 {
		t.Fatal("no fence")
	}
	r.gw.Now = func() time.Time { return time.Now().Add(3 * r.gw.grace()) }
	forget("bb")
	if _, found, _ := r.s.Read(ctx, rec.Stream, []byte(deletedPrefix+"aa")); found {
		t.Fatal("an old fence was kept")
	}
	if _, found, _ := r.s.Read(ctx, rec.Stream, []byte(deletedPrefix+"bb")); !found {
		t.Fatal("the new fence is missing")
	}
}

// Issue #16, follow-up: the mirror holds a ref's tip but not its parent
// (the seen file skipped the parent's pack). A present tip is not enough:
// the mirror downloads every pack again.
func TestMirrorRecoversMissingHistory(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	c2 := r.commit("f", "2\n")
	p2 := r.pack([]string{c2}, []string{c1})
	if got := r.push(r.alice, p2, repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}); got != "" {
		t.Fatal(got)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	g := &gitx.Git{Dir: r.gw.mirrorDir(tg)}
	packs, _ := filepath.Glob(filepath.Join(r.gw.mirrorDir(tg), "objects", "pack", "*"))
	for _, p := range packs {
		os.Remove(p)
	}
	if err := g.IndexPack(p2.Path); err != nil {
		t.Fatal(err)
	}
	if !g.Has(c2) || g.Has(c1) {
		t.Fatal("setup: want the tip without its parent")
	}
	st, _ := tg.rp.Load(ctx)
	g, _, err := r.gw.mirror(ctx, tg, st)
	if err != nil || !g.Has(c1) || g.ConnectedTo([]string{c2}) != nil {
		t.Fatalf("mirror missing history: %v", err)
	}
}

// Issue #34, for pushes: a member is removed while a push to a private
// repository is in flight. The push, sealed for the old key, is refused
// (the client pushes again), and the next one is sealed under the new key.
func TestRemovalDuringPrivatePush(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.join("member")
	r.alice.Create(ctx, "private")
	r.pushes(r.alice, 1)
	r.gw.Ledger = &hookLedger{Ledger: r.s, fn: func(string) {
		if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none"); err != nil {
			t.Errorf("remove: %v", err)
		}
	}}
	st, _ := r.alice.Load(ctx)
	c := r.commit("f", "during the removal\n")
	prev := st.Refs["refs/heads/main"].OID
	got := r.push(r.alice, r.pack([]string{c}, []string{prev}), repo.RefUpdate{Name: "refs/heads/main", Old: prev, New: c})
	if !strings.Contains(got, "key changed") && !strings.Contains(got, "not the current one") {
		t.Fatalf("a push sealed for the old key: %q", got)
	}
	// Pushing again (the client fetches the new key) lands, and every
	// value of the repository is sealed under epoch 2.
	r.pushes(r.alice, 1)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if tg.rr.Epoch != 2 {
		t.Fatalf("epoch %d", tg.rr.Epoch)
	}
	k1, _ := tg.ring.RepoKey(1, tg.rr.ID)
	kvs, err := r.s.Scan(ctx, mustOrg(t, r, "alice").Stream, []byte("r/"+tg.rr.ID+"/"))
	if err != nil || len(kvs) == 0 {
		t.Fatalf("the repository's values: %d, %v", len(kvs), err)
	}
	for _, kv := range kvs {
		if opensWith(k1, kv) {
			t.Fatalf("%s opens with the removed member's key", kv.Key)
		}
	}
}

// failNth fails the nth transaction (counting from 1), whatever it is, and
// commits the others.
type failNth struct {
	store.Streams
	n     int32
	calls atomic.Int32
}

func (f *failNth) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	if f.calls.Add(1) == f.n {
		return errors.New("commit failed")
	}
	return f.Streams.Update(ctx, fn)
}

// A push whose commit fails changes no ref and records its pack as an
// orphan, for maintenance to delete; pushing again lands.
func TestPushCommitFails(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	r.gw.Streams = &failNth{Streams: r.s, n: 1}
	got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1})
	r.gw.Streams = r.s
	if !strings.Contains(got, "commit failed") {
		t.Fatalf("push: %q", got)
	}
	st, _ := r.alice.Load(ctx)
	if len(st.Refs) != 0 || len(st.Packs) != 0 {
		t.Fatalf("a failed commit left %+v", st)
	}
	orphans, _ := org.Orphans(ctx, r.s, *mustOrg(t, r, "alice"))
	if len(orphans) != 1 {
		t.Fatalf("orphans: %v", orphans)
	}
	if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	// Recorded now: live, so never due for deletion.
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	r.gw.Grace = -1
	if due, _, _ := r.gw.due(ctx, tg); len(due) != 0 {
		t.Fatalf("a live pack is due: %v", due)
	}
}

// A sweep whose deletion fails keeps its claim (its outcome is not known:
// it may yet land), reports the failure, and leaves the pack due; a push of
// the same content is refused. Even a later sweep cannot take over an
// unconfirmed delete (#15).
func TestSweepDeleteFails(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.alice.Create(ctx, "public")
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	id, _ := r.s.As(r.aliceS).Put(ctx, p.Path)
	rec := mustOrg(t, r, "alice") // not inside the transaction: the local store's lock is not reentrant
	if err := r.s.Update(ctx, func(tx store.MultiTx) error { return org.Orphan(tx, *rec, id, 0) }); err != nil {
		t.Fatal(err)
	}
	r.gw.Grace = -1
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	res, err := r.gw.sweep(ctx, tg, failingAgent{})
	if err == nil || !strings.Contains(err.Error(), "left claimed") || res.Deleted != 0 || res.Waiting != 1 {
		t.Fatalf("sweep: %+v %v", res, err)
	}
	if due, _, _ := r.gw.due(ctx, tg); len(due) != 1 || due[0] != id {
		t.Fatalf("the pack whose deletion failed is no longer due: %v", due)
	}
	wantRefused(t, r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}), "being cleaned up")
	agent, _, _ := r.gw.agent(ctx, rec)
	if res, err := r.gw.sweep(ctx, tg, agent); err != nil || res.Deleted != 0 || res.Waiting != 1 {
		t.Fatalf("sweep while the delete is unconfirmed: %+v %v", res, err)
	}
}

type failingAgent struct{ Agent }

func (failingAgent) Delete(context.Context, string) error { return errors.New("relayer down") }

// Many members push at once through one gateway: to different branches,
// every push lands; to the same branch from the same base, exactly one.
func TestConcurrentGatewayPushes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.join("member")
	r.alice.Create(ctx, "public")
	base := r.pushes(r.alice, 1)[0]
	const n = 6
	type job struct {
		c *Client
		u repo.RefUpdate
	}
	var jobs []job
	for i := range n {
		c := r.alice
		if i%2 == 1 {
			c = r.bob
		}
		oid := r.commit("f", fmt.Sprintf("branch %d\n", i))
		r.git("reset", "-q", "--hard", base)
		jobs = append(jobs, job{c, repo.RefUpdate{Name: fmt.Sprintf("refs/heads/b%d", i), New: oid}})
	}
	var mains []job
	for i := range n {
		r.git("reset", "-q", "--hard", base)
		oid := r.commit("f", fmt.Sprintf("main %d\n", i))
		mains = append(mains, job{r.alice, repo.RefUpdate{Name: "refs/heads/main", Old: base, New: oid}})
	}
	run := func(js []job) []string {
		out := make([]string, len(js))
		packs := make([]*helper.PackFile, len(js))
		for i, j := range js {
			packs[i] = r.pack([]string{j.u.New}, []string{base})
		}
		var wg sync.WaitGroup
		for i, j := range js {
			wg.Add(1)
			// A Client per push, as each git push runs its own helper.
			key := r.aliceS
			if j.c == r.bob {
				key = r.bobS
			}
			c, err := NewClient(r.srv.URL, key, "alice/app", r.s.As(key))
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer wg.Done()
				out[i] = r.push(c, packs[i], j.u)
			}()
		}
		wg.Wait()
		return out
	}
	for i, got := range run(jobs) {
		if got != "" {
			t.Fatalf("push to b%d: %s", i, got)
		}
	}
	won := 0
	for _, got := range run(mains) {
		if got == "" {
			won++
		}
	}
	st, _ := r.alice.Load(ctx)
	if won != 1 || len(st.Refs) != n+1 {
		t.Fatalf("%d pushes to main won; refs %v", won, st.Refs)
	}
}

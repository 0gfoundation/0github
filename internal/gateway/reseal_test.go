package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// cappedStreams is a KV that refuses a commit writing more than max keys,
// as a KV instance may, and can fail the commit numbered failAt (1-based,
// counted from when it is set; 0: none).
type cappedStreams struct {
	store.Streams
	max     int
	commits atomic.Int32
	failAt  atomic.Int32
	biggest atomic.Int32
	// failDelete, when set, fails the next failDeletes commits that
	// delete a key with this prefix.
	failDelete  atomic.Pointer[string]
	failDeletes atomic.Int32
}

type countingTx struct {
	store.MultiTx
	n       int
	deleted []string
}

func (c *countingTx) Put(s store.StreamID, k, v []byte) error {
	c.n++
	return c.MultiTx.Put(s, k, v)
}

func (c *countingTx) Delete(s store.StreamID, k []byte) error {
	c.n++
	c.deleted = append(c.deleted, string(k))
	return c.MultiTx.Delete(s, k)
}

func (c *cappedStreams) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	n := c.commits.Add(1)
	if f := c.failAt.Load(); f != 0 && n == f {
		return errors.New("commit lost")
	}
	return c.Streams.Update(ctx, func(tx store.MultiTx) error {
		ct := &countingTx{MultiTx: tx}
		if err := fn(ct); err != nil {
			return err
		}
		if int32(ct.n) > c.biggest.Load() {
			c.biggest.Store(int32(ct.n))
		}
		if c.max > 0 && ct.n > c.max {
			return fmt.Errorf("commit of %d keys: over the instance's %d", ct.n, c.max)
		}
		if p := c.failDelete.Load(); p != nil {
			for _, k := range ct.deleted {
				if strings.HasPrefix(k, *p) {
					if c.failDeletes.Add(-1) <= 0 {
						c.failDelete.Store(nil)
					}
					return errors.New("commit lost")
				}
			}
		}
		return nil
	})
}

// bigPrivateRepo makes a private repository with many refs and issue
// entries, then removes bob, so it is due a re-seal.
func bigPrivateRepo(t *testing.T, r *rig) (refs map[string]string) {
	t.Helper()
	ctx := context.Background()
	r.join("member")
	r.alice.Create(ctx, "private")
	tip := r.file("f", "1\n", "one")
	refs = map[string]string{}
	for i := range 30 {
		refs[fmt.Sprintf("refs/heads/b%02d", i)] = tip
	}
	r.pushRefs(refs)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	for i := range 4 {
		n, err := tg.rp.OpenIssue(ctx, addrOf(r.aliceK), fmt.Sprintf("issue %d", i), "text", func(store.Tx) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		for j := range 4 {
			tg.rp.UpdateIssue(ctx, n, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
				return []repo.IssueEvent{{Kind: repo.EventComment, Author: addrOf(r.aliceK), Body: fmt.Sprint("comment ", j)}}, nil
			})
		}
	}
	if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none"); err != nil {
		t.Fatal(err)
	}
	return refs
}

// resealed checks t's repository is whole under the current epoch: its
// refs and issues read, every value opens with the current key, and the
// key space it moved from is empty.
func resealed(t *testing.T, r *rig, refs map[string]string) {
	t.Helper()
	ctx := context.Background()
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	cur := tg.ring.Epochs()[0]
	if tg.rr.Epoch != cur || tg.rr.Retire != "" {
		t.Fatalf("record after re-seal: %+v (current epoch %d)", tg.rr, cur)
	}
	st, err := tg.rp.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, oid := range refs {
		if st.Refs[name].OID != oid {
			t.Fatalf("%s after re-seal: %+v", name, st.Refs[name])
		}
	}
	if len(st.Refs) != len(refs) {
		t.Fatalf("%d refs after re-seal, want %d", len(st.Refs), len(refs))
	}
	for n := 1; n <= 4; n++ {
		if is, evs, err := tg.rp.Issue(ctx, n); err != nil || len(evs) != 4 || is.Seq != 4 || evs[3].Body != "comment 3" {
			t.Fatalf("issue %d after re-seal: %+v %d %v", n, is, len(evs), err)
		}
	}
	rec := mustOrg(t, r, "alice")
	key, _ := tg.ring.RepoKey(cur, tg.rr.ID)
	for _, p := range []string{"r/" + tg.rr.KVKey() + "/", "i/" + tg.rr.KVKey() + "/"} {
		kvs, _ := r.s.Scan(ctx, rec.Stream, []byte(p))
		for _, kv := range kvs {
			if _, err := seal.OpenValue(key, string(kv.Key), kv.Value); err != nil {
				t.Fatalf("%s does not open with the current key: %v", kv.Key, err)
			}
		}
	}
	all, _ := r.s.Scan(ctx, rec.Stream, []byte("r/"+tg.rr.ID))
	for _, kv := range all {
		if !strings.HasPrefix(string(kv.Key), "r/"+tg.rr.KVKey()+"/") {
			t.Fatalf("%s left of an old key space", kv.Key)
		}
	}
}

// Issue #46: a repository with more keys than one commit takes is
// re-sealed in commits within the bound, and is whole afterwards; a push
// then lands.
func TestResealInBatches(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := bigPrivateRepo(t, r)
	capped := &cappedStreams{Streams: r.s, max: 40}
	r.gw.Streams = capped
	r.gw.ResealBatchKeys = 16
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if _, err := r.gw.current(ctx, tg); err != nil {
		t.Fatalf("re-seal: %v", err)
	}
	if b := capped.biggest.Load(); b > 40 {
		t.Fatalf("a commit wrote %d keys", b)
	}
	resealed(t, r, refs)
	r.gw.Streams = r.s
	refs["refs/heads/after"] = r.file("g", "2\n", "after")
	r.pushRefs(map[string]string{"refs/heads/after": refs["refs/heads/after"]})
}

// Issue #46: a re-seal cut short before its switch leaves the repository
// as it was (readable, under the old epoch), and is redone whole; one cut
// short after it is finished by the next write's check. Leftovers in the
// key space it writes to (another epoch's, say) are cleared first.
func TestResealResumes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := bigPrivateRepo(t, r)
	r.gw.ResealBatchKeys = 8
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	before := tg.rr.Epoch
	rec := mustOrg(t, r, "alice")
	// A leftover under the next key space, sealed under no current key.
	junk := "r/" + tg.rr.ID + ".1/ref/stale"
	r.s.Update(ctx, func(tx store.MultiTx) error { return tx.Put(rec.Stream, []byte(junk), []byte("junk")) })

	capped := &cappedStreams{Streams: r.s}
	r.gw.Streams = capped
	capped.failAt.Store(4) // a copy batch is lost
	if _, err := r.gw.current(ctx, tg); err == nil {
		t.Fatal("a re-seal whose commit was lost succeeded")
	}
	if tg2, _ := r.gw.resolve(ctx, "alice", "app"); tg2.rr.Epoch != before {
		t.Fatalf("switched after a lost copy batch: %+v", tg2.rr)
	}
	if st, err := tg.rp.Load(ctx); err != nil || len(st.Refs) != len(refs) {
		t.Fatalf("unreadable after a cut-short re-seal: %v", err)
	}
	capped.failAt.Store(0)
	if _, err := r.gw.current(ctx, tg); err != nil {
		t.Fatal(err)
	}
	resealed(t, r, refs)
	if _, found, _ := r.s.Read(ctx, rec.Stream, []byte(junk)); found {
		t.Fatal("a leftover in the new key space was kept")
	}

	// Cut short while deleting the old space: the switch stands, and a
	// later check (a write's, maintenance's) finishes the deletion.
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "member")
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	// The re-seal's own deletion and the check right after it both fail:
	// the switch stands, with the deletion pending.
	oldSpace := "r/" + tg.rr.KVKey() + "/"
	capped.failDeletes.Store(2)
	capped.failDelete.Store(&oldSpace)
	if _, err := r.gw.current(ctx, tg); err != nil {
		t.Fatalf("a re-seal whose deletion failed: %v", err)
	}
	if capped.failDelete.Load() != nil {
		t.Fatal("the deletions did not run")
	}
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	if tg.rr.Retire == "" {
		t.Fatalf("no deletion pending after a lost deletion commit: %+v", tg.rr)
	}
	if _, err := r.gw.current(ctx, tg); err != nil {
		t.Fatal(err)
	}
	resealed(t, r, refs)
}

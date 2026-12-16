package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// Gradual re-sealing after a member removal (#87): writes seal under the
// new key at once, reads see a repository whole whatever the rewrite has
// reached, and the rewrite runs in bounded, independent transactions.

// capStreams refuses commits writing more than max keys, counts commits,
// runs after (if set) once each commit lands, and fails the commit
// numbered failAt (1-based, counted from when it is set; 0: none), or
// every one from it on (failOn).
type capStreams struct {
	store.Streams
	max     int
	commits atomic.Int32
	failAt  atomic.Int32
	failOn  bool // every commit from failAt on fails: the store is gone
	biggest atomic.Int32
	after   func()
	// overBytes counts commits of more than one key over maxBytes (keys
	// deleted counted too); oneOver those of one value over it alone,
	// which the bound lets through (the value cannot be split).
	maxBytes  int
	overBytes atomic.Int32
	oneOver   atomic.Int32
}

type countTx struct {
	store.MultiTx
	n, puts, bytes int
}

func (c *countTx) Put(s store.StreamID, k, v []byte) error {
	c.n, c.puts = c.n+1, c.puts+1
	c.bytes += len(k) + len(v)
	return c.MultiTx.Put(s, k, v)
}

func (c *countTx) Delete(s store.StreamID, k []byte) error {
	c.n++
	c.bytes += len(k)
	return c.MultiTx.Delete(s, k)
}

func (c *capStreams) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	n := c.commits.Add(1)
	if f := c.failAt.Load(); f != 0 && (n == f || c.failOn && n > f) {
		return errors.New("commit lost")
	}
	err := c.Streams.Update(ctx, func(tx store.MultiTx) error {
		ct := &countTx{MultiTx: tx}
		if err := fn(ct); err != nil {
			return err
		}
		if int32(ct.n) > c.biggest.Load() {
			c.biggest.Store(int32(ct.n))
		}
		if c.maxBytes > 0 && ct.bytes > c.maxBytes {
			if ct.n > 1 && !(ct.n == 2 && ct.puts == 1) {
				c.overBytes.Add(1)
			} else {
				c.oneOver.Add(1)
			}
		}
		if c.max > 0 && ct.n > c.max {
			return fmt.Errorf("commit of %d keys: over the instance's %d", ct.n, c.max)
		}
		return nil
	})
	if err == nil && c.after != nil {
		c.after()
	}
	return err
}

// removedFromBigRepo makes a private repository with 30 refs and 4
// issues of 4 comments, then removes bob: its values are all under epoch
// 1, the organization's key is epoch 2. Background re-seals are off.
func removedFromBigRepo(t *testing.T, r *rig) map[string]string {
	t.Helper()
	ctx := context.Background()
	r.gw.noBackground = true
	r.join("member")
	r.alice.Create(ctx, "private")
	tip := r.file("f", "1\n", "one")
	refs := map[string]string{}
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

// whole fails unless the repository reads whole: every ref, and every
// issue with its four comments.
func whole(t *testing.T, r *rig, refs map[string]string) {
	t.Helper()
	ctx := context.Background()
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	st, err := tg.rp.Load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for name, oid := range refs {
		if st.Refs[name].OID != oid {
			t.Fatalf("%s: %+v", name, st.Refs[name])
		}
	}
	if len(st.Refs) != len(refs) || st.ACL == nil {
		t.Fatalf("%d refs (want %d), acl %v", len(st.Refs), len(refs), st.ACL != nil)
	}
	for n := 1; n <= 4; n++ {
		if is, evs, err := tg.rp.Issue(ctx, n); err != nil || len(evs) != 4 || is.Seq != 4 {
			t.Fatalf("issue %d: %+v %d %v", n, is, len(evs), err)
		}
	}
}

// epochs counts the repository's values per epoch they are sealed under.
func epochs(t *testing.T, r *rig) map[uint32]int {
	t.Helper()
	ctx := context.Background()
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	rec := mustOrg(t, r, "alice")
	out := map[uint32]int{}
	for _, p := range []string{"r/" + tg.rr.ID + "/", tg.rp.IssuePrefix()} {
		kvs, _ := r.s.Scan(ctx, rec.Stream, []byte(p))
		for _, kv := range kvs {
			found := false
			for _, e := range tg.ring.Epochs() {
				k, _ := tg.ring.RepoKey(e, tg.rr.ID)
				if opensWith(k, kv) {
					out[e]++
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s opens with no key", kv.Key)
			}
		}
	}
	return out
}

// A write right after a removal lands at once, sealed under the new key,
// while the rest of the repository is still under the old one; the
// repository reads whole meanwhile.
func TestWriteAfterRemovalDoesNotWait(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	tg, err := r.gw.writable(ctx, caller{Signer: addrOf(r.aliceK), User: addrOf(r.aliceK)}, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	if tg.epoch != 2 || tg.rr.Epoch != 1 {
		t.Fatalf("seals under %d, record %d", tg.epoch, tg.rr.Epoch)
	}
	if err := tg.rp.UpdateIssue(ctx, 1, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
		is.Body = "after removal"
		return nil, nil
	}); err != nil {
		t.Fatalf("a write after the removal: %v", err)
	}
	e := epochs(t, r)
	if e[2] != 1 || e[1] == 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
	if is, _, _ := tg.rp.Issue(ctx, 1); is.Body != "after removal" {
		t.Fatalf("the write: %q", is.Body)
	}
}

// The rewrite re-seals every value in commits within the bound, then the
// record and name; the repository reads whole at every commit of it, and
// a push lands after.
func TestRewriteInBoundedCommits(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	capped := &capStreams{Streams: r.s, max: 20}
	reads := 0
	var check func()
	check = func() { // between two commits of the rewrite
		reads++
		capped.after, r.gw.Streams = nil, r.s
		whole(t, r, refs)
		r.gw.Streams, capped.after = capped, check
	}
	capped.after = check
	r.gw.Streams, r.gw.rewriteKeys = capped, 8
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	r.gw.Streams = r.s
	if b := capped.biggest.Load(); b > 20 {
		t.Fatalf("a commit wrote %d keys", b)
	}
	if reads < 5 || int32(reads) != capped.commits.Load() {
		t.Fatalf("checked the reads at %d of %d commits", reads, capped.commits.Load())
	}
	if e := epochs(t, r); e[1] != 0 || e[2] == 0 {
		t.Fatalf("values per epoch after the rewrite: %v", e)
	}
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil || tg.rr.Epoch != 2 {
		t.Fatalf("record after the rewrite: %+v %v", tg, err)
	}
	if name, err := tg.ring.OpenName(*tg.rr); err != nil || name != "app" {
		t.Fatalf("sealed name: %q %v", name, err)
	}
	whole(t, r, refs)
	r.gw.Streams = capped
	refs["refs/heads/after"] = r.file("g", "2\n", "after")
	r.pushRefs(map[string]string{"refs/heads/after": refs["refs/heads/after"]})
	r.gw.Streams = r.s
	whole(t, r, refs)
}

// A rewrite cut short keeps what it did; the next one carries on from
// there, and finishes.
func TestRewriteCarriesOn(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	capped := &capStreams{Streams: r.s, failOn: true}
	capped.failAt.Store(4)
	r.gw.Streams, r.gw.rewriteKeys = capped, 8
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err == nil {
		t.Fatal("a rewrite whose commits were lost succeeded")
	}
	r.gw.Streams = r.s
	done := epochs(t, r)
	if done[2] == 0 || done[1] == 0 {
		t.Fatalf("values per epoch after a cut-short rewrite: %v", done)
	}
	whole(t, r, refs)
	capped.failAt.Store(0)
	capped.commits.Store(0)
	capped.failOn = false
	r.gw.Streams = capped
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	r.gw.Streams = r.s
	// It did only what was left: fewer commits than a rewrite of all.
	if n := capped.commits.Load(); int(n) > done[1]/4+3 {
		t.Fatalf("%d commits to finish %d values", n, done[1])
	}
	if e := epochs(t, r); e[1] != 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// Two gateways rewriting the same repository at once repeat each other's
// work at worst: the repository is whole and under the new key after.
func TestTwoGatewaysRewriteAtOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	other := &Server{Streams: r.s, Registry: r.gw.Registry, Principal: "gw", Blobs: r.s, Ledger: r.s, Key: r.gw.Key, CacheDir: t.TempDir()}
	r.gw.rewriteKeys, other.rewriteKeys = 4, 4
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, gw := range []*Server{r.gw, other, r.gw, other} {
		tg, err := gw.resolve(ctx, "alice", "app")
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() { defer wg.Done(); errs <- gw.rewrite(ctx, tg) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if e := epochs(t, r); e[1] != 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// A push during a rewrite moves its ref to the new key's name in its own
// commit: the ref is never under both names, and the rewrite leaves it.
func TestPushDuringRewrite(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	capped := &capStreams{Streams: r.s}
	pushed := false
	capped.after = func() {
		if pushed {
			return
		}
		pushed = true
		r.gw.Streams = r.s
		tip := r.file("h", "3\n", "during")
		st, _ := r.alice.Load(ctx)
		res, _, err := r.alice.Push(ctx, st.Gen, r.pack([]string{tip}, []string{refs["refs/heads/b29"]}),
			[]repo.RefUpdate{{Name: "refs/heads/b29", Old: refs["refs/heads/b29"], New: tip}})
		if err != nil || res[0].Err != "" {
			t.Errorf("a push during the rewrite: %v %v", res, err)
		}
		refs["refs/heads/b29"] = tip
		// An edit of a value whose key stays: the rewrite must not put
		// back what it read before the edit.
		tg, _ := r.gw.resolve(ctx, "alice", "app")
		if err := tg.rp.UpdateIssue(ctx, 1, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
			is.Body = "edited during the rewrite"
			return nil, nil
		}); err != nil {
			t.Errorf("an edit during the rewrite: %v", err)
		}
		r.gw.Streams = capped
	}
	r.gw.Streams, r.gw.rewriteKeys = capped, 4
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	r.gw.Streams = r.s
	if !pushed {
		t.Fatal("the push did not run")
	}
	whole(t, r, refs)
	if tg, _ := r.gw.resolve(ctx, "alice", "app"); true {
		if is, _, _ := tg.rp.Issue(ctx, 1); is.Body != "edited during the rewrite" {
			t.Fatalf("the edit made during the rewrite was undone: %q", is.Body)
		}
	}
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	kvs, _ := r.s.Scan(ctx, mustOrg(t, r, "alice").Stream, []byte("r/"+tg.rr.ID+"/ref/"))
	if len(kvs) != len(refs) {
		t.Fatalf("%d ref keys for %d refs", len(kvs), len(refs))
	}
}

// Another removal during a rewrite: the rewrite stops (its key is stale),
// and the next one seals everything under the newest key.
func TestRemovalDuringRewrite(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	capped := &capStreams{Streams: r.s}
	removed := false
	capped.after = func() {
		if removed {
			return
		}
		removed = true
		r.gw.Streams = r.s
		r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "member")
		r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
		r.gw.Streams = capped
	}
	r.gw.Streams, r.gw.rewriteKeys = capped, 8
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	r.gw.Streams = r.s
	if tg2, _ := r.gw.resolve(ctx, "alice", "app"); tg2.rr.Epoch == tg.epoch {
		t.Fatal("the record moved to a superseded epoch")
	}
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	cur := tg.epoch
	if e := epochs(t, r); len(e) != 1 || e[cur] == 0 {
		t.Fatalf("values per epoch: %v (current %d)", e, cur)
	}
	whole(t, r, refs)
}

// A gateway that predates tagged values (it opens with one epoch's key)
// fails loudly on a re-sealed repository, never reads it as empty.
func TestOlderReaderFailsLoudly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	removedFromBigRepo(t, r)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	old := *tg.rp
	key, _ := tg.ring.RepoKey(1, tg.rr.ID)
	old.Codec = oneKeyCodec{key}
	if st, err := old.Load(ctx); err == nil {
		t.Fatalf("an older reader read %d refs without error", len(st.Refs))
	}
}

// oneKeyCodec is a codec of one key, untagged: an older gateway's.
type oneKeyCodec struct{ key []byte }

func (c oneKeyCodec) Seal(k string, v []byte) ([]byte, error) { return seal.Value(c.key, k, v) }
func (c oneKeyCodec) Open(k string, v []byte) ([]byte, error) { return seal.OpenValue(c.key, k, v) }
func (c oneKeyCodec) Name(ref string) string                  { return seal.Name(c.key, ref) }

var _ = org.Private

// The byte bound holds too: a value bigger than it (a long issue body)
// goes alone in its commit, and every other commit stays within it.
func TestRewriteKeepsByteBound(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.gw.noBackground = true
	r.join("member")
	r.alice.Create(ctx, "private")
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	for i := range 3 {
		body := strings.Repeat("x", 100)
		if i == 1 {
			body = strings.Repeat("long ", 1000) // over the bound alone
		}
		if _, err := tg.rp.OpenIssue(ctx, addrOf(r.aliceK), fmt.Sprint("issue ", i), body, func(store.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
	capped := &capStreams{Streams: r.s, maxBytes: 2048}
	r.gw.Streams, r.gw.rewriteBytes = capped, 2048
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	r.gw.Streams = r.s
	if n := capped.overBytes.Load(); n != 0 {
		t.Fatalf("%d commits of several keys over the byte bound", n)
	}
	if n := capped.oneOver.Load(); n != 1 {
		t.Fatalf("%d commits of one value over the byte bound, want the long issue's", n)
	}
	if is, _, err := tg.rp.Issue(ctx, 2); err != nil || len(is.Body) != 5000 {
		t.Fatalf("the long issue: %v", err)
	}
}

// Values sealed before tags (untagged, by an older gateway) read alongside
// tagged ones, and the rewrite re-seals them too.
func TestUntaggedValuesRead(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.gw.noBackground = true
	r.join("member")
	r.alice.Create(ctx, "private")
	tip := r.file("f", "1\n", "one")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	// Rewrite every value untagged under epoch 1, as an older gateway
	// sealed them; ref names are the same under one epoch's key.
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	key, _ := tg.ring.RepoKey(1, tg.rr.ID)
	rec := mustOrg(t, r, "alice")
	kvs, _ := r.s.Scan(ctx, rec.Stream, []byte("r/"+tg.rr.ID+"/"))
	err := r.s.Update(ctx, func(tx store.MultiTx) error {
		for _, kv := range kvs {
			v, err := tg.rp.Codec.Open(string(kv.Key), kv.Value)
			if err != nil {
				return err
			}
			old, _ := seal.Value(key, string(kv.Key), v)
			if err := tx.Put(rec.Stream, kv.Key, old); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
	tg, _ = r.gw.resolve(ctx, "alice", "app")
	if st, err := tg.rp.Load(ctx); err != nil || st.Refs["refs/heads/main"].OID != tip || st.ACL == nil {
		t.Fatalf("untagged values after a removal: %+v %v", st, err)
	}
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatal(err)
	}
	if e := epochs(t, r); e[1] != 0 {
		t.Fatalf("values per epoch: %v", e)
	}
}

// Review of #46: a store that takes fewer keys a commit than the default
// bound (here 20, the bound 256) still sees the rewrite through: a
// rejected batch is halved until it fits; and the repository reads whole.
func TestRewriteFitsSmallerCap(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	capped := &capStreams{Streams: r.s, max: 20}
	r.gw.Streams = capped
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if err := r.gw.rewrite(ctx, tg); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	r.gw.Streams = r.s
	if e := epochs(t, r); e[1] != 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	if tg, _ := r.gw.resolve(ctx, "alice", "app"); tg.rr.Epoch != tg.epoch {
		t.Fatalf("record at epoch %d", tg.rr.Epoch)
	}
	whole(t, r, refs)
}

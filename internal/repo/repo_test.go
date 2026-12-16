package repo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

func newRepo(t *testing.T) *Repo {
	t.Helper()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key, _ := crypto.GenerateKey()
	return &Repo{Name: "alice/hello", KV: s.Default(), Blobs: s, Signer: NewSigner(key)}
}

const (
	a = "1111111111111111111111111111111111111111"
	b = "2222222222222222222222222222222222222222"
	c = "3333333333333333333333333333333333333333"
)

func TestPushCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	res, err := r.Push(ctx, 0, &PackEntry{ID: "p1"}, []RefUpdate{{Name: "refs/heads/main", New: a}})
	if err != nil || res[0].Err != "" {
		t.Fatalf("create: %v %v", res, err)
	}
	// A pusher that saw nothing (stale) is refused; one that saw a wins.
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: b}})
	if res[0].Err != "fetch first" {
		t.Fatalf("stale push: %v", res)
	}
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}})
	if res[0].Err != "" {
		t.Fatalf("fresh push: %v", res)
	}
	// Force ignores the old value.
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: c, Force: true}})
	if res[0].Err != "" {
		t.Fatalf("force push: %v", res)
	}
	st, err := r.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Refs["refs/heads/main"].OID != c || st.Head != "refs/heads/main" || len(st.Packs) != 1 {
		t.Fatalf("state: %+v", st)
	}
	if err := st.Refs["refs/heads/main"].Update.Verify(r.Name, "refs/heads/main", c); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := st.Refs["refs/heads/main"].Update.Verify(r.Name, "refs/heads/main", a); err == nil {
		t.Fatal("verify accepted another oid")
	}
}

func TestRefusedPushRecordsNoPack(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: a}})
	res, err := r.Push(ctx, 0, &PackEntry{ID: "orphan"}, []RefUpdate{{Name: "refs/heads/main", New: b}})
	if err != nil || res[0].Err == "" {
		t.Fatalf("want refusal: %v %v", res, err)
	}
	st, _ := r.Load(ctx)
	if len(st.Packs) != 0 {
		t.Fatalf("refused push recorded a pack: %+v", st.Packs)
	}
}

func TestConcurrentPushesOneWinner(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: a}})
	const n = 16
	var wg sync.WaitGroup
	wins := make(chan string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			oid := crypto.Keccak256Hash([]byte{byte(i)}).Hex()[2:42]
			res, err := r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: oid}})
			if err != nil {
				t.Error(err)
				return
			}
			if res[0].Err == "" {
				wins <- oid
			}
		}()
	}
	wg.Wait()
	close(wins)
	var got []string
	for w := range wins {
		got = append(got, w)
	}
	if len(got) != 1 {
		t.Fatalf("%d pushes from the same base won: %v", len(got), got)
	}
	st, _ := r.Load(ctx)
	if st.Refs["refs/heads/main"].OID != got[0] {
		t.Fatalf("ref is %s, winner %s", st.Refs["refs/heads/main"].OID, got[0])
	}
}

// Deleting the default branch moves HEAD to a branch left, though the push
// touched no other; deleting the last branch clears it.
func TestDeleteMovesHead(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: a}, {Name: "refs/heads/dev", New: b}, {Name: "refs/tags/v1", New: c}})
	res, _ := r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a}})
	if res[0].Err != "" {
		t.Fatalf("delete: %v", res)
	}
	st, _ := r.Load(ctx)
	if _, ok := st.Refs["refs/heads/main"]; ok || st.Head != "refs/heads/dev" {
		t.Fatalf("after deleting main: %+v", st)
	}
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/dev", Old: b}})
	if st, _ = r.Load(ctx); st.Head != "" {
		t.Fatalf("after deleting the last branch, HEAD is %q", st.Head)
	}
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/next", New: a}})
	if st, _ = r.Load(ctx); st.Head != "refs/heads/next" {
		t.Fatalf("after a new branch, HEAD is %q", st.Head)
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"hello": true, "alice/hello": true, "a/b.c-d_e": true,
		"": false, "../x": false, "a//b": false, "a b": false, "/a": false,
		"a/ref/b": false, "pack": false, "x/HEAD": false, "references": true,
	} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) = %v", name, !want)
		}
	}
}

func TestReplacePacksRetiresAndCovers(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, &PackEntry{ID: "p1"}, []RefUpdate{{Name: "refs/heads/main", New: a}})
	r.Push(ctx, 0, &PackEntry{ID: "p2"}, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}})
	st, _ := r.Load(ctx)
	if err := r.ReplacePacks(ctx, st, st.Packs, &PackEntry{ID: "r1", Covers: []string{"p1", "p2"}}, false); err != nil {
		t.Fatal(err)
	}
	st2, _ := r.Load(ctx)
	if len(st2.Packs) != 1 || st2.Packs[0].ID != "r1" || len(st2.Retired) != 2 || st2.Gen != 0 {
		t.Fatalf("after repack: %+v", st2)
	}
	// Replacing packs that are gone is stale and changes nothing.
	if err := r.ReplacePacks(ctx, st, st.Packs, &PackEntry{ID: "r2"}, false); err != ErrStale {
		t.Fatalf("second repack of the same packs: %v", err)
	}
}

func TestPruneFencesPushes(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, &PackEntry{ID: "p1"}, []RefUpdate{{Name: "refs/heads/main", New: a}})
	base, _ := r.Load(ctx)

	// A push after the repack's snapshot makes a pruning swap stale...
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/dev", New: a}})
	if err := r.ReplacePacks(ctx, base, base.Packs, &PackEntry{ID: "r1"}, true); err != ErrStale {
		t.Fatalf("prune over a newer push: %v", err)
	}
	// ...but not a non-pruning one, which keeps every object.
	base2, _ := r.Load(ctx)
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/x", New: a}})
	if err := r.ReplacePacks(ctx, base2, base2.Packs, &PackEntry{ID: "r1"}, false); err != nil {
		t.Fatalf("keep-all repack over a newer push: %v", err)
	}

	// A prune bumps the generation; a push listed before it is refused.
	base3, _ := r.Load(ctx)
	if err := r.ReplacePacks(ctx, base3, base3.Packs, &PackEntry{ID: "r2"}, true); err != nil {
		t.Fatal(err)
	}
	res, _ := r.Push(ctx, base3.Gen, &PackEntry{ID: "p9"}, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}})
	if res[0].Err != "fetch first" {
		t.Fatalf("push listed before a prune: %v", res)
	}
	st, _ := r.Load(ctx)
	if st.Gen != base3.Gen+1 || st.Refs["refs/heads/main"].OID != a {
		t.Fatalf("state: %+v", st)
	}
	res, _ = r.Push(ctx, st.Gen, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}})
	if res[0].Err != "" {
		t.Fatalf("push listed after the prune: %v", res)
	}
}

func TestNamesAndPackInUse(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, &PackEntry{ID: "shared"}, []RefUpdate{{Name: "refs/heads/main", New: a}})
	o := &Repo{Name: "bob/fork", KV: r.KV, Blobs: r.Blobs}
	o.Push(ctx, 0, &PackEntry{ID: "shared"}, []RefUpdate{{Name: "refs/heads/HEAD", New: a}})
	names, err := Names(ctx, r.KV)
	if err != nil || len(names) != 2 || names[0] != "alice/hello" || names[1] != "bob/fork" {
		t.Fatalf("names: %v %v", names, err)
	}
	if in, _ := PackInUse(ctx, r.KV, "shared"); !in {
		t.Fatal("shared pack not in use")
	}
	if in, _ := PackInUse(ctx, r.KV, "other"); in {
		t.Fatal("unknown pack in use")
	}
}

// hashCodec hides ref names behind a hash, as a private repository's
// codec does; it does not seal values.
type hashCodec struct{}

func (hashCodec) Seal(_ string, v []byte) ([]byte, error) { return v, nil }
func (hashCodec) Open(_ string, v []byte) ([]byte, error) { return v, nil }
func (hashCodec) Name(ref string) string                  { return fmt.Sprintf("%x", sha256.Sum256([]byte(ref))) }

// Issue #41: a ref cannot sit beside its own name's parent, as in git
// (refs/heads/topic and refs/heads/topic/sub): either order, in one push or
// two, with names in the clear or hidden. Deleting the other one first, in
// the same push, makes room.
func TestRefNameConflicts(t *testing.T) {
	for _, codec := range []Codec{nil, hashCodec{}} {
		t.Run(fmt.Sprintf("codec=%v", codec != nil), func(t *testing.T) {
			ctx := context.Background()
			r := newRepo(t)
			r.Codec = codec
			push := func(us ...RefUpdate) []Result {
				t.Helper()
				res, err := r.Push(ctx, 0, nil, us)
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			if res := push(RefUpdate{Name: "refs/heads/topic", New: a}); res[0].Err != "" {
				t.Fatal(res)
			}
			if res := push(RefUpdate{Name: "refs/heads/topic/sub", New: a}); res[0].Err != "ref conflicts with refs/heads/topic" {
				t.Fatalf("below an existing ref: %v", res)
			}
			if res := push(RefUpdate{Name: "refs/heads/x/y/z", New: a}); res[0].Err != "" {
				t.Fatal(res)
			}
			if res := push(RefUpdate{Name: "refs/heads/x", New: a}); res[0].Err != "ref conflicts with refs/heads/x/y/z" {
				t.Fatalf("above an existing ref: %v", res)
			}
			if res := push(RefUpdate{Name: "refs/heads/x/y", New: a}); res[0].Err != "ref conflicts with refs/heads/x/y/z" {
				t.Fatalf("between: %v", res)
			}
			if res := push(RefUpdate{Name: "refs/heads/n", New: a}, RefUpdate{Name: "refs/heads/n/m", New: a}); res[0].Err != "" || res[1].Err != "ref conflicts with refs/heads/n" {
				t.Fatalf("in one push: %v", res)
			}
			if res := push(RefUpdate{Name: "refs/heads/topic", Old: a}, RefUpdate{Name: "refs/heads/topic/sub", New: b}); res[0].Err != "" || res[1].Err != "" {
				t.Fatalf("delete then create: %v", res)
			}
			// Names that only share a prefix do not conflict.
			if res := push(RefUpdate{Name: "refs/heads/topical", New: a}, RefUpdate{Name: "refs/tags/topic", New: a}); res[0].Err != "" || res[1].Err != "" {
				t.Fatalf("shared prefixes: %v", res)
			}
			st, _ := r.Load(ctx)
			if _, ok := st.Refs["refs/heads/topic"]; ok || st.Refs["refs/heads/topic/sub"].OID != b {
				t.Fatalf("refs: %v", st.Refs)
			}
		})
	}
}

// Issue #43: a leased forced update keeps the compare-and-swap on Old, so
// it is refused ("stale info") once the ref moved, unlike a plain force.
func TestLeasedForce(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: a}})
	r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}}) // moved meanwhile
	res, _ := r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: c, Force: true, Lease: true}})
	if res[0].Err != "stale info" {
		t.Fatalf("a stale lease: %v", res)
	}
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: b, New: c, Force: true, Lease: true}})
	if res[0].Err != "" {
		t.Fatalf("a current lease: %v", res)
	}
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/new", New: a, Force: true, Lease: true}})
	if res[0].Err != "" {
		t.Fatalf("a lease that the ref is absent: %v", res)
	}
	res, _ = r.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b, Force: true}})
	if res[0].Err != "" {
		t.Fatalf("a plain force: %v", res)
	}
}

// Issue #42: a repository with tags only (no HEAD, and in direct mode no
// ACL) is listed, so repack -all reaches it; one whose refs and packs are
// all gone is not.
func TestNamesTagOnly(t *testing.T) {
	ctx := context.Background()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tags := &Repo{Name: "ns/tags", KV: s.Default(), Blobs: s}
	tags.Push(ctx, 0, &PackEntry{ID: "p1"}, []RefUpdate{{Name: "refs/tags/v1", New: a}})
	gone := &Repo{Name: "ns/gone", KV: s.Default(), Blobs: s}
	gone.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/tags/v1", New: a}})
	gone.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/tags/v1", Old: a}})
	names, err := Names(ctx, s.Default())
	if err != nil || !slices.Contains(names, "ns/tags") || slices.Contains(names, "ns/gone") {
		t.Fatalf("names: %v %v", names, err)
	}
}

// commitFirstKV commits fn's push the first time a transaction starts:
// another push landing just as this one begins.
type commitFirstKV struct {
	store.KV
	done bool
	fn   func()
}

func (k *commitFirstKV) Update(ctx context.Context, fn func(store.Tx) error) error {
	if !k.done {
		k.done = true
		k.fn()
	}
	return k.KV.Update(ctx, fn)
}

// #41, follow-up: a push creating refs/heads/topic, while another commits
// refs/heads/topic/sub, sees it: the refs are listed in the transaction.
func TestRefConflictWithConcurrentPush(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	other := *r
	racer := *r
	racer.KV = &commitFirstKV{KV: r.KV, fn: func() {
		if res, err := other.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/topic/sub", New: a}}); err != nil || res[0].Err != "" {
			t.Errorf("the other push: %v %v", res, err)
		}
	}}
	res, err := racer.Push(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/topic", New: a}})
	if err != nil || res[0].Err != "ref conflicts with refs/heads/topic/sub" {
		t.Fatalf("a push racing a conflicting one: %v %v", res, err)
	}
}

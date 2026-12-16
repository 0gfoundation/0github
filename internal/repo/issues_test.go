package repo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
)

// recordingKV records the keys every read outside a transaction returned.
type recordingKV struct {
	store.KV
	mu   sync.Mutex
	keys []string
}

func (k *recordingKV) Read(ctx context.Context, key []byte) ([]byte, bool, error) {
	v, found, err := k.KV.Read(ctx, key)
	if found {
		k.note(string(key))
	}
	return v, found, err
}

func (k *recordingKV) Scan(ctx context.Context, prefix []byte) ([]store.KeyValue, error) {
	kvs, err := k.KV.Scan(ctx, prefix)
	for _, kv := range kvs {
		k.note(string(kv.Key))
	}
	return kvs, err
}

func (k *recordingKV) note(key string) {
	k.mu.Lock()
	k.keys = append(k.keys, key)
	k.mu.Unlock()
}

func allow(store.Tx) error { return nil }

// Issue #38: opening issue 1 reads its own record and timeline, not those
// of issues 10, 100... whose keys it prefixes.
func TestIssueReadsOnlyItsOwnKeys(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	rec := &recordingKV{KV: r.KV}
	r.KV = rec
	for i := 1; i <= 100; i++ {
		if _, err := r.OpenIssue(ctx, a, "issue", strings.Repeat("body ", 100), allow); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{1, 10, 100} {
		r.UpdateIssue(ctx, n, func(store.Tx, *Issue) ([]IssueEvent, error) {
			return []IssueEvent{{Kind: EventComment, Author: a, Body: "c"}}, nil
		})
	}
	rec.keys = nil
	is, evs, err := r.Issue(ctx, 1)
	if err != nil || is.N != 1 || len(evs) != 1 {
		t.Fatalf("%+v %+v %v", is, evs, err)
	}
	want := map[string]bool{string(r.issueKey(1)): true, string(r.eventKey(1, 1)): true}
	for _, k := range rec.keys {
		if !want[k] {
			t.Fatalf("opening issue 1 read %s (all: %v)", k, rec.keys)
		}
	}
	rec.keys = nil
	if ix, err := r.IssueCounts(ctx); err != nil || ix.Last != 100 || len(rec.keys) != 1 {
		t.Fatalf("counts %+v %v, read %v", ix, err, rec.keys)
	}
	if _, _, err := r.Issue(ctx, 101); !errors.Is(err, ErrNoIssue) {
		t.Fatalf("issue 101: %v", err)
	}
}

// Guard runs in every transaction that writes, and its refusal leaves
// nothing written.
func TestGuardRefusesEveryWrite(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	if _, err := r.Push(ctx, 0, &PackEntry{ID: "p1"}, []RefUpdate{{Name: "refs/heads/main", New: a}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.OpenIssue(ctx, a, "t", "", allow); err != nil {
		t.Fatal(err)
	}
	before, _ := r.KV.Scan(ctx, nil)
	no := errors.New("refused")
	r.Guard = func(context.Context, store.Tx) error { return no }
	st, _ := r.Load(ctx)
	writes := map[string]error{}
	_, writes["push"] = r.Push(ctx, st.Gen, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}})
	_, writes["open issue"] = r.OpenIssue(ctx, a, "t2", "", allow)
	writes["update issue"] = r.UpdateIssue(ctx, 1, func(store.Tx, *Issue) ([]IssueEvent, error) { return nil, nil })
	writes["replace packs"] = r.ReplacePacks(ctx, st, nil, &PackEntry{ID: "p2"}, false)
	writes["forget"] = r.Forget(ctx, "p1")
	for what, err := range writes {
		if !errors.Is(err, no) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if after, _ := r.KV.Scan(ctx, nil); len(after) != len(before) {
		t.Fatalf("a refused write changed the store: %d keys, then %d", len(before), len(after))
	}
}

// writeBetweenKV runs fn once, after the first Read of an issue key and
// before the timeline's Scan: a write landing between the two reads.
type writeBetweenKV struct {
	store.KV
	once sync.Once
	fn   func()
	read bool
}

func (k *writeBetweenKV) Read(ctx context.Context, key []byte) ([]byte, bool, error) {
	k.read = true
	return k.KV.Read(ctx, key)
}

func (k *writeBetweenKV) Scan(ctx context.Context, prefix []byte) ([]store.KeyValue, error) {
	if k.read {
		k.once.Do(k.fn)
	}
	return k.KV.Scan(ctx, prefix)
}

// Issue #61: a comment committed between the read of an issue and the
// scan of its timeline does not mix the two: the issue is read again, and
// its Seq is its timeline's last entry.
func TestIssueReadConsistent(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	n, err := r.OpenIssue(ctx, a, "issue", "body", allow)
	if err != nil {
		t.Fatal(err)
	}
	comment := func() {
		err := r.UpdateIssue(ctx, n, func(tx store.Tx, is *Issue) ([]IssueEvent, error) {
			return []IssueEvent{{Kind: EventComment, Author: a, Body: "hi"}}, nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	comment()
	kv := &writeBetweenKV{KV: r.KV, fn: comment}
	reader := *r
	reader.KV = kv
	is, evs, err := reader.Issue(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || is.Seq != evs[len(evs)-1].Seq {
		t.Fatalf("issue Seq %d with %d events (last %d)", is.Seq, len(evs), evs[len(evs)-1].Seq)
	}
}

// scanHookKV runs fn before every Scan of an issue's timeline.
type scanHookKV struct {
	store.KV
	fn func()
}

func (k *scanHookKV) Scan(ctx context.Context, prefix []byte) ([]store.KeyValue, error) {
	k.fn()
	return k.KV.Scan(ctx, prefix)
}

// #61, follow-up: an issue that changes between every read is reported
// busy rather than returned mixed; an edit that adds no entry (the body,
// a comment) is caught too, and a read after it is consistent.
func TestIssueReadSeesOneRevision(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	n, err := r.OpenIssue(ctx, a, "issue", "body", allow)
	if err != nil {
		t.Fatal(err)
	}
	comment := func() {
		r.UpdateIssue(ctx, n, func(tx store.Tx, is *Issue) ([]IssueEvent, error) {
			return []IssueEvent{{Kind: EventComment, Author: a, Body: "hi"}}, nil
		})
	}
	reader := *r
	reader.KV = &scanHookKV{KV: r.KV, fn: comment}
	if _, _, err := reader.Issue(ctx, n); !errors.Is(err, ErrIssueBusy) {
		t.Fatalf("an issue changing at every read: %v", err)
	}

	// A body edit, then a comment edit, between the reads: no entry is
	// added, yet the read is redone and comes out whole.
	edits := 0
	reader.KV = &scanHookKV{KV: r.KV, fn: func() {
		switch edits {
		case 0:
			r.UpdateIssue(ctx, n, func(tx store.Tx, is *Issue) ([]IssueEvent, error) { is.Body = "new body"; return nil, nil })
		case 1:
			r.UpdateEvent(ctx, n, 1, func(tx store.Tx, is *Issue, e *IssueEvent) error { e.Body = "edited"; return nil })
		}
		edits++
	}}
	is, evs, err := reader.Issue(ctx, n)
	if err != nil || is.Body != "new body" || evs[0].Body != "edited" {
		t.Fatalf("after edits between reads: %+v %+v %v", is, evs, err)
	}
}

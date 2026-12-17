package org

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

func reserved(t *testing.T, name string) (Registry, context.Context) {
	t.Helper()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := Registry{Streams: s, ID: store.StreamID{1}}
	if err := g.Create(ctx, Record{Name: name, Account: "acct-" + name, Created: 1}, MemberRec{User: "0x00000000000000000000000000000000000000a1"}); err != nil {
		t.Fatal(err)
	}
	return g, ctx
}

// #104: a set-up taken for gone, whose replacement failed and cleared
// Made, finishes late with its own stream: the bound stream leaves
// Superseded, and the unrelated superseded candidates (an earlier set-up
// and B, recorded when its failure cleared Made) stay.
func TestLateSetUpReclaimsSuperseded(t *testing.T) {
	g, ctx := reserved(t, "erin")
	old := store.StreamID{0xee}
	a, b := store.StreamID{0xaa}, store.StreamID{0xbb}
	// An earlier set-up, superseded by A.
	if err := g.Made(ctx, "erin", old, store.StreamID{}, 1); err != nil {
		t.Fatal(err)
	}
	if err := g.Made(ctx, "erin", a, old, 2); err != nil {
		t.Fatal(err)
	}
	// B takes A for gone.
	if err := g.Made(ctx, "erin", b, a, 3); err != nil {
		t.Fatal(err)
	}
	if r, _ := g.Lookup(ctx, "erin"); r.Made != b || !slices.Contains(r.Superseded, a) || !slices.Contains(r.Superseded, old) {
		t.Fatalf("after the takeover: %+v", r)
	}
	// While B is recorded, A does not bind.
	if _, err := g.SetUp(ctx, "erin", a, 4); !errors.Is(err, ErrMadeChanged) {
		t.Fatalf("A binding over B: %v", err)
	}
	// B fails definitively: its record goes.
	if err := g.Made(ctx, "erin", store.StreamID{}, b, 5); err != nil {
		t.Fatal(err)
	}
	// A finishes late.
	out, err := g.SetUp(ctx, "erin", a, 6)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := g.Lookup(ctx, "erin")
	for _, got := range []*Record{out, r} {
		if got.Stream != a || !got.Made.IsZero() || slices.Contains(got.Superseded, a) || !slices.Equal(got.Superseded, []store.StreamID{old, b}) {
			t.Fatalf("after the late set-up: %+v", got)
		}
	}
}

// A set-up whose creation failed definitively (Made cleared) is retried
// with a fresh stream, which binds; the failed candidate stays recorded
// as superseded (the clear records it, in case 0G only answered late).
func TestSetUpRetryAfterFailure(t *testing.T) {
	g, ctx := reserved(t, "dave")
	a, c := store.StreamID{0xaa}, store.StreamID{0xcc}
	if err := g.Made(ctx, "dave", a, store.StreamID{}, 1); err != nil {
		t.Fatal(err)
	}
	if err := g.Made(ctx, "dave", store.StreamID{}, a, 2); err != nil {
		t.Fatal(err)
	}
	if err := g.Made(ctx, "dave", c, store.StreamID{}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := g.SetUp(ctx, "dave", c, 4); err != nil {
		t.Fatal(err)
	}
	if r, _ := g.Lookup(ctx, "dave"); r.Stream != c || !slices.Equal(r.Superseded, []store.StreamID{a}) {
		t.Fatalf("after the retry: %+v", r)
	}
}

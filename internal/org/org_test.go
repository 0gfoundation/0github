package org

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

// Read reads one key: "org/a" is not "org/ab".
func TestReadIsExact(t *testing.T) {
	s, _ := local.Open(t.TempDir())
	ctx := context.Background()
	id := store.StreamID{7}
	s.Update(ctx, func(tx store.MultiTx) error {
		return tx.Put(id, []byte("org/ab"), []byte(`{"name":"ab"}`))
	})
	var r Record
	if found, err := Read(ctx, s, id, "org/a", &r); err != nil || found {
		t.Fatalf("org/a: %v %v %+v", found, err, r)
	}
	if found, err := Read(ctx, s, id, "org/ab", &r); err != nil || !found || r.Name != "ab" {
		t.Fatalf("org/ab: %v %v %+v", found, err, r)
	}
	s.Update(ctx, func(tx store.MultiTx) error { return tx.Put(id, []byte("org/bad"), []byte("{")) })
	if _, err := Read(ctx, s, id, "org/bad", &r); err == nil {
		t.Fatal("a bad record read")
	}
}

// moveOnMiss moves a name index entry from old to new (as a re-seal
// finishing does, in one commit) the first time new is read and missed:
// that lookup straddles the move.
type moveOnMiss struct {
	store.Streams
	old, new []byte
	moved    bool
}

func (m *moveOnMiss) Read(ctx context.Context, s store.StreamID, key []byte) ([]byte, bool, error) {
	v, found, err := m.Streams.Read(ctx, s, key)
	if !m.moved && string(key) == string(m.new) && !found && err == nil {
		m.moved = true
		m.Streams.Update(ctx, func(tx store.MultiTx) error {
			old, _, _ := tx.Get(ctx, s, m.old)
			tx.Delete(s, m.old)
			return tx.Put(s, m.new, old)
		})
	}
	return v, found, err
}

// Review of #87: a lookup that straddles a re-seal's move of the name
// index (missing the new name before it is there, and the old one after it
// went) still finds the repository: a miss there would show it empty.
func TestFindRepoAcrossNameMove(t *testing.T) {
	s, _ := local.Open(t.TempDir())
	ctx := context.Background()
	id := store.StreamID{7}
	hNew := func(n string) string { return "new-" + n }
	hOld := func(n string) string { return "old-" + n }
	s.Update(ctx, func(tx store.MultiTx) error {
		tx.Put(id, []byte("name/~old-app"), []byte(`"r1"`))
		return tx.Put(id, []byte("repo/r1"), []byte(`{"id":"r1","visibility":"private"}`))
	})
	m := &moveOnMiss{Streams: s, old: []byte("name/~old-app"), new: []byte("name/~new-app")}
	rec := Record{Name: "acme", Stream: id}
	rr, err := FindRepo(ctx, m, rec, "app", []func(string) string{hNew, hOld})
	if err != nil || rr.ID != "r1" {
		t.Fatalf("a lookup across the move: %+v %v", rr, err)
	}
	if !m.moved {
		t.Fatal("the lookup did not straddle the move")
	}
	if _, err := FindRepo(ctx, s, rec, "none", []func(string) string{hNew, hOld}); !errors.Is(err, ErrNoRepo) {
		t.Fatalf("a repository that is not there: %v", err)
	}
}

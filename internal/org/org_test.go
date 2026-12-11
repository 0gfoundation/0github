package org

import (
	"context"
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

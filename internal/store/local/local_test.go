package local

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
)

// Transactions from many goroutines and two Stores on one directory (two
// processes, as a gateway and a helper are) are serializable: no
// increment is lost.
func TestConcurrentUpdatesSerialize(t *testing.T) {
	dir := t.TempDir()
	s1, _ := Open(dir)
	s2, _ := Open(dir)
	ctx := context.Background()
	const n = 25
	var wg sync.WaitGroup
	for _, s := range []*Store{s1, s2} {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := s.Default().Update(ctx, func(tx store.Tx) error {
					v, _, err := tx.Get(ctx, []byte("count"))
					if err != nil {
						return err
					}
					c, _ := strconv.Atoi(string(v))
					return tx.Put([]byte("count"), []byte(strconv.Itoa(c+1)))
				})
				if err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	if v, _, _ := s1.Default().Read(ctx, []byte("count")); string(v) != strconv.Itoa(2*n) {
		t.Fatalf("count %s, want %d", v, 2*n)
	}
}

// A transaction that fails writes nothing, its earlier writes included.
func TestFailedUpdateWritesNothing(t *testing.T) {
	s, _ := Open(t.TempDir())
	ctx := context.Background()
	kv := s.Default()
	kv.Update(ctx, func(tx store.Tx) error { return tx.Put([]byte("a"), []byte("1")) })
	boom := errors.New("boom")
	err := kv.Update(ctx, func(tx store.Tx) error {
		tx.Put([]byte("a"), []byte("2"))
		tx.Put([]byte("b"), []byte("2"))
		tx.Delete([]byte("a"))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if v, found, _ := kv.Read(ctx, []byte("a")); !found || string(v) != "1" {
		t.Fatalf("a = %q %v", v, found)
	}
	if _, found, _ := kv.Read(ctx, []byte("b")); found {
		t.Fatal("b was written")
	}
}

// Read is one key, not a prefix; a transaction sees its own writes.
func TestReadIsExact(t *testing.T) {
	s, _ := Open(t.TempDir())
	ctx := context.Background()
	kv := s.Default()
	kv.Update(ctx, func(tx store.Tx) error {
		tx.Put([]byte("n/10"), []byte("ten"))
		if v, found, _ := tx.Get(ctx, []byte("n/10")); !found || string(v) != "ten" {
			t.Errorf("own write: %q %v", v, found)
		}
		return nil
	})
	if _, found, _ := kv.Read(ctx, []byte("n/1")); found {
		t.Fatal("n/1 found from n/10")
	}
	if v, found, _ := kv.Read(ctx, []byte("n/10")); !found || string(v) != "ten" {
		t.Fatalf("n/10 = %q %v", v, found)
	}
	other := store.On(s, store.StreamID{1})
	if _, found, _ := other.Read(ctx, []byte("n/10")); found {
		t.Fatal("streams share keys")
	}
}

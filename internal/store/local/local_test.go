package local

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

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

// Issue #49: a Delete that runs while a Put has placed the blob's file
// and not yet recorded its upload leaves the two together: it waits for
// the Put, then takes out both the record and the file. (Before, it took
// out the earlier record, the Put recorded its upload, and the Delete
// then removed the file: recorded, but gone.)
func TestDeleteDuringPut(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k, _ := crypto.GenerateKey()
	path := filepath.Join(t.TempDir(), "blob")
	os.WriteFile(path, []byte("content"), 0o644)
	id, err := s.As(k).Put(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	racer := *s
	racer.putPlaced = func() {
		go func() { deleted <- s.As(k).Delete(ctx, id) }()
		select { // give the Delete time to run, if nothing holds it
		case err := <-deleted:
			deleted <- err
		case <-time.After(200 * time.Millisecond):
		}
	}
	if _, err := racer.As(k).Put(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	// The record itself (Uploaders hides it when the file is gone).
	var up []string
	s.layout(func(d *layoutData) (bool, error) { up = d.Uploads[id]; return false, nil })
	_, statErr := os.Stat(s.blobPath(id))
	if (len(up) > 0) != (statErr == nil) {
		t.Fatalf("recorded uploaders %v, file: %v", up, statErr)
	}
}

// Issue #49, follow-up: a delete without a key (the blob outright) takes
// out its uploaders too, so none comes back with a later upload; a delete
// whose record cannot be written leaves the file, as the record stands.
func TestDeleteKeepsFileAndRecordTogether(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, _ := Open(dir)
	keyless, _ := Open(dir)
	ka, _ := crypto.GenerateKey()
	kb, _ := crypto.GenerateKey()
	path := filepath.Join(t.TempDir(), "blob")
	os.WriteFile(path, []byte("content"), 0o644)
	id, _ := s.As(ka).Put(ctx, path)
	if err := keyless.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	s.As(kb).Put(ctx, path)
	if up, _ := s.Uploaders(ctx, id); len(up) != 1 || up[0] != addrOf(kb) {
		t.Fatalf("uploaders after a keyless delete and a new upload: %v", up)
	}

	// The record cannot be written (its temporary file is a directory).
	os.Mkdir(filepath.Join(dir, "layout.json.tmp"), 0o755)
	if err := s.As(kb).Delete(ctx, id); err == nil {
		t.Fatal("a delete whose record failed succeeded")
	}
	os.Remove(filepath.Join(dir, "layout.json.tmp"))
	var up []string
	s.layout(func(d *layoutData) (bool, error) { up = d.Uploads[id]; return false, nil })
	if _, err := os.Stat(s.blobPath(id)); err != nil || len(up) != 1 {
		t.Fatalf("after a failed delete: file %v, record %v", err, up)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "blobs", ".del-*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func addrOf(k *ecdsa.PrivateKey) string { return crypto.PubkeyToAddress(k.PublicKey).Hex() }

// Review of #49: a first upload whose record cannot be written leaves no
// file behind (readable, with no uploader to delete it); another upload's
// record failing leaves the stored copy, as its record stands.
func TestFailedPutRollsBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, _ := Open(dir)
	ka, _ := crypto.GenerateKey()
	kb, _ := crypto.GenerateKey()
	path := filepath.Join(t.TempDir(), "blob")
	os.WriteFile(path, []byte("first upload"), 0o644)
	os.Mkdir(filepath.Join(dir, "layout.json.tmp"), 0o755)
	id, err := s.As(ka).Put(ctx, path)
	if err == nil {
		t.Fatal("a put whose record failed succeeded")
	}
	os.Remove(filepath.Join(dir, "layout.json.tmp"))
	if _, err := os.Stat(s.blobPath(id)); !os.IsNotExist(err) {
		t.Fatalf("the file of a failed first upload: %v", err)
	}

	if _, err := s.As(ka).Put(ctx, path); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(dir, "layout.json.tmp"), 0o755)
	if _, err := s.As(kb).Put(ctx, path); err == nil {
		t.Fatal("a second uploader's failed record succeeded")
	}
	os.Remove(filepath.Join(dir, "layout.json.tmp"))
	var b bytes.Buffer
	if err := s.Get(ctx, id, &b); err != nil || b.String() != "first upload" {
		t.Fatalf("the stored copy after another's failed upload: %q %v", b.String(), err)
	}
	if up, _ := s.Uploaders(ctx, id); len(up) != 1 || up[0] != addrOf(ka) {
		t.Fatalf("uploaders: %v", up)
	}
}

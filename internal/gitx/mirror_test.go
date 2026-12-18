package gitx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// indexCacheMirror makes a mirror of one pack, and returns it, the pack's
// index and a check that reports how many indexes it hashed and what it
// logged. Verifications of just-written files are trusted, so the test
// need not wait out indexRacyWindow.
func indexCacheMirror(t *testing.T) (*Git, string, func() (int64, string)) {
	t.Helper()
	old := indexRacyWindow
	indexRacyWindow = 0
	t.Cleanup(func() { indexRacyWindow = old })
	src, oids := repoWith(t, 2)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	packs, _ := bare.Packs()
	idx := strings.TrimSuffix(packs[0], ".pack") + ".idx"
	check := func() (int64, string) {
		t.Helper()
		var log strings.Builder
		logf := func(f string, a ...any) { fmt.Fprintf(&log, f+"\n", a...) }
		before := indexHashes.Load()
		if err := bare.MirrorConnected(oids[1:], logf); err != nil {
			t.Fatal(err)
		}
		return indexHashes.Load() - before, log.String()
	}
	return bare, idx, check
}

// tick lets the filesystem's timestamp clock move on, so that a change
// gets a ctime other than the one recorded.
func tick() { time.Sleep(50 * time.Millisecond) }

// Issue #99: an unchanged index is not hashed again.
func TestMirrorIndexCacheSkipsHash(t *testing.T) {
	bare, _, check := indexCacheMirror(t)
	if n, _ := check(); n != 1 {
		t.Fatalf("cold check hashed %d indexes, want 1", n)
	}
	if n, log := check(); n != 0 || log != "" {
		t.Fatalf("warm check hashed %d indexes (log %q), want 0", n, log)
	}
	ents, _ := os.ReadDir(bare.Dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".0g-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
	for _, f := range []string{mirrorTipsFile, mirrorIndexCacheFile} {
		if _, err := os.Stat(filepath.Join(bare.Dir, f)); err != nil {
			t.Fatal(err)
		}
	}
}

// A verification made right after the file changed is not reused: a
// second change in the same timestamp tick would keep the ctime.
func TestMirrorIndexCacheDistrustsRacyEntry(t *testing.T) {
	_, _, check := indexCacheMirror(t)
	indexRacyWindow = time.Hour
	check()
	if n, _ := check(); n != 1 {
		t.Fatalf("check after a racy verification hashed %d indexes, want 1", n)
	}
}

func TestMirrorIndexCacheSizeChange(t *testing.T) {
	_, idx, check := indexCacheMirror(t)
	check()
	tick()
	os.Chmod(idx, 0o644)
	f, err := os.OpenFile(idx, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte{0})
	f.Close()
	if _, log := check(); !strings.Contains(log, "reindexing") {
		t.Fatalf("a grown index was not reindexed; log %q", log)
	}
	if n, _ := check(); n != 0 {
		t.Fatalf("check after the repair hashed %d indexes, want 0", n)
	}
}

// A same-size edit with its mtime put back still changes the ctime.
func TestMirrorIndexCacheEditWithMtimeRestored(t *testing.T) {
	_, idx, check := indexCacheMirror(t)
	check()
	fi, err := os.Stat(idx)
	if err != nil {
		t.Fatal(err)
	}
	tick()
	os.Chmod(idx, fi.Mode().Perm()|0o200)
	f, err := os.OpenFile(idx, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	r, _ := os.Open(idx)
	r.ReadAt(b, 600)
	r.Close()
	f.WriteAt([]byte{b[0] ^ 0xff}, 600)
	f.Close()
	os.Chmod(idx, fi.Mode().Perm())
	if err := os.Chtimes(idx, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.Stat(idx); now.Size() != fi.Size() || !now.ModTime().Equal(fi.ModTime()) {
		t.Fatal("setup: size or mtime changed")
	}
	if _, log := check(); !strings.Contains(log, "bad pack index checksum") || !strings.Contains(log, "reindexing") {
		t.Fatalf("an edited index was not reindexed; log %q", log)
	}
}

// A file put in the index's place is a new inode, even with the same
// size, mtime and content.
func TestMirrorIndexCacheReplacedFile(t *testing.T) {
	_, idx, check := indexCacheMirror(t)
	check()
	fi, err := os.Stat(idx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	tmp := idx + ".tmp"
	if err := os.WriteFile(tmp, b, fi.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(tmp, fi.ModTime(), fi.ModTime())
	if err := os.Rename(tmp, idx); err != nil {
		t.Fatal(err)
	}
	if n, log := check(); n != 1 || log != "" {
		t.Fatalf("check of a replaced index hashed %d (log %q), want 1", n, log)
	}
	if n, _ := check(); n != 0 {
		t.Fatalf("check after re-verifying hashed %d indexes, want 0", n)
	}
}

// Corruption that keeps all metadata is caught by the periodic full check.
func TestMirrorIndexCacheExpires(t *testing.T) {
	_, _, check := indexCacheMirror(t)
	check()
	old := indexVerifyMaxAge
	indexVerifyMaxAge = 0
	defer func() { indexVerifyMaxAge = old }()
	if n, _ := check(); n != 1 {
		t.Fatalf("check past the expiry hashed %d indexes, want 1", n)
	}
}

// A pack that loses its index loses its cache entry too.
func TestMirrorIndexCacheForgetsMissingIndex(t *testing.T) {
	bare, idx, check := indexCacheMirror(t)
	check()
	os.Remove(idx)
	// Its objects are unreadable now: the walk fails after the indexes.
	bare.MirrorConnected([]string{strings.Repeat("0", 40)}, nil)
	if _, err := os.Stat(filepath.Join(bare.Dir, mirrorIndexCacheFile)); !os.IsNotExist(err) {
		t.Fatalf("cache kept for a missing index: %v", err)
	}
}

// A cache holding JSON null is treated as empty, not as a nil map to
// write into: the index is verified and the cache rebuilt.
func TestMirrorIndexCacheNull(t *testing.T) {
	bare, _, check := indexCacheMirror(t)
	check()
	if err := os.WriteFile(filepath.Join(bare.Dir, mirrorIndexCacheFile), []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, _ := check(); n != 1 {
		t.Fatalf("check with a null cache hashed %d indexes, want 1", n)
	}
	if n, _ := check(); n != 0 {
		t.Fatalf("check after rebuilding the cache hashed %d indexes, want 0", n)
	}
}

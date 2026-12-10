package packsync

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
)

// makePack commits a file in a new repository and packs it.
func makePack(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	run := func(stdin io.Reader, args ...string) []byte {
		c := exec.Command("git", args...)
		c.Dir, c.Stdin = dir, stdin
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		out, err := c.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	run(nil, "init", "-q")
	os.WriteFile(filepath.Join(dir, "f"), []byte("hello\n"), 0o644)
	run(nil, "add", "f")
	run(nil, "commit", "-qm", "c")
	head := strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	return run(strings.NewReader(head+"\n"), "pack-objects", "--revs", "--stdout")
}

// Downloading a merged pack stands for the packs it covers, unless it was
// pruned: then a covered pack that is live again must still be fetched.
func TestPrunedCoversNotSeen(t *testing.T) {
	pack := makePack(t)
	get := func(_ context.Context, _ string, w io.Writer) error { _, err := w.Write(pack); return err }
	for _, pruned := range []bool{false, true} {
		g, err := gitx.InitBare(filepath.Join(t.TempDir(), "r.git"), nil)
		if err != nil {
			t.Fatal(err)
		}
		seenFile := filepath.Join(t.TempDir(), "seen")
		merged := repo.PackEntry{ID: "m", Covers: []string{"a", "b"}, Pruned: pruned}
		if err := Sync(context.Background(), g, t.TempDir(), seenFile, []repo.PackEntry{merged}, get, nil); err != nil {
			t.Fatal(err)
		}
		seen := ReadSet(seenFile)
		if !seen["m"] || seen["a"] != !pruned || seen["b"] != !pruned {
			t.Fatalf("pruned %v: seen %v", pruned, seen)
		}
	}
}

// A pack that fails to index leaves nothing in the object store.
func TestFailedIndexLeavesNothing(t *testing.T) {
	gd := filepath.Join(t.TempDir(), "r.git")
	g, err := gitx.InitBare(gd, nil)
	if err != nil {
		t.Fatal(err)
	}
	pack := makePack(t)
	bad := bytes.Clone(pack[:len(pack)/2]) // cut short
	get := func(_ context.Context, _ string, w io.Writer) error { _, err := w.Write(bad); return err }
	for i := 0; i < 3; i++ {
		if err := Sync(context.Background(), g, t.TempDir(), filepath.Join(t.TempDir(), "seen"), []repo.PackEntry{{ID: "p"}}, get, nil); err == nil {
			t.Fatal("a truncated pack was indexed")
		}
	}
	left, _ := filepath.Glob(filepath.Join(gd, "objects", "pack", "*"))
	scratch, _ := filepath.Glob(filepath.Join(gd, "0g-index-*"))
	if len(left)+len(scratch) != 0 {
		t.Fatalf("left behind: %v %v", left, scratch)
	}
	// The whole pack indexes, once.
	for i := 0; i < 2; i++ {
		if err := g.IndexPack(writeTemp(t, pack)); err != nil {
			t.Fatal(err)
		}
	}
	if packs, _ := g.Packs(); len(packs) != 1 {
		t.Fatalf("packs: %v", packs)
	}
}

func writeTemp(t *testing.T, b []byte) string {
	p := filepath.Join(t.TempDir(), "x.pack")
	os.WriteFile(p, b, 0o644)
	return p
}

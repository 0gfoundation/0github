package helper

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repack"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store/local"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// pushCommit packs src's HEAD beyond base into the store and moves main.
func pushCommit(t *testing.T, r *repo.Repo, src, base string) string {
	t.Helper()
	ctx := context.Background()
	g := &gitx.Git{Dir: filepath.Join(src, ".git")}
	head := gitIn(t, src, "rev-parse", "HEAD")
	var haves []string
	if base != "" {
		haves = []string{base}
	}
	path := filepath.Join(t.TempDir(), "p.pack")
	n, err := g.PackObjects(path, []string{head}, haves)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.Blobs.Put(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := r.Load(ctx)
	res, err := r.Push(ctx, st.Gen, &repo.PackEntry{ID: id, Objects: n}, []repo.RefUpdate{{Name: "refs/heads/main", Old: base, New: head}})
	if err != nil || res[0].Err != "" {
		t.Fatalf("push: %v %v", res, err)
	}
	return head
}

// A fetch whose listing names packs a repack has since retired and swept
// lists again and takes the repacked pack.
func TestFetchSurvivesRepackRace(t *testing.T) {
	ctx := context.Background()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &repo.Repo{Name: "race", KV: s.Default(), Blobs: s}
	src := t.TempDir()
	gitIn(t, src, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "f"), []byte("1\n"), 0o644)
	gitIn(t, src, "add", "f")
	gitIn(t, src, "commit", "-qm1")
	c1 := pushCommit(t, r, src, "")
	os.WriteFile(filepath.Join(src, "f"), []byte("2\n"), 0o644)
	gitIn(t, src, "commit", "-qam2")
	c2 := pushCommit(t, r, src, c1)

	dst := filepath.Join(t.TempDir(), "dst.git")
	g, err := gitx.InitBare(dst, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	h := &Helper{RemoteName: "origin", Repo: Direct{r}, Git: g, Log: io.Discard}
	if h.state, err = r.Load(ctx); err != nil { // the stale listing
		t.Fatal(err)
	}
	if len(h.state.Packs) != 2 {
		t.Fatalf("%d packs before the repack", len(h.state.Packs))
	}

	o := repack.Options{Grace: time.Nanosecond}
	if _, err := repack.Repack(ctx, r, o); err != nil {
		t.Fatal(err)
	}
	if sw, err := repack.Sweep(ctx, r, o); err != nil || sw.Deleted != 2 {
		t.Fatalf("sweep: %+v %v", sw, err)
	}

	if err := h.fetch(ctx, []string{c2 + " refs/heads/main"}); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !g.Has(c2) || !g.Has(c1) {
		t.Fatal("fetched clone lacks the commits")
	}
}

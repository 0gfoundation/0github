package repack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

func git(t *testing.T, dir string, args ...string) string {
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

// twoPushes makes a repository on a local store with two commits on main,
// pushed separately: two live packs. It returns the repository and the tip.
func twoPushes(t *testing.T) (*repo.Repo, string) {
	t.Helper()
	ctx := context.Background()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &repo.Repo{Name: "ns/repo", KV: s.Default(), Blobs: s}
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	g := &gitx.Git{Dir: filepath.Join(src, ".git")}
	base := ""
	for i := range 2 {
		os.WriteFile(filepath.Join(src, "f"), []byte(fmt.Sprintf("%d\n", i)), 0o644)
		git(t, src, "add", "f")
		git(t, src, "commit", "-qm", fmt.Sprint(i))
		head := git(t, src, "rev-parse", "HEAD")
		var haves []string
		if base != "" {
			haves = []string{base}
		}
		path := filepath.Join(t.TempDir(), "p.pack")
		n, err := g.PackObjects(path, []string{head}, haves)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.Put(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		st, _ := r.Load(ctx)
		res, err := r.Push(ctx, st.Gen, &repo.PackEntry{ID: id, Objects: n}, []repo.RefUpdate{{Name: "refs/heads/main", Old: base, New: head}})
		if err != nil || res[0].Err != "" {
			t.Fatalf("push: %v %v", res, err)
		}
		base = head
	}
	return r, base
}

// Issue #40: repacking with a scratch folder whose name has glob
// metacharacters merges the packs into one, as with a plain name. A fresh
// clone of what is live reads the tip and passes fsck.
func TestRepackTempDirWithMetacharacters(t *testing.T) {
	for _, name := range []string{"plain", "temp[build]"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, tip := twoPushes(t)
			tmp := filepath.Join(t.TempDir(), name)
			os.Mkdir(tmp, 0o755)
			res, err := Repack(ctx, r, Options{TempDir: tmp, Log: io.Discard})
			if err != nil {
				t.Fatal(err)
			}
			st, _ := r.Load(ctx)
			if res.Pack == nil || len(st.Packs) != 1 || len(st.Retired) != 2 {
				t.Fatalf("after repack: %+v, live %d, retired %d", res, len(st.Packs), len(st.Retired))
			}
			clone, err := gitx.InitBare(filepath.Join(t.TempDir(), "clone.git"), io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range st.Packs {
				var b bytes.Buffer
				if err := r.Blobs.Get(ctx, p.ID, &b); err != nil {
					t.Fatal(err)
				}
				f := filepath.Join(t.TempDir(), "p.pack")
				os.WriteFile(f, b.Bytes(), 0o644)
				if err := clone.IndexPack(f); err != nil {
					t.Fatal(err)
				}
			}
			if err := clone.ConnectedTo([]string{tip}); err != nil {
				t.Fatalf("a fresh clone lacks the tip's history: %v", err)
			}
			if err := clone.SetRefs(map[string]string{"refs/heads/main": tip}); err != nil {
				t.Fatal(err)
			}
			if _, err := clone.Output("fsck", "--no-dangling"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Issue #45: the caller's shell exports another repository's object
// directory. The scratch repository ignores it: the merged pack holds the
// repository's 6 objects only, and the other directory keeps its unrelated
// object, pruning or not.
func TestRepackIgnoresCallersObjectDirectory(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune=%v", prune), func(t *testing.T) {
			ctx := context.Background()
			r, _ := twoPushes(t)
			ext := t.TempDir()
			other := t.TempDir()
			git(t, other, "init", "-q")
			c := exec.Command("git", "hash-object", "-w", "--stdin")
			c.Dir, c.Stdin = other, strings.NewReader("unrelated\n")
			c.Env = append(os.Environ(), "GIT_OBJECT_DIRECTORY="+ext)
			out, err := c.Output()
			if err != nil {
				t.Fatal(err)
			}
			oid := strings.TrimSpace(string(out))
			loose := filepath.Join(ext, oid[:2], oid[2:])
			t.Setenv("GIT_OBJECT_DIRECTORY", ext)
			t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", ext)
			res, err := Repack(ctx, r, Options{Prune: prune, Log: io.Discard})
			if err != nil {
				t.Fatal(err)
			}
			if res.Pack == nil || res.Pack.Objects != 6 {
				t.Fatalf("merged pack: %+v", res.Pack)
			}
			if _, err := os.Stat(loose); err != nil {
				t.Fatalf("the unrelated object is gone from the caller's object directory: %v", err)
			}
			if packs, _ := filepath.Glob(filepath.Join(ext, "pack", "*")); len(packs) != 0 {
				t.Fatalf("packs left in the caller's object directory: %v", packs)
			}
		})
	}
}

// Issue #41: a repository that already holds refs/heads/topic beside
// refs/heads/topic/sub (pushed before they were refused) still repacks.
func TestRepackConflictingRefNames(t *testing.T) {
	ctx := context.Background()
	r, tip := twoPushes(t)
	kvs, _ := r.KV.Scan(ctx, nil)
	var mainKey []byte
	for _, kv := range kvs {
		if strings.HasSuffix(string(kv.Key), "ref/refs/heads/main") {
			mainKey = kv.Key
		}
	}
	if mainKey == nil {
		t.Fatal("no main ref key")
	}
	base := strings.TrimSuffix(string(mainKey), "refs/heads/main")
	err := r.KV.Update(ctx, func(tx store.Tx) error {
		v, _ := json.Marshal(repo.RefEntry{OID: tip})
		tx.Put([]byte(base+"refs/heads/topic"), v)
		return tx.Put([]byte(base+"refs/heads/topic/sub"), v)
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Repack(ctx, r, Options{Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Load(ctx); res.Pack == nil || len(st.Packs) != 1 || len(st.Refs) != 3 {
		t.Fatalf("after repack: %+v %+v", res, st)
	}
}

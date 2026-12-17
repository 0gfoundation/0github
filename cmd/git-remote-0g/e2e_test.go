package main

import (
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/store/local"
)

// harness runs real git with the built helper on PATH, against a local
// directory store.
type harness struct {
	t    *testing.T
	root string
	env  []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	build := exec.Command("go", "build", "-o", bin+"/", ".", "../0git", "../0github-gateway")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	keyFile := filepath.Join(root, "user.key")
	os.WriteFile(keyFile, []byte("4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318\n"), 0o600)
	env := append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_0G_LOCAL_DIR="+filepath.Join(root, "store"),
		"GIT_0G_KEY_FILE="+keyFile,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		// No automatic maintenance: newer git runs it detached after a
		// fetch, and a background repack can remove a pack while a
		// test's fsck reads it ("index not opened").
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	return &harness{t: t, root: root, env: env}
}

func (h *harness) git(dir string, args ...string) string {
	h.t.Helper()
	out, err := h.try(dir, args...)
	if err != nil {
		h.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (h *harness) try(dir string, args ...string) (string, error) {
	c := exec.Command("git", args...)
	c.Dir, c.Env = dir, h.env
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (h *harness) commit(dir, file, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
	h.git(dir, "add", file)
	h.git(dir, "commit", "-qm", "edit "+file)
}

func TestCloneFetchPushRoundTrip(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "README.md", "hello 0G\n")
	h.commit(a, "main.go", "package main\n")
	h.git(a, "tag", "-a", "v0.1", "-m", "first release")
	h.git(a, "remote", "add", "origin", "0g://alice/hello")
	h.git(a, "push", "-q", "-u", "origin", "main", "v0.1")

	// A fresh clone checks out main with both files and the annotated tag.
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/hello", b)
	if got, _ := os.ReadFile(filepath.Join(b, "README.md")); string(got) != "hello 0G\n" {
		t.Fatalf("README in clone: %q", got)
	}
	if h.git(b, "rev-parse", "HEAD") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("clone HEAD differs")
	}
	if h.git(b, "cat-file", "-t", "v0.1") != "tag" {
		t.Fatal("annotated tag lost")
	}

	// b pushes an incremental change; a pulls it.
	h.commit(b, "README.md", "hello 0G, again\n")
	h.git(b, "push", "-q")
	h.git(a, "pull", "-q", "--ff-only", "origin", "main")
	if h.git(a, "rev-parse", "HEAD") != h.git(b, "rev-parse", "HEAD") {
		t.Fatal("pull did not reach b's commit")
	}

	// A stale clone's push is rejected; a force push goes through.
	c := filepath.Join(h.root, "c")
	h.git(h.root, "clone", "-q", "0g://alice/hello", c)
	h.commit(a, "a.txt", "from a\n")
	h.git(a, "push", "-q")
	h.commit(c, "c.txt", "from c\n")
	if out, err := h.try(c, "push"); err == nil || !strings.Contains(out, "rejected") {
		t.Fatalf("stale push was not rejected: %v\n%s", err, out)
	}
	h.git(c, "push", "-q", "--force")
	h.git(a, "fetch", "-q")
	if h.git(a, "rev-parse", "origin/main") != h.git(c, "rev-parse", "HEAD") {
		t.Fatal("force push not visible")
	}

	// Branches can be created and deleted.
	h.git(a, "push", "-q", "origin", "HEAD:refs/heads/feature")
	if !strings.Contains(h.git(a, "ls-remote", "origin"), "refs/heads/feature") {
		t.Fatal("feature branch missing")
	}
	h.git(a, "push", "-q", "origin", ":feature")
	if strings.Contains(h.git(a, "ls-remote", "origin"), "refs/heads/feature") {
		t.Fatal("feature branch not deleted")
	}

	// The repository's objects are all reachable and valid in a clone.
	d := filepath.Join(h.root, "d")
	h.git(h.root, "clone", "-q", "0g://alice/hello", d)
	h.git(d, "fsck", "--strict", "--no-progress")
}

func TestFetchPreservesLocalRefs(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/keep")
	h.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/keep", b)
	const ref = "refs/0g/connected/keep"
	keep := h.git(b, "rev-parse", "HEAD")
	h.git(b, "update-ref", ref, keep)

	h.commit(a, "f", "2\n")
	h.git(a, "push", "-q")
	h.git(b, "fetch", "origin")
	if got, want := h.git(b, "rev-parse", "origin/main"), h.git(a, "rev-parse", "HEAD"); got != want {
		t.Fatalf("fetch reached %s, want %s", got, want)
	}
	if got := h.git(b, "rev-parse", "--verify", ref); got != keep {
		t.Fatalf("fetch moved %s to %s, want %s", ref, got, keep)
	}
}

// A fetch from a linked worktree puts the packs where the whole clone sees
// them (#28).
func TestFetchInLinkedWorktree(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/wt")
	h.git(a, "push", "-q", "-u", "origin", "main")

	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/wt", b)
	wt := filepath.Join(h.root, "wt")
	h.git(b, "worktree", "add", "-q", "-b", "linked", wt)

	h.commit(a, "f", "2\n")
	h.git(a, "push", "-q")
	h.git(wt, "fetch", "-q", "--no-tags", "origin")
	want := h.git(a, "rev-parse", "HEAD")
	if h.git(wt, "rev-parse", "origin/main") != want || h.git(b, "rev-parse", "origin/main") != want {
		t.Fatal("the worktree's fetch did not reach the new commit")
	}
	h.git(b, "fsck", "--strict", "--no-progress")
	h.git(b, "fetch", "-q") // nothing to download again
}

// A clone whose seen file claims packs it does not hold (an older version
// trusted a pruned repack's coverage) still fetches: it downloads every
// pack again (#16).
func TestFetchRecoversFromStaleSeen(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/stale")
	h.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/stale", b)

	h.commit(a, "f", "2\n")
	h.git(a, "push", "-q")
	// b's seen file claims every pack in the store, the new one included.
	blobs, _ := os.ReadDir(filepath.Join(h.root, "store", "blobs"))
	seen, _ := os.OpenFile(filepath.Join(b, ".git", "0g", "origin", "packs"), os.O_APPEND|os.O_WRONLY, 0o644)
	for _, e := range blobs {
		fmt.Fprintln(seen, e.Name())
	}
	seen.Close()

	h.git(b, "fetch", "-q")
	if h.git(b, "rev-parse", "origin/main") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("fetch did not reach the new commit")
	}
}

// blobNames lists the store's blobs.
func (h *harness) blobNames() map[string]bool {
	out := map[string]bool{}
	es, _ := os.ReadDir(filepath.Join(h.root, "store", "blobs"))
	for _, e := range es {
		out[e.Name()] = true
	}
	return out
}

// newBlob is the one blob in after that is not in before.
func newBlob(t *testing.T, before, after map[string]bool) string {
	t.Helper()
	var got []string
	for b := range after {
		if !before[b] {
			got = append(got, b)
		}
	}
	if len(got) != 1 {
		t.Fatalf("new blobs: %v", got)
	}
	return got[0]
}

// Issue #16, follow-up: the seen file claims the pack holding a parent,
// and not the one holding the tip. Fetch downloads the tip's pack, finds
// the history incomplete, and downloads every pack again rather than leave
// git to fail its connectivity check.
func TestFetchRecoversMissingHistory(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/history")
	h.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/history", b)

	before := h.blobNames()
	h.commit(a, "f", "2\n")
	h.git(a, "push", "-q")
	parentPack := newBlob(t, before, h.blobNames())
	h.commit(a, "f", "3\n")
	h.git(a, "push", "-q")

	seen, _ := os.OpenFile(filepath.Join(b, ".git", "0g", "origin", "packs"), os.O_APPEND|os.O_WRONLY, 0o644)
	fmt.Fprintln(seen, parentPack)
	seen.Close()

	h.git(b, "fetch", "-q")
	if h.git(b, "rev-parse", "origin/main") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("fetch did not reach the new commit")
	}
	h.git(b, "fsck", "--no-dangling")
	h.git(b, "log", "--oneline", "origin/main")
}

// Issue #28, follow-up: a fetch into another object store
// (GIT_OBJECT_DIRECTORY) keeps its own record of seen packs, so the clone's
// own store does not skip the packs only the other one got.
func TestFetchIntoAnotherObjectStore(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/stores")
	h.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/stores", b)
	h.commit(a, "f", "2\n")
	h.git(a, "push", "-q")
	second := h.git(a, "rev-parse", "HEAD")

	// Fetch into a separate store that borrows the clone's objects.
	alt := filepath.Join(h.root, "alt-objects")
	os.MkdirAll(filepath.Join(alt, "pack"), 0o755)
	saved := h.env
	h.env = append(append([]string{}, saved...), "GIT_OBJECT_DIRECTORY="+alt, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+filepath.Join(b, ".git", "objects"))
	h.git(b, "fetch", "-q", "origin", "+refs/heads/main:refs/alt/main")
	h.env = saved
	if _, err := h.try(b, "cat-file", "-e", second); err == nil {
		t.Fatal("setup: the commit landed in the clone's own store")
	}
	dirs, _ := filepath.Glob(filepath.Join(b, ".git", "0g", "origin@*"))
	if len(dirs) != 1 {
		t.Fatalf("no record of its own for the other store: %v", dirs)
	}
	h.git(b, "update-ref", "-d", "refs/alt/main")

	// The clone's own fetch downloads the pack the other store got.
	h.commit(a, "f", "3\n")
	h.git(a, "push", "-q")
	h.git(b, "fetch", "-q")
	h.git(b, "cat-file", "-e", second)
	if h.git(b, "rev-parse", "origin/main") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("fetch did not reach the new commit")
	}
	h.git(b, "fsck", "--no-dangling")
}

// Fetches into one clone at once: all succeed, and the clone is sound.
func TestConcurrentFetches(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.git(a, "remote", "add", "origin", "0g://alice/many")
	h.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/many", b)
	for i := range 3 {
		h.commit(a, "f", fmt.Sprintf("more %d\n", i))
		h.git(a, "push", "-q")
	}
	var wg sync.WaitGroup
	outs := make([]string, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each into its own ref, by URL (a remote's name would make
			// git update origin/main in each): git locks a ref one fetch
			// at a time. The packs go into the one object store at once.
			outs[i], errs[i] = h.try(b, "fetch", "-q", "0g://alice/many", fmt.Sprintf("+refs/heads/main:refs/f%d/main", i))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("fetch %d: %v\n%s", i, err, outs[i])
		}
	}
	h.git(b, "fsck", "--no-dangling")
	if h.git(b, "rev-parse", "refs/f3/main") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("a fetch did not reach the tip")
	}
}

func TestPushPolicy(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "1\n")
	h.commit(a, "f", "2\n")
	h.git(a, "tag", "v1")
	h.git(a, "remote", "add", "origin", "0g://p")
	h.git(a, "push", "-q", "-u", "origin", "main", "v1")

	// Rewriting history the clone has is non-fast-forward.
	h.git(a, "reset", "-q", "--hard", "HEAD~1")
	h.commit(a, "g", "other\n")
	if out, err := h.try(a, "push"); err == nil || !strings.Contains(out, "non-fast-forward") {
		t.Fatalf("rewrite was not refused: %v\n%s", err, out)
	}
	// Moving a tag needs force.
	h.git(a, "tag", "-f", "v1")
	if out, err := h.try(a, "push", "origin", "v1"); err == nil || !strings.Contains(out, "already exists") {
		t.Fatalf("tag move was not refused: %v\n%s", err, out)
	}
	h.git(a, "push", "-q", "--force", "origin", "v1")
}

// Two clones push to one branch at once: the KV compare-and-swap lets
// exactly one through, and the loser is told to fetch.
func TestConcurrentPushes(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "base\n")
	h.git(a, "remote", "add", "origin", "0g://race")
	h.git(a, "push", "-q", "-u", "origin", "main")
	const n = 6
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = filepath.Join(h.root, "c"+string(rune('0'+i)))
		h.git(h.root, "clone", "-q", "0g://race", dirs[i])
		h.commit(dirs[i], "f", "from "+dirs[i]+"\n")
	}
	errs := make(chan error, n)
	for _, d := range dirs {
		go func() { _, err := h.try(d, "push", "-q"); errs <- err }()
	}
	ok := 0
	for range dirs {
		if <-errs == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d of %d concurrent pushes succeeded, want 1", ok, n)
	}
	d := filepath.Join(h.root, "d")
	h.git(h.root, "clone", "-q", "0g://race", d)
	h.git(d, "fsck", "--strict", "--no-progress")
}

func TestPushWithoutNewObjects(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.commit(a, "f", "x\n")
	h.git(a, "remote", "add", "origin", "0g://r")
	h.git(a, "push", "-q", "origin", "main")
	// A second ref at the same commit uploads no pack.
	out := h.git(a, "push", "origin", "main:refs/heads/copy")
	if strings.Contains(out, "uploading pack") {
		t.Fatalf("pushed a pack for no new objects:\n%s", out)
	}
	blobs, _ := os.ReadDir(filepath.Join(h.root, "store", "blobs"))
	if len(blobs) != 1 {
		t.Fatalf("%d blobs, want 1", len(blobs))
	}
}

func TestBadURL(t *testing.T) {
	h := newHarness(t)
	if out, err := h.try(h.root, "ls-remote", "0g://../etc"); err == nil || !strings.Contains(out, "bad URL") {
		t.Fatalf("want bad URL: %v\n%s", err, out)
	}
}

func (h *harness) gitOG(args ...string) string {
	h.t.Helper()
	c := exec.Command(filepath.Join(h.root, "bin", "0git"), args...)
	c.Env = h.env
	out, err := c.CombinedOutput()
	if err != nil {
		h.t.Fatalf("0git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (h *harness) blobs() int {
	h.t.Helper()
	e, err := os.ReadDir(filepath.Join(h.root, "store", "blobs"))
	if err != nil {
		h.t.Fatal(err)
	}
	return len(e)
}

func TestRepack(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.git(a, "remote", "add", "origin", "0g://alice/repo")
	for i, f := range []string{"one", "two", "three", "four"} {
		h.commit(a, f, strings.Repeat(f+"\n", 100*(i+1)))
		h.git(a, "push", "-q", "-u", "origin", "main")
	}
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://alice/repo", b)
	if h.blobs() != 4 {
		t.Fatalf("%d blobs before repack, want 4", h.blobs())
	}

	// Four packs become one; the old ones stay until the grace period ends.
	out := h.gitOG("repack", "0g://alice/repo")
	if !strings.Contains(out, "4 pack(s) -> ") || !strings.Contains(out, "within grace 4") {
		t.Fatalf("repack output:\n%s", out)
	}
	if h.blobs() != 5 {
		t.Fatalf("%d blobs after repack, want 5", h.blobs())
	}
	// A repack with one pack left does nothing.
	if out := h.gitOG("repack", "0g://alice/repo"); !strings.Contains(out, "skipped") {
		t.Fatalf("second repack:\n%s", out)
	}

	// A fresh clone downloads one pack.
	c := filepath.Join(h.root, "c")
	if out := h.git(h.root, "clone", "0g://alice/repo", c); strings.Count(out, "downloading pack") != 1 {
		t.Fatalf("fresh clone after repack:\n%s", out)
	}
	h.git(c, "fsck", "--strict", "--no-progress")

	// An existing clone already holds what the repacked pack covers: a
	// fetch takes only the new push.
	h.commit(a, "five", "5\n")
	h.git(a, "push", "-q")
	if out := h.git(b, "pull", "--ff-only"); strings.Count(out, "downloading pack") != 1 {
		t.Fatalf("pull after repack downloaded other than the one new pack:\n%s", out)
	}
	if h.git(b, "rev-parse", "HEAD") != h.git(a, "rev-parse", "HEAD") {
		t.Fatal("pull did not reach a's head")
	}

	// Past the grace period the sweep deletes the four replaced packs:
	// one repacked and one pushed remain.
	h.gitOG("repack", "-min-packs", "99", "-grace", "1ns", "-all")
	if h.blobs() != 2 {
		t.Fatalf("%d blobs after sweep, want 2", h.blobs())
	}
	d := filepath.Join(h.root, "d")
	h.git(h.root, "clone", "-q", "0g://alice/repo", d)
	h.git(d, "fsck", "--strict", "--no-progress")
}

func TestRepackPruneDropsForcePushedObjects(t *testing.T) {
	h := newHarness(t)
	a := filepath.Join(h.root, "a")
	h.git(h.root, "init", "-q", "-b", "main", a)
	h.git(a, "remote", "add", "origin", "0g://leak")
	h.commit(a, "README", "hi\n")
	h.git(a, "push", "-q", "-u", "origin", "main")
	h.commit(a, "secret.env", "API_KEY=hunter2\n")
	secret := h.git(a, "rev-parse", "HEAD:secret.env")
	h.git(a, "push", "-q")

	// Rewrite the leak away and force-push.
	h.git(a, "reset", "-q", "--hard", "HEAD~1")
	h.commit(a, "README", "hi again\n")
	h.git(a, "push", "-q", "--force")

	// Without pruning the leaked blob survives a repack.
	h.gitOG("repack", "-grace", "1ns", "0g://leak")
	b := filepath.Join(h.root, "b")
	h.git(h.root, "clone", "-q", "0g://leak", b)
	if _, err := h.try(b, "cat-file", "-e", secret); err != nil {
		t.Fatal("a keep-all repack dropped an object")
	}

	// A prune drops it.
	h.gitOG("repack", "-prune", "-grace", "1ns", "0g://leak")
	c := filepath.Join(h.root, "c")
	h.git(h.root, "clone", "-q", "0g://leak", c)
	if _, err := h.try(c, "cat-file", "-e", secret); err == nil {
		t.Fatal("pruned repack still serves the force-pushed blob")
	}
	h.git(c, "fsck", "--strict", "--no-progress")
	if h.blobs() != 1 {
		t.Fatalf("%d blobs after prune and sweep, want 1", h.blobs())
	}

	// Clones from before the prune can still push once they list again.
	h.commit(b, "x", "x\n")
	if out, err := h.try(b, "push"); err != nil {
		t.Fatalf("push after prune: %v\n%s", err, out)
	}
}

// startGateway starts the gateway with the harness's key, registered as
// the operator account's principal "gw", which is also its KV principal.
func (h *harness) startGateway(extra ...string) string {
	h.t.Helper()
	k, _ := crypto.HexToECDSA("4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318")
	h.register(k, "acct-operator", "gw")
	addrFile := filepath.Join(h.root, "gateway.addr")
	c := exec.Command(filepath.Join(h.root, "bin", "0github-gateway"),
		append([]string{"-listen", "127.0.0.1:0", "-cache", filepath.Join(h.root, "gwcache"), "-addr-file", addrFile, "-principal", "gw"}, extra...)...)
	c.Env = h.env // the local store, and the gateway's own key
	log, _ := os.Create(filepath.Join(h.root, "gateway.log"))
	c.Stdout, c.Stderr = log, log
	if err := c.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	for range 100 {
		if b, err := os.ReadFile(addrFile); err == nil && len(b) > 0 {
			return "http://" + string(b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatal("gateway did not start")
	return ""
}

// register does what registering a storage key at 0G's account service
// does, on the local store.
func (h *harness) register(k *ecdsa.PrivateKey, account, principal string) {
	h.t.Helper()
	s, err := local.Open(filepath.Join(h.root, "store"))
	if err != nil {
		h.t.Fatal(err)
	}
	if err := s.RegisterKey(addrOf(k), account, principal); err != nil {
		h.t.Fatal(err)
	}
}

// user is a person with a wallet (their 0github identity) and a storage key
// of their organization's 0G account, which uploads, as 0G's relayer would,
// to the local store.
type user struct {
	h      *harness
	wallet string
	env    []string
}

func writeKey(path string, k *ecdsa.PrivateKey) {
	os.WriteFile(path, []byte(hex.EncodeToString(crypto.FromECDSA(k))), 0o600)
}

func (h *harness) newUser(name, gw, account string) *user {
	h.t.Helper()
	w, _ := crypto.GenerateKey()
	sk, _ := crypto.GenerateKey()
	h.register(sk, account, "p-"+name)
	walletFile, keyFile := filepath.Join(h.root, name+".wallet"), filepath.Join(h.root, name+".key")
	writeKey(walletFile, w)
	writeKey(keyFile, sk)
	var env []string
	for _, e := range h.env {
		if !strings.HasPrefix(e, "GIT_0G_KEY_FILE=") {
			env = append(env, e)
		}
	}
	env = append(env, "GIT_0G_GATEWAY="+gw, "GIT_0G_KEY_FILE="+keyFile, "GIT_0G_WALLET_KEY_FILE="+walletFile)
	return &user{h: h, wallet: addrOf(w), env: env}
}

func addrOf(k *ecdsa.PrivateKey) string { return crypto.PubkeyToAddress(k.PublicKey).Hex() }

func (u *user) try(dir string, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Dir, c.Env = dir, u.env
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (u *user) git(dir string, args ...string) string {
	u.h.t.Helper()
	out, err := u.try(dir, "git", args...)
	if err != nil {
		u.h.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (u *user) og(args ...string) string {
	u.h.t.Helper()
	out, err := u.try(u.h.root, filepath.Join(u.h.root, "bin", "0git"), args...)
	if err != nil {
		u.h.t.Fatalf("0git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (u *user) commit(dir, file, content string) {
	u.h.t.Helper()
	os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644)
	u.git(dir, "add", file)
	u.git(dir, "commit", "-qm", "edit "+file)
}

func TestGatewayOrganizations(t *testing.T) {
	h := newHarness(t)
	gw := h.startGateway()
	alice, bob := h.newUser("alice", gw, "acct-acme"), h.newUser("bob", gw, "acct-acme")
	carol := h.newUser("carol", gw, "acct-carol")

	// Alice registers the organization acme, whose account pays, and
	// pushes; anyone may clone a public repository.
	alice.og("org", "create", "acme")
	alice.og("repo", "create", "0g://acme/app")
	a := filepath.Join(h.root, "a")
	alice.git(h.root, "init", "-q", "-b", "main", a)
	alice.commit(a, "README", "app\n")
	alice.git(a, "remote", "add", "origin", "0g://acme/app")
	alice.git(a, "push", "-q", "-u", "origin", "main")
	b := filepath.Join(h.root, "b")
	bob.git(h.root, "clone", "-q", "0g://acme/app", b)

	// Bob may not push until he is a member with a linked key; carol, of
	// another account, may not link a key into acme at all.
	bob.commit(b, "bob.txt", "hi\n")
	if out, err := bob.try(b, "git", "push"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("bob pushed as a non-member: %v\n%s", err, out)
	}
	alice.og("org", "add", "acme", bob.wallet, "member")
	alice.og("org", "add", "acme", carol.wallet, "member")
	bob.og("org", "link", "acme")
	if out, err := carol.try(h.root, filepath.Join(h.root, "bin", "0git"), "org", "link", "acme"); err == nil || !strings.Contains(out, "acct-carol") {
		t.Fatalf("carol linked another account's key: %v\n%s", err, out)
	}
	bob.git(b, "push", "-q")

	// Protected main: bob may fast-forward, not rewrite or delete.
	alice.og("repo", "protect", "0g://acme/app", "refs/heads/main")
	if show := alice.og("repo", "show", "0g://acme/app"); !strings.Contains(show, "protected  refs/heads/main") {
		t.Fatalf("repo show:\n%s", show)
	}
	bob.commit(b, "bob.txt", "hi again\n")
	bob.git(b, "push", "-q")
	bob.git(b, "commit", "-q", "--amend", "-m", "rewritten")
	if out, err := bob.try(b, "git", "push", "--force"); err == nil || !strings.Contains(out, "only admins may rewrite") {
		t.Fatalf("bob rewrote protected main: %v\n%s", err, out)
	}
	if out, err := bob.try(b, "git", "push", "origin", ":main"); err == nil || !strings.Contains(out, "only admins may delete") {
		t.Fatalf("bob deleted protected main: %v\n%s", err, out)
	}
	bob.git(b, "push", "-q", "--force", "origin", "HEAD:refs/heads/bob-wip")
	if show := alice.og("org", "show", "acme"); !strings.Contains(show, "member     "+bob.wallet+" (1 key(s))") || !strings.Contains(show, "acct-acme") {
		t.Fatalf("org show:\n%s", show)
	}

	// A private repository: sealed on the store, readable by members only.
	alice.og("repo", "create", "-private", "0g://acme/secret")
	sdir := filepath.Join(h.root, "s")
	alice.git(h.root, "init", "-q", "-b", "main", sdir)
	alice.commit(sdir, "plan.txt", "the secret plan\n")
	alice.git(sdir, "remote", "add", "origin", "0g://acme/secret")
	alice.git(sdir, "push", "-q", "-u", "origin", "main")
	blobs, _ := filepath.Glob(filepath.Join(h.root, "store", "blobs", "*"))
	for _, f := range blobs {
		if data, _ := os.ReadFile(f); strings.Contains(string(data), "the secret plan") {
			t.Fatalf("plaintext in the store: %s", f)
		}
	}
	bs := filepath.Join(h.root, "bs")
	bob.git(h.root, "clone", "-q", "0g://acme/secret", bs)
	if data, _ := os.ReadFile(filepath.Join(bs, "plan.txt")); string(data) != "the secret plan\n" {
		t.Fatalf("member clone of the private repository: %q", data)
	}
	bob.git(bs, "fsck", "--strict", "--no-progress")
	stranger := h.newUser("dave", gw, "acct-dave")
	ds := filepath.Join(h.root, "ds")
	out, _ := stranger.try(h.root, "git", "clone", "0g://acme/secret", ds)
	if _, err := os.Stat(filepath.Join(ds, "plan.txt")); err == nil {
		t.Fatalf("a stranger cloned the private repository:\n%s", out)
	}

	// Removed, bob is out again; alice still pushes.
	alice.og("org", "remove", "acme", bob.wallet)
	if out, err := bob.try(b, "git", "push", "-q", "origin", "HEAD:refs/heads/late"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("removed bob pushed: %v\n%s", err, out)
	}
	alice.git(a, "pull", "-q", "--ff-only")
	alice.commit(a, "README", "app v2\n")
	alice.git(a, "push", "-q")
	alice.commit(sdir, "plan.txt", "the new plan\n")
	alice.git(sdir, "push", "-q")
	c := filepath.Join(h.root, "c")
	bob.git(h.root, "clone", "-q", "0g://acme/app", c)
	bob.git(c, "fsck", "--strict", "--no-progress")
	if bob.git(c, "rev-parse", "HEAD") != alice.git(a, "rev-parse", "HEAD") {
		t.Fatal("clone does not match alice's head")
	}
	if out, err := bob.try(bs, "git", "pull", "-q"); err == nil {
		t.Fatalf("removed bob pulled the private repository:\n%s", out)
	}
}

// Issue #105: the homepage's quick start, as shown, takes a fresh
// namespace to a first push: the repository is created, the empty clone
// gets a file to commit, and main is pushed whatever git names a new
// branch here.
func TestGatewayQuickStart(t *testing.T) {
	h := newHarness(t)
	gw := h.startGateway()
	ada := h.newUser("ada", gw, "acct-ada")
	ada.env = append(ada.env, "GIT_CONFIG_PARAMETERS='init.defaultBranch=master'")
	ada.og("org", "create", "ada")
	ada.og("repo", "create", "0g://ada/notes")
	ada.og("clone", "ada/notes")
	dir := filepath.Join(h.root, "notes")
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# notes\n"), 0o644)
	ada.git(dir, "add", "README.md")
	ada.git(dir, "commit", "-m", "Ship it")
	if b := ada.git(dir, "symbolic-ref", "--short", "HEAD"); b != "master" {
		t.Fatalf("an empty clone is on %q, want git's default here", b)
	}
	ada.git(dir, "branch", "-M", "main")
	if out := ada.git(dir, "push", "-u", "origin", "main"); !strings.Contains(out, "* [new branch]      main -> main") {
		t.Fatalf("push:\n%s", out)
	}
	c := filepath.Join(h.root, "c")
	ada.git(h.root, "clone", "-q", "0g://ada/notes", c)
	if got, _ := os.ReadFile(filepath.Join(c, "README.md")); string(got) != "# notes\n" {
		t.Fatalf("README in clone: %q", got)
	}
}

func TestGatewayRepack(t *testing.T) {
	h := newHarness(t)
	gw := h.startGateway("-grace", "-1m", "-maintain-every", "300ms", "-maintain-min-packs", "2")
	alice := h.newUser("alice", gw, "acct-acme")
	alice.og("org", "create", "acme")
	for _, name := range []string{"app", "secret"} {
		flags := []string{"repo", "create"}
		if name == "secret" {
			flags = append(flags, "-private")
		}
		alice.og(append(flags, "0g://acme/"+name)...)
	}
	work := func(name string) string {
		d := filepath.Join(h.root, "w-"+name)
		alice.git(h.root, "init", "-q", "-b", "main", d)
		alice.git(d, "remote", "add", "origin", "0g://acme/"+name)
		return d
	}
	pushN := func(d string, n int) {
		for i := range n {
			alice.commit(d, "f", fmt.Sprintf("%d %s\n", i, time.Now()))
			alice.git(d, "push", "-q", "origin", "main")
		}
	}
	packs := func(name string) string {
		for _, l := range strings.Split(alice.og("repo", "show", "0g://acme/"+name), "\n") {
			if strings.HasPrefix(l, "refs ") {
				return l
			}
		}
		return ""
	}
	cloneMatches := func(name, d string) {
		c := filepath.Join(h.root, "c-"+name+fmt.Sprint(time.Now().UnixNano()))
		alice.git(h.root, "clone", "-q", "0g://acme/"+name, c)
		alice.git(c, "fsck", "--strict", "--no-progress")
		if alice.git(c, "rev-parse", "HEAD") != alice.git(d, "rev-parse", "HEAD") {
			t.Fatalf("clone of %s does not match", name)
		}
	}
	app, secret := work("app"), work("secret")
	pushN(app, 3)
	pushN(secret, 3)

	// No maintenance key: the admin repacks with their own storage key.
	alice.og("repack", "0g://acme/app", "0g://acme/secret")
	for _, n := range []string{"app", "secret"} {
		if got := packs(n); got != "refs 1, packs 1" {
			t.Fatalf("%s after admin repack: %s", n, got)
		}
	}
	cloneMatches("app", app)
	cloneMatches("secret", secret)

	// With a maintenance key, the gateway's own pass repacks.
	mk := filepath.Join(h.root, "mgmt.key")
	os.WriteFile(mk, []byte("mk-local\n"), 0o600)
	out := alice.og("org", "maintenance", "acme", "p-maint", mk)
	if !strings.Contains(out, "maintenance key 0x") {
		t.Fatalf("org maintenance: %s", out)
	}
	pushN(app, 2)
	deadline := time.Now().Add(20 * time.Second)
	for packs("app") != "refs 1, packs 1" {
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(h.root, "gateway.log"))
			t.Fatalf("the maintenance pass did not repack: %s\n%s", packs("app"), log)
		}
		time.Sleep(200 * time.Millisecond)
	}
	cloneMatches("app", app)
}

// Issue #43: git push --force-with-lease rewrites a ref only from the
// value the pusher expects. A stale lease is refused ("stale info"), a
// current one lands, in direct mode and through a gateway.
func TestForceWithLease(t *testing.T) {
	check := func(t *testing.T, git func(dir string, args ...string) string, try func(dir string, args ...string) (string, error), root, url string, commit func(dir, file, content string)) {
		a, b := filepath.Join(root, "la"), filepath.Join(root, "lb")
		git(root, "init", "-q", "-b", "main", a)
		commit(a, "f", "1\n")
		git(a, "remote", "add", "origin", url)
		git(a, "push", "-q", "-u", "origin", "main")
		git(root, "clone", "-q", url, b)
		// a moves main; b's lease (what it last fetched) is stale.
		commit(a, "f", "2\n")
		git(a, "push", "-q")
		moved := git(a, "rev-parse", "HEAD")
		git(b, "commit", "-q", "--amend", "-m", "rewritten")
		out, err := try(b, "push", "--force-with-lease")
		if err == nil || !strings.Contains(out, "stale info") {
			t.Fatalf("a stale lease was not refused: %v\n%s", err, out)
		}
		if got := strings.Fields(git(a, "ls-remote", "origin", "refs/heads/main"))[0]; got != moved {
			t.Fatalf("main moved to %s under a stale lease", got)
		}
		// With the lease brought up to date, the rewrite lands.
		git(b, "fetch", "-q")
		out, err = try(b, "push", "--force-with-lease")
		if err != nil {
			t.Fatalf("a current lease was refused: %v\n%s", err, out)
		}
		if got := strings.Fields(git(a, "ls-remote", "origin", "refs/heads/main"))[0]; got != git(b, "rev-parse", "HEAD") {
			t.Fatal("the leased rewrite did not land")
		}
		// An explicit lease naming the wrong value is refused too.
		git(b, "commit", "-q", "--amend", "-m", "again")
		if out, err := try(b, "push", "--force-with-lease=main:"+moved); err == nil || !strings.Contains(out, "stale info") {
			t.Fatalf("an explicit wrong lease was not refused: %v\n%s", err, out)
		}
		// A lease that the ref must not exist (git sends the null id)
		// creates it once, and is refused when it exists.
		if out, err := try(b, "push", "--force-with-lease=refs/heads/new:", "origin", "HEAD:refs/heads/new"); err != nil {
			t.Fatalf("a lease on an absent ref: %v\n%s", err, out)
		}
		if out, err := try(a, "push", "--force-with-lease=refs/heads/new:", "origin", "HEAD:refs/heads/new"); err == nil || !strings.Contains(out, "stale info") {
			t.Fatalf("a lease that the ref is absent, once it exists: %v\n%s", err, out)
		}
		// Review of #43: git C-quotes the lease of a ref named with a
		// quote or non-ASCII; it holds the same as any other.
		for _, ref := range []string{`refs/heads/with"quote`, "refs/heads/分支"} {
			git(b, "push", "-q", "origin", "HEAD:"+ref)
			old := git(b, "rev-parse", "HEAD")
			git(b, "commit", "-q", "--amend", "-m", "leased "+ref)
			if out, err := try(b, "push", "--force-with-lease="+ref+":"+old, "origin", "HEAD:"+ref); err != nil {
				t.Fatalf("a matching lease on %s: %v\n%s", ref, err, out)
			}
			git(b, "commit", "-q", "--amend", "-m", "stale "+ref)
			if out, err := try(b, "push", "--force-with-lease="+ref+":"+old, "origin", "HEAD:"+ref); err == nil || !strings.Contains(out, "stale info") {
				t.Fatalf("a stale lease on %s: %v\n%s", ref, err, out)
			}
		}
	}
	t.Run("direct", func(t *testing.T) {
		h := newHarness(t)
		check(t, h.git, h.try, h.root, "0g://alice/lease", h.commit)
	})
	t.Run("gateway", func(t *testing.T) {
		h := newHarness(t)
		gw := h.startGateway()
		alice := h.newUser("alice", gw, "acct-acme")
		alice.og("org", "create", "acme")
		alice.og("repo", "create", "0g://acme/lease")
		try := func(dir string, args ...string) (string, error) { return alice.try(dir, "git", args...) }
		check(t, alice.git, try, h.root, "0g://acme/lease", alice.commit)
	})
}

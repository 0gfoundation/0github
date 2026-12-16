package gitx

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// repoWith makes a repository with n commits on main, and returns it and
// the commits, oldest first.
func repoWith(t *testing.T, n int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, nil, "init", "-q", "-b", "main")
	var oids []string
	for i := range n {
		os.WriteFile(filepath.Join(dir, "f"), []byte(fmt.Sprintf("%d\n", i)), 0o644)
		run(t, dir, nil, "add", "f")
		run(t, dir, nil, "commit", "-qm", fmt.Sprint(i))
		oids = append(oids, run(t, dir, nil, "rev-parse", "HEAD"))
	}
	return dir, oids
}

func run(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"), env...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// packOf packs what wants reach short of haves, to a file.
func packOf(t *testing.T, dir string, wants, haves []string) string {
	t.Helper()
	g := &Git{Dir: filepath.Join(dir, ".git")}
	path := filepath.Join(t.TempDir(), "p.pack")
	if _, err := g.PackObjects(path, wants, haves); err != nil {
		t.Fatal(err)
	}
	return path
}

// ConnectedTo sees missing history below a present tip (issue #16):
// HasAll of the tips would not.
func TestConnectedToSeesMissingHistory(t *testing.T) {
	src, oids := repoWith(t, 3)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.ConnectedTo(nil); err != nil {
		t.Fatalf("no tips: %v", err)
	}
	// Only the last commit's pack: the tip is here, its parents are not.
	if err := bare.IndexPack(packOf(t, src, oids[2:], oids[1:2])); err != nil {
		t.Fatal(err)
	}
	if !bare.Has(oids[2]) || bare.Has(oids[1]) {
		t.Fatal("setup")
	}
	if err := bare.ConnectedTo(oids[2:]); err == nil {
		t.Fatal("a tip without its history counted as connected")
	}
	if err := bare.IndexPack(packOf(t, src, oids[1:2], nil)); err != nil {
		t.Fatal(err)
	}
	if err := bare.ConnectedTo(oids[2:]); err != nil {
		t.Fatalf("complete: %v", err)
	}
	// What the refs reach is not walked again, and counts as here.
	if err := bare.SetRefs(map[string]string{"refs/heads/main": oids[1]}); err != nil {
		t.Fatal(err)
	}
	if err := bare.ConnectedTo(oids); err != nil {
		t.Fatalf("with refs: %v", err)
	}
	if err := bare.ConnectedTo([]string{strings.Repeat("e", 40)}); err == nil {
		t.Fatal("a missing tip counted as connected")
	}
}

// Issue #28: concurrent cross-file-system installs of the same pack each
// copy to a file of their own; the result is whole and nothing is left.
func TestConcurrentCopyIn(t *testing.T) {
	dir := t.TempDir()
	content := bytes.Repeat([]byte("pack bytes "), 1<<16)
	to := filepath.Join(dir, "pack-x.pack")
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		src := filepath.Join(t.TempDir(), fmt.Sprintf("in%d", i))
		os.WriteFile(src, content, 0o644)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- copyIn(src, to)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(to); !bytes.Equal(got, content) {
		t.Fatalf("installed %d bytes, want %d", len(got), len(content))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".0g-*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if fi, _ := os.Stat(to); fi.Mode().Perm() != 0o444 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// Two fetches index the same pack into one repository at once: both
// succeed, and the repository is sound.
func TestConcurrentIndexPack(t *testing.T) {
	src, oids := repoWith(t, 2)
	pack := packOf(t, src, oids[1:], nil)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- bare.IndexPack(pack)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := bare.ConnectedTo(oids[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Output("fsck", "--no-dangling"); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(bare.Dir, "objects", "0g-index-*")); len(left) != 0 {
		t.Fatalf("scratch left: %v", left)
	}
}

// Issue #28: GIT_OBJECT_DIRECTORY is writable and its parent is not, as
// git itself allows; the pack is indexed inside the object store.
func TestIndexPackObjectDirWithReadOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes read-only folders")
	}
	src, oids := repoWith(t, 1)
	pack := packOf(t, src, oids, nil)
	parent := filepath.Join(t.TempDir(), "ro")
	objects := filepath.Join(parent, "objects")
	os.MkdirAll(filepath.Join(objects, "pack"), 0o755)
	os.Chmod(parent, 0o555)
	t.Cleanup(func() { os.Chmod(parent, 0o755) })
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_OBJECT_DIRECTORY", objects)
	// A user's repository, as the fetch helper sees it: not Isolated, so
	// the environment's object directory is the one written.
	user := &Git{Dir: bare.Dir}
	if err := user.IndexPack(pack); err != nil {
		t.Fatal(err)
	}
	if idx, _ := filepath.Glob(filepath.Join(objects, "pack", "*.idx")); len(idx) != 1 {
		t.Fatalf("packs: %v", idx)
	}
}

func TestObjectDir(t *testing.T) {
	dir, _ := repoWith(t, 1)
	g := &Git{Dir: filepath.Join(dir, ".git")}
	od, err := g.ObjectDir()
	if err != nil || od != filepath.Join(dir, ".git", "objects") {
		t.Fatalf("%q %v", od, err)
	}
	alt := t.TempDir()
	t.Setenv("GIT_OBJECT_DIRECTORY", alt)
	if od, err := g.ObjectDir(); err != nil || od != alt {
		t.Fatalf("with GIT_OBJECT_DIRECTORY: %q %v", od, err)
	}
}

// Issue #40: a repository below a folder whose name has glob
// metacharacters lists its packs: the path is taken literally.
func TestPacksLiteralPath(t *testing.T) {
	src, oids := repoWith(t, 1)
	for _, name := range []string{"plain", "temp[build]", "a*b?c", `back\slash`} {
		bare, err := InitBare(filepath.Join(t.TempDir(), name, "m.git"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if packs, err := bare.Packs(); err != nil || len(packs) != 0 {
			t.Fatalf("%s: empty: %v %v", name, packs, err)
		}
		if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
			t.Fatal(err)
		}
		os.Mkdir(filepath.Join(bare.Dir, "objects", "pack", "dir.pack"), 0o755) // not a pack file
		packs, err := bare.Packs()
		if err != nil || len(packs) != 1 || !strings.HasPrefix(packs[0], filepath.Join(bare.Dir, "objects", "pack")+string(filepath.Separator)) {
			t.Fatalf("%s: %v %v", name, packs, err)
		}
	}
}

// Issue #73: a blob over the limit is not read, so git does not inflate
// it: ReadBlob gives its size and no bytes, and runs no cat-file blob.
func TestReadBlobSkipsOversized(t *testing.T) {
	dir, oids := repoWith(t, 1)
	g := &Git{Dir: filepath.Join(dir, ".git")}
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE", trace)
	b, size, err := g.ReadBlob(oids[0], "f", 1)
	if err != nil || b != nil || size != 2 {
		t.Fatalf("over the limit: %q %d %v", b, size, err)
	}
	if tr, _ := os.ReadFile(trace); strings.Contains(string(tr), "cat-file blob") {
		t.Fatalf("read an oversized blob:\n%s", tr)
	}
	if b, size, err := g.ReadBlob(oids[0], "f", 2); err != nil || string(b) != "0\n" || size != 2 {
		t.Fatalf("within the limit: %q %d %v", b, size, err)
	}
}

// Issue #55: tips marked connected are refs, so ConnectedTo does not walk
// them again; marking anew replaces them, and marking nothing clears them.
func TestMarkConnected(t *testing.T) {
	src, oids := repoWith(t, 3)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.IndexPack(packOf(t, src, oids[2:], nil)); err != nil {
		t.Fatal(err)
	}
	refs := func() string {
		out, _ := bare.Output("for-each-ref", "--format=%(refname)", "refs/0g/")
		return out
	}
	if err := bare.MarkConnected(oids[1:2]); err != nil {
		t.Fatal(err)
	}
	if err := bare.MarkConnected(oids[2:]); err != nil || refs() != connectedPrefix+oids[2] {
		t.Fatalf("after marking anew: %q %v", refs(), err)
	}
	// Pack reads by a check: the whole history unmarked, fewer (the tip
	// itself) when it is marked.
	reads := func() int {
		trace := filepath.Join(t.TempDir(), "trace")
		t.Setenv("GIT_TRACE_PACK_ACCESS", trace)
		defer os.Unsetenv("GIT_TRACE_PACK_ACCESS")
		if err := bare.ConnectedTo(oids[2:]); err != nil {
			t.Fatal(err)
		}
		tr, _ := os.ReadFile(trace)
		return strings.Count(string(tr), "\n")
	}
	marked := reads()
	if err := bare.MarkConnected(nil); err != nil || refs() != "" {
		t.Fatalf("after clearing: %q %v", refs(), err)
	}
	if unmarked := reads(); marked >= unmarked {
		t.Fatalf("objects read: %d marked, %d unmarked", marked, unmarked)
	}
}

// Issue #45: a repository of 0git's own ignores the caller's object
// directory: what it indexes and repacks stays in its own store.
func TestInitBareIsolated(t *testing.T) {
	src, oids := repoWith(t, 2)
	ext := t.TempDir()
	t.Setenv("GIT_OBJECT_DIRECTORY", ext)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_OBJECT_DIRECTORY", "")
	os.Unsetenv("GIT_OBJECT_DIRECTORY")
	pack := packOf(t, src, oids, nil)
	t.Setenv("GIT_OBJECT_DIRECTORY", ext)
	if err := bare.IndexPack(pack); err != nil {
		t.Fatal(err)
	}
	if packs, err := bare.Packs(); err != nil || len(packs) != 1 || !strings.HasPrefix(packs[0], bare.Dir) {
		t.Fatalf("packs: %v %v", packs, err)
	}
	if left, _ := filepath.Glob(filepath.Join(ext, "*")); len(left) != 0 {
		t.Fatalf("written to the caller's object directory: %v", left)
	}
}

// Issue #66: Changes gives each changed file's status and exact names, in
// diff order: renames with both names, deletions with the old one, and
// names that quoting or " b/" would garble.
func TestChanges(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, nil, "init", "-q", "-b", "main")
	write := func(name, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
	write("old.txt", strings.Repeat("same line\n", 20))
	write("gone.txt", "gone\n")
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "1")
	root := run(t, dir, nil, "rev-parse", "HEAD")
	os.Rename(filepath.Join(dir, "old.txt"), filepath.Join(dir, "new.txt"))
	os.Remove(filepath.Join(dir, "gone.txt"))
	write("x b/c.txt", "c\n")
	write("文档.md", "doc\n")
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "2")
	head := run(t, dir, nil, "rev-parse", "HEAD")
	g := &Git{Dir: filepath.Join(dir, ".git")}
	got, err := g.Changes(head, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{{"D", "gone.txt", ""}, {"R", "old.txt", "new.txt"}, {"A", "", "x b/c.txt"}, {"A", "", "文档.md"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("changes:\n got %q\nwant %q", got, want)
	}
	if got, _ := g.Changes(root, ""); len(got) != 2 || got[0].Status != "A" {
		t.Fatalf("root commit: %q", got)
	}
}

// Issue #47: an .idx left without its .pack (an interrupted delete) does
// not pass for the pack: indexing it again installs it whole.
// Issue #48: the installed .pack is readable by others, as the .idx is,
// whatever mode the download had.
func TestIndexPackRepairsAndShares(t *testing.T) {
	src, oids := repoWith(t, 2)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	pack := packOf(t, src, oids, nil)
	os.Chmod(pack, 0o600) // as os.CreateTemp makes a download
	if err := bare.IndexPack(pack); err != nil {
		t.Fatal(err)
	}
	packs, _ := bare.Packs()
	if len(packs) != 1 {
		t.Fatalf("packs: %v", packs)
	}
	if fi, _ := os.Stat(packs[0]); fi.Mode().Perm()&0o044 != 0o044 {
		t.Fatalf("installed pack mode %v", fi.Mode())
	}
	os.Remove(packs[0]) // the .idx stays
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(packs[0]); err != nil {
		t.Fatalf("the pack was not installed again: %v", err)
	}
	if err := bare.ConnectedTo(oids); err != nil {
		t.Fatal(err)
	}
}

// Issue #47, follow-up: a damaged .idx (truncated) beside a whole .pack is
// not the pack: indexing a fresh copy repairs it.
func TestIndexPackRepairsDamagedIdx(t *testing.T) {
	src, oids := repoWith(t, 1)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	packs, _ := bare.Packs()
	idx := strings.TrimSuffix(packs[0], ".pack") + ".idx"
	os.Chmod(idx, 0o644)
	os.Truncate(idx, 0)
	if bare.Has(oids[0]) {
		t.Fatal("setup: the object reads through an empty index")
	}
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	if !bare.Has(oids[0]) {
		t.Fatal("the damaged index was kept")
	}
}

// Issue #48, follow-up: packs follow the repository's sharing mode, as
// the .idx git writes does: freshly installed, and when an installed one
// had another mode.
func TestIndexPackFollowsSharedMode(t *testing.T) {
	src, oids := repoWith(t, 1)
	dir := filepath.Join(t.TempDir(), "s.git")
	run(t, t.TempDir(), nil, "init", "-q", "--bare", "--shared=0640", dir)
	g := &Git{Dir: dir, Isolated: true}
	if err := g.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	packs, _ := g.Packs()
	idx := strings.TrimSuffix(packs[0], ".pack") + ".idx"
	ii, _ := os.Stat(idx)
	pi, _ := os.Stat(packs[0])
	if pi.Mode().Perm() != ii.Mode().Perm() || ii.Mode().Perm()&0o004 != 0 {
		t.Fatalf("pack %v, idx %v", pi.Mode(), ii.Mode())
	}
	os.Chmod(packs[0], 0o600)
	if err := g.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	if pi, _ := os.Stat(packs[0]); pi.Mode().Perm() != ii.Mode().Perm() {
		t.Fatalf("an installed pack kept mode %v", pi.Mode())
	}
}

// Issue #55, follow-up: marks of complete tips stand for the packs present
// when they were made. A pack gone since (a cache cleaned by hand) clears
// them, and the check sees the history missing again.
func TestMarksDroppedWhenAPackGoes(t *testing.T) {
	src, oids := repoWith(t, 2)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.IndexPack(packOf(t, src, oids[:1], nil)); err != nil {
		t.Fatal(err)
	}
	first, _ := bare.Packs()
	if err := bare.IndexPack(packOf(t, src, oids[1:], oids[:1])); err != nil {
		t.Fatal(err)
	}
	if err := bare.ConnectedTo(oids[1:]); err != nil {
		t.Fatal(err)
	}
	bare.MarkConnected(oids[1:])
	// The parent's pack goes.
	base := strings.TrimSuffix(first[0], ".pack")
	for _, ext := range []string{".pack", ".idx", ".rev"} {
		os.Remove(base + ext)
	}
	if err := bare.ConnectedTo(oids[1:]); err == nil {
		t.Fatal("a mark hid the missing parent")
	}
}

// Review of #47: an index damaged in place, its length kept (zeroed), is
// not taken for the pack's: a valid download replaces it.
func TestIndexPackRepairsZeroedIdx(t *testing.T) {
	src, oids := repoWith(t, 1)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	packs, _ := bare.Packs()
	idx := strings.TrimSuffix(packs[0], ".pack") + ".idx"
	fi, _ := os.Stat(idx)
	os.Chmod(idx, 0o644)
	os.WriteFile(idx, make([]byte, fi.Size()), 0o644)
	if bare.Has(oids[0]) {
		t.Fatal("setup: the object reads through a zeroed index")
	}
	if err := bare.IndexPack(packOf(t, src, oids, nil)); err != nil {
		t.Fatal(err)
	}
	if !bare.Has(oids[0]) {
		t.Fatal("the zeroed index was kept")
	}
}

// Review of #48: under a restrictive umask, packs get the modes native git
// gives them, for symbolic sharing modes as for octal ones.
func TestIndexPackModesMatchGit(t *testing.T) {
	src, oids := repoWith(t, 1)
	pack := packOf(t, src, oids, nil)
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	for _, shared := range []string{"group", "umask", "0640", "all"} {
		native := filepath.Join(t.TempDir(), "n.git")
		ours := filepath.Join(t.TempDir(), "o.git")
		run(t, t.TempDir(), nil, "init", "-q", "--bare", "--shared="+shared, native)
		run(t, t.TempDir(), nil, "init", "-q", "--bare", "--shared="+shared, ours)
		c := exec.Command("git", "index-pack", "--stdin")
		c.Dir = native
		f, _ := os.Open(pack)
		c.Stdin = f
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("native: %v %s", err, out)
		}
		f.Close()
		g := &Git{Dir: ours, Isolated: true}
		if err := g.IndexPack(pack); err != nil {
			t.Fatal(err)
		}
		for _, ext := range []string{".pack", ".idx"} {
			n, _ := filepath.Glob(filepath.Join(native, "objects", "pack", "*"+ext))
			o, _ := filepath.Glob(filepath.Join(ours, "objects", "pack", "*"+ext))
			if len(n) != 1 || len(o) != 1 {
				t.Fatalf("%s: %v %v", shared, n, o)
			}
			ni, _ := os.Stat(n[0])
			oi, _ := os.Stat(o[0])
			if ni.Mode().Perm() != oi.Mode().Perm() {
				t.Errorf("--shared=%s %s: git %v, ours %v", shared, ext, ni.Mode().Perm(), oi.Mode().Perm())
			}
		}
	}
}

// Review of #55: marks are dropped when a pack's index goes (or is
// damaged) though the pack stays, and when their list of packs goes: the
// check then sees the parent unreadable.
func TestMarksDroppedWhenAnIndexGoes(t *testing.T) {
	for _, damage := range []string{"idx removed", "idx zeroed", "list removed"} {
		t.Run(damage, func(t *testing.T) {
			src, oids := repoWith(t, 2)
			bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
			if err != nil {
				t.Fatal(err)
			}
			bare.IndexPack(packOf(t, src, oids[:1], nil))
			first, _ := bare.Packs()
			bare.IndexPack(packOf(t, src, oids[1:], oids[:1]))
			if err := bare.ConnectedTo(oids[1:]); err != nil {
				t.Fatal(err)
			}
			bare.MarkConnected(oids[1:])
			idx := strings.TrimSuffix(first[0], ".pack") + ".idx"
			switch damage {
			case "idx removed":
				os.Remove(idx)
			case "idx zeroed":
				fi, _ := os.Stat(idx)
				os.Chmod(idx, 0o644)
				os.WriteFile(idx, make([]byte, fi.Size()), 0o644)
				// The list stays; the parent is unreadable all the same.
			case "list removed":
				os.Remove(filepath.Join(bare.Dir, connectedPacks))
				os.Remove(idx)
			}
			if err := bare.ConnectedTo(oids[1:]); err == nil {
				t.Fatal("a mark hid the unreadable parent")
			}
		})
	}
}

// Review of #45: a git template (GIT_TEMPLATE_DIR, or init.templateDir)
// holding objects does not put them in an isolated repository.
func TestInitBareIgnoresTemplate(t *testing.T) {
	src, oids := repoWith(t, 1)
	tmpl := t.TempDir()
	os.MkdirAll(filepath.Join(tmpl, "objects", "pack"), 0o755)
	run(t, src, nil, "repack", "-adq")
	packs, _ := filepath.Glob(filepath.Join(src, ".git", "objects", "pack", "*"))
	for _, p := range packs {
		b, _ := os.ReadFile(p)
		os.WriteFile(filepath.Join(tmpl, "objects", "pack", filepath.Base(p)), b, 0o644)
	}
	t.Setenv("GIT_TEMPLATE_DIR", tmpl)
	bare, err := InitBare(filepath.Join(t.TempDir(), "m.git"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.Glob(filepath.Join(bare.Dir, "objects", "pack", "*")); len(got) != 0 {
		t.Fatalf("objects from the template: %v", got)
	}
	if bare.Has(oids[0]) {
		t.Fatal("the template's commit is readable in the isolated repository")
	}
}

package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/repo"
)

// The repository browser on awkward histories: names a URL or git would
// misread, merges, deletions, tags beside branches, tags only.

// file writes a file under the rig's work tree (making its folders) and
// commits it alone, with message msg.
func (r *rig) file(name, content, msg string) string {
	r.t.Helper()
	os.MkdirAll(filepath.Dir(filepath.Join(r.src, name)), 0o755)
	os.WriteFile(filepath.Join(r.src, name), []byte(content), 0o644)
	r.git("add", "--", name)
	r.git("commit", "-qm", msg)
	return r.git("rev-parse", "HEAD")
}

// pushRefs pushes the history reaching refs (name → commit) in one push.
func (r *rig) pushRefs(refs map[string]string) {
	r.t.Helper()
	var wants []string
	var us []repo.RefUpdate
	for name, oid := range refs {
		wants = append(wants, oid)
		us = append(us, repo.RefUpdate{Name: name, New: oid})
	}
	st, err := r.alice.Load(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	res, _, err := r.alice.Push(context.Background(), st.Gen, r.pack(wants, nil), us)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, x := range res {
		if x.Err != "" {
			r.t.Fatalf("push %s: %s", x.Name, x.Err)
		}
	}
}

func wantIn(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Fatalf("page lacks %q:\n%s", w, body)
		}
	}
}

func get(t *testing.T, b *browser, path string, wantCode int) string {
	t.Helper()
	code, body := b.get(path)
	if code != wantCode {
		t.Fatalf("GET %s: %d, want %d\n%s", path, code, wantCode, body)
	}
	return body
}

// Issue #63: files named v#2.md, draft?.txt and a%20b.txt (beside a b.txt)
// are linked as themselves, and their pages and raw downloads are theirs.
func TestBrowseNamesURLsMisread(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	r.file("v#2.md", "hash\n", "hash")
	r.file("draft?.txt", "query\n", "query")
	r.file("a b.txt", "space\n", "space")
	r.file("dir #1/a%20b.txt", "percent\n", "percent")
	tip := r.git("rev-parse", "HEAD")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	b := newBrowser(t, r.srv.URL)

	home := get(t, b, "/alice/app", 200)
	wantIn(t, home, `href="/alice/app/-/blob/refs/heads/main/v%232.md"`, `href="/alice/app/-/blob/refs/heads/main/draft%3F.txt"`,
		`href="/alice/app/-/blob/refs/heads/main/a%20b.txt"`, `href="/alice/app/-/tree/refs/heads/main/dir%20%231"`)
	dir := get(t, b, "/alice/app/-/tree/main/dir%20%231", 200)
	wantIn(t, dir, `href="/alice/app/-/blob/refs/heads/main/dir%20%231/a%2520b.txt"`)
	for path, want := range map[string]string{
		"v%232.md": "hash\n", "draft%3F.txt": "query\n", "a%20b.txt": "space\n", "dir%20%231/a%2520b.txt": "percent\n",
	} {
		if got := get(t, b, "/alice/app/-/raw/main/"+path, 200); got != want {
			t.Errorf("raw %s: %q, want %q", path, got, want)
		}
		page := get(t, b, "/alice/app/-/blob/main/"+path, 200)
		wantIn(t, page, `href="/alice/app/-/raw/refs/heads/main/`+path+`"`, `href="/alice/app/-/commits/refs/heads/main/`+path+`"`)
	}
}

// Issue #64: a file's history takes its name literally: docs/[id].tsx is
// not a pattern that also matches docs/i.tsx.
func TestHistoryLiteralPath(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	r.file("docs/i.tsx", "i\n", "add i.tsx")
	tip := r.file("docs/[id].tsx", "id\n", "add id.tsx")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	b := newBrowser(t, r.srv.URL)
	page := get(t, b, "/alice/app/-/commits/main/docs/%5Bid%5D.tsx", 200)
	if !strings.Contains(page, "add id.tsx") || strings.Contains(page, "add i.tsx") {
		t.Fatalf("history of docs/[id].tsx:\n%s", page)
	}
}

// Issues #65, #66, #67: a merge commit shows its changes against its
// first parent; non-ASCII and " b/" names are shown and linked whole; a
// deleted file links to the parent, where it still is.
func TestCommitPageDiffs(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	base := r.file("keep.txt", "keep\n", "base")
	r.file("gone.txt", "gone\n", "add gone")
	r.git("checkout", "-q", "-b", "side")
	r.file("文档.md", "doc\n", "unicode")
	r.file("x b/c.txt", "c\n", "b-slash")
	r.git("checkout", "-q", "main")
	r.git("rm", "-q", "gone.txt")
	r.git("commit", "-qm", "delete gone")
	del := r.git("rev-parse", "HEAD")
	r.git("merge", "-q", "--no-ff", "-m", "merge side", "side")
	merge := r.git("rev-parse", "HEAD")
	r.pushRefs(map[string]string{"refs/heads/main": merge})
	_ = base
	b := newBrowser(t, r.srv.URL)

	page := get(t, b, "/alice/app/-/commit/"+merge, 200)
	wantIn(t, page, "文档.md", ">x b/c.txt<", `href="/alice/app/-/blob/`+merge+`/%E6%96%87%E6%A1%A3.md"`,
		`href="/alice/app/-/blob/`+merge+`/x%20b/c.txt"`, "&#43;doc", "&#43;c")
	if strings.Contains(page, `\346`) {
		t.Fatalf("a quoted path on the merge page:\n%s", page)
	}
	page = get(t, b, "/alice/app/-/commit/"+del, 200)
	parent := r.git("rev-parse", del+"^")
	wantIn(t, page, ">gone.txt<", `href="/alice/app/-/blob/`+parent+`/gone.txt"`, "-gone")
	get(t, b, "/alice/app/-/blob/"+parent+"/gone.txt", 200)
}

// Issue #68: a tag named like a branch is linked by its full name, which
// opens the tag's tree, not the branch's.
func TestTagBesideBranch(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	old := r.file("f", "tagged\n", "tagged")
	tip := r.file("f", "branch\n", "branch")
	r.pushRefs(map[string]string{"refs/heads/main": tip, "refs/heads/v1": tip, "refs/tags/v1": old})
	b := newBrowser(t, r.srv.URL)
	refs := get(t, b, "/alice/app/-/refs", 200)
	wantIn(t, refs, `href="/alice/app/-/tree/refs/tags/v1"`, `href="/alice/app/-/tree/v1"`)
	if got := get(t, b, "/alice/app/-/raw/refs/tags/v1/f", 200); got != "tagged\n" {
		t.Fatalf("the tag's file: %q", got)
	}
	if got := get(t, b, "/alice/app/-/raw/v1/f", 200); got != "branch\n" {
		t.Fatalf("the branch's file: %q", got)
	}
}

// Issue #69: a repository with tags and no branch opens on its last tag,
// not as empty, and its Commits tab works.
func TestTagOnlyRepository(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	v1 := r.file("f", "1\n", "one")
	v2 := r.file("f", "2\n", "two")
	r.pushRefs(map[string]string{"refs/tags/v1.0": v1, "refs/tags/v2.0": v2})
	b := newBrowser(t, r.srv.URL)
	home := get(t, b, "/alice/app", 200)
	if strings.Contains(home, "This repository is empty") {
		t.Fatalf("a tag-only repository shows as empty:\n%s", home)
	}
	wantIn(t, home, `href="/alice/app/-/blob/refs/tags/v2.0/f"`, `href="/alice/app/-/commits/refs/tags/v2.0"`)
	wantIn(t, get(t, b, "/alice/app/-/commits/refs/tags/v2.0", 200), "two", "one")
}

// hrefTo returns the first href on page that starts with prefix.
func hrefTo(t *testing.T, page, prefix string) string {
	t.Helper()
	i := strings.Index(page, `href="`+prefix)
	if i < 0 {
		t.Fatalf("no link to %s on:\n%s", prefix, page)
	}
	rest := page[i+len(`href="`):]
	return rest[:strings.IndexByte(rest, '"')]
}

// hrefEnd returns the first href on page that ends with suffix.
func hrefEnd(t *testing.T, page, suffix string) string {
	t.Helper()
	i := strings.Index(page, suffix+`"`)
	if i < 0 {
		t.Fatalf("no link ending %s on:\n%s", suffix, page)
	}
	start := strings.LastIndex(page[:i], `href="`)
	if start < 0 {
		t.Fatalf("no link ending %s on:\n%s", suffix, page)
	}
	return page[start+len(`href="`) : i+len(suffix)]
}

// Review of #78 (#63): a tag main/docs does not take over branch main's
// docs folder: following the links from the homepage into docs, to a
// file and its Raw, stays on the branch.
func TestTagDoesNotTakeOverBranchFolder(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	branch := r.file("docs/v#2.md", "branch-file\n", "branch")
	r.git("checkout", "-q", "-b", "other")
	r.git("rm", "-rq", "docs")
	tag := r.file("v#2.md", "tag-file\n", "tag")
	r.git("checkout", "-q", "main")
	r.pushRefs(map[string]string{"refs/heads/main": branch, "refs/tags/main/docs": tag})
	b := newBrowser(t, r.srv.URL)

	dir := hrefTo(t, get(t, b, "/alice/app", 200), "/alice/app/-/tree/refs/heads/main/docs")
	file := hrefTo(t, get(t, b, dir, 200), "/alice/app/-/blob/")
	raw := hrefTo(t, get(t, b, file, 200), "/alice/app/-/raw/")
	if got := get(t, b, raw, 200); got != "branch-file\n" {
		t.Fatalf("%s (from %s, %s): %q", raw, dir, file, got)
	}
}

// Review of #78 (#67): a commit's link stays on that commit though a
// branch be named its id; the branch is reached by its full name.
func TestCommitLinkBeatsBranchNamedLikeIt(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	parent := r.file("old.txt", "old\n", "add old")
	r.git("rm", "-q", "old.txt")
	r.git("commit", "-qm", "delete old")
	del := r.git("rev-parse", "HEAD")
	r.pushRefs(map[string]string{"refs/heads/main": del, "refs/heads/" + parent: del})
	b := newBrowser(t, r.srv.URL)
	page := get(t, b, "/alice/app/-/commit/"+del, 200)
	wantIn(t, page, `href="/alice/app/-/blob/`+parent+`/old.txt"`)
	if got := get(t, b, "/alice/app/-/raw/"+parent+"/old.txt", 200); got != "old\n" {
		t.Fatalf("the parent's file: %q", got)
	}
	get(t, b, "/alice/app/-/tree/refs/heads/"+parent+"/old.txt", 404) // the branch: deleted there
	refs := get(t, b, "/alice/app/-/refs", 200)
	wantIn(t, refs, `href="/alice/app/-/tree/refs/heads/`+parent+`"`)
}

// Review of #78 (#68): with a tag v1 and a single branch named
// refs/tags/v1, the homepage opens the branch, and the branch selector
// links to the branch, not the tag.
func TestDefaultBranchNamedLikeTag(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	tag := r.file("README.md", "tag-readme\n", "tag")
	branch := r.file("README.md", "branch-readme\n", "branch")
	r.pushRefs(map[string]string{"refs/tags/v1": tag, "refs/heads/refs/tags/v1": branch})
	b := newBrowser(t, r.srv.URL)
	home := get(t, b, "/alice/app", 200)
	if !strings.Contains(home, "branch-readme") || strings.Contains(home, "tag-readme") {
		t.Fatalf("the homepage:\n%s", home)
	}
	wantIn(t, home, `value="/alice/app/-/tree/refs/heads/refs/tags/v1"`)
	page := get(t, b, "/alice/app/-/commits/refs/heads/refs/tags/v1", 200)
	wantIn(t, page, `value="/alice/app/-/commits/refs/heads/refs/tags/v1" selected`)
}

// Review of #78 (#69): a repository whose only tag names a file lists it
// on the refs page, as a blob, with no link that cannot open.
func TestBlobTagNotLinked(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	r.file("f", "content\n", "one")
	blob := r.git("rev-parse", "HEAD:f")
	r.pushRefs(map[string]string{"refs/tags/file": blob})
	b := newBrowser(t, r.srv.URL)
	get(t, b, "/alice/app", 303) // to the refs page
	refs := get(t, b, "/alice/app/-/refs", 200)
	wantIn(t, refs, "<b>file</b>", "blob")
	if strings.Contains(refs, "/-/tree/") {
		t.Fatalf("a link to browse a file's tag:\n%s", refs)
	}
}

// Issue #101: links saved from the refs page and the tag's pages keep
// opening the tag after a branch of the same name is made.
func TestSavedTagLinkSurvivesNewBranch(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	release := r.file("README.md", "release-version\n", "release")
	dev := r.file("README.md", "development-version\n", "dev")
	r.pushRefs(map[string]string{"refs/tags/v1": release})
	b := newBrowser(t, r.srv.URL)

	saved := hrefTo(t, get(t, b, "/alice/app/-/refs", 200), "/alice/app/-/tree/") // a tag-only repository: the tag's link
	file := hrefTo(t, get(t, b, saved, 200), "/alice/app/-/blob/")
	raw := hrefTo(t, get(t, b, file, 200), "/alice/app/-/raw/")
	for _, link := range []string{saved, file} {
		wantIn(t, get(t, b, link, 200), "release-version")
	}

	r.pushRefs(map[string]string{"refs/heads/v1": dev})
	for _, link := range []string{saved, file} {
		page := get(t, b, link, 200)
		if !strings.Contains(page, "release-version") || strings.Contains(page, "development-version") {
			t.Fatalf("%s after branch v1:\n%s", link, page)
		}
	}
	if got := get(t, b, raw, 200); got != "release-version\n" {
		t.Fatalf("%s after branch v1: %q", raw, got)
	}
	// The branch's own link opens the branch.
	branch := hrefTo(t, get(t, b, "/alice/app/-/refs", 200), "/alice/app/-/tree/v1")
	wantIn(t, get(t, b, branch, 200), "development-version")
}

// Issue #101: links saved from branch main's file page keep opening
// main's file after a tag main/docs is made; a branch main/docs is
// refused beside main (as in git), so it cannot take the boundary either.
func TestSavedFileLinkSurvivesNewRef(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	branch := r.file("docs/notes.txt", "branch-file\n", "branch")
	r.pushRefs(map[string]string{"refs/heads/main": branch})
	b := newBrowser(t, r.srv.URL)

	dir := hrefEnd(t, get(t, b, "/alice/app", 200), "/docs")
	blobPage := get(t, b, hrefTo(t, get(t, b, dir, 200), "/alice/app/-/blob/"), 200)
	raw := hrefTo(t, blobPage, "/alice/app/-/raw/")
	history := hrefTo(t, blobPage, "/alice/app/-/commits/")
	if got := get(t, b, raw, 200); got != "branch-file\n" {
		t.Fatalf("%s: %q", raw, got)
	}

	r.git("checkout", "-q", "-b", "other")
	r.git("rm", "-rq", "docs")
	tag := r.file("notes.txt", "tag-file\n", "tag")
	r.git("checkout", "-q", "main")
	r.pushRefs(map[string]string{"refs/tags/main/docs": tag})
	if got := get(t, b, raw, 200); got != "branch-file\n" {
		t.Fatalf("%s after tag main/docs: %q", raw, got)
	}
	if page := get(t, b, history, 200); !strings.Contains(page, ">branch<") || strings.Contains(page, ">tag<") {
		t.Fatalf("%s after tag main/docs:\n%s", history, page)
	}
	wantIn(t, get(t, b, dir, 200), "notes.txt")

	st, err := r.alice.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := r.alice.Push(context.Background(), st.Gen, r.pack([]string{tag}, nil), []repo.RefUpdate{{Name: "refs/heads/main/docs", New: tag}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || !strings.Contains(res[0].Err, "conflicts") {
		t.Fatalf("branch main/docs beside main: %+v", res)
	}
	if got := get(t, b, raw, 200); got != "branch-file\n" {
		t.Fatalf("%s: %q", raw, got)
	}
}

// Issue #101: a branch's link with no path stays short and keeps to the
// branch after a tag of its name is made; old short links still open
// what they did.
func TestSavedBranchLinkSurvivesNewTag(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	tip := r.file("README.md", "branch-readme\n", "branch")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	b := newBrowser(t, r.srv.URL)
	saved := "/alice/app/-/tree/main"
	wantIn(t, get(t, b, "/alice/app", 200), `href="`+saved+`"`)

	old := r.file("README.md", "tag-readme\n", "tag")
	r.pushRefs(map[string]string{"refs/tags/main": old})
	if page := get(t, b, saved, 200); !strings.Contains(page, "branch-readme") {
		t.Fatalf("%s after tag main:\n%s", saved, page)
	}
	if got := get(t, b, "/alice/app/-/raw/main/README.md", 200); got != "branch-readme\n" {
		t.Fatalf("old short raw link: %q", got)
	}
}

// #113 follow-up: the Source and pager links a short URL's page makes
// carry the resolved ref and path, so saving them is safe from a tag
// made later whose name continues the branch's into the path.
func TestQueryLinksKeepRefAndPath(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	var tip string
	for i := 0; i <= commitsPage; i++ {
		tip = r.file("docs/notes.md", fmt.Sprintf("# branch %d\n", i), "branch")
	}
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	b := newBrowser(t, r.srv.URL)
	source := hrefTo(t, get(t, b, "/alice/app/-/blob/main/docs/notes.md", 200), "/alice/app/-/blob/refs/heads/main/docs/notes.md?plain=1")
	older := hrefTo(t, get(t, b, "/alice/app/-/commits/main/docs/notes.md", 200), "/alice/app/-/commits/refs/heads/main/docs/notes.md?page=2")

	r.git("checkout", "-q", "-b", "other")
	r.git("rm", "-rq", "docs")
	tag := r.file("notes.md", "# tag\n", "tag")
	r.git("checkout", "-q", "main")
	r.pushRefs(map[string]string{"refs/tags/main/docs": tag})
	if page := get(t, b, source, 200); !strings.Contains(page, "# branch") {
		t.Fatalf("%s after tag main/docs:\n%s", source, page)
	}
	if page := get(t, b, older, 200); !strings.Contains(page, ">branch<") || strings.Contains(page, ">tag<") {
		t.Fatalf("%s after tag main/docs:\n%s", older, page)
	}
}

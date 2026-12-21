package gateway

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
)

// Compare, blame, code search and archives on a public repository.
func TestExploreViews(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	base := r.file("a.txt", "one\ntwo\n", "first")
	r.git("checkout", "-q", "-b", "feature")
	r.file("a.txt", "one\ntwo <needle>\nthree\n", "add needle")
	head := r.file("docs/b.md", "# B\nNeedle too\n", "add docs")
	r.git("tag", "v1", base)
	r.pushRefs(map[string]string{"refs/heads/main": base, "refs/heads/feature": head, "refs/tags/v1": base})
	b := newBrowser(t, r.srv.URL)

	// Compare: the commits and the diff head adds to base.
	page := get(t, b, "/alice/app/-/compare/main...feature", 200)
	wantIn(t, page, "2 commits", "add needle", "add docs", "&#43;two &lt;needle&gt;", "docs/b.md",
		`href="/alice/app/-/compare/feature...main"`)
	if strings.Contains(page, ">first<") {
		t.Fatalf("compare lists a commit base has:\n%s", page)
	}
	wantIn(t, get(t, b, "/alice/app/-/compare/feature...main", 200), "nothing to compare")
	wantIn(t, get(t, b, "/alice/app/-/compare/refs/tags/v1..."+head, 200), "2 commits")
	wantIn(t, get(t, b, "/alice/app/-/compare", 200), `<option value="feature" selected>`)
	if code, _ := b.get("/alice/app/-/compare?base=main&head=feature"); code != http.StatusSeeOther {
		t.Fatalf("compare form: %d", code)
	}
	for _, bad := range []string{"main", "main...nosuch", "main...feature/a.txt", "a...b...c"} {
		if code, _ := b.get("/alice/app/-/compare/" + bad); code != http.StatusNotFound {
			t.Errorf("compare %s: %d", bad, code)
		}
	}
	wantIn(t, get(t, b, "/alice/app/-/refs", 200), `href="/alice/app/-/compare/main...feature"`)

	// Blame: each line with its commit.
	page = get(t, b, "/alice/app/-/blame/feature/a.txt", 200)
	wantIn(t, page, `id="L1"`, `id="L3"`, "two &lt;needle&gt;", `href="/alice/app/-/commit/`+base+`"`)
	if strings.Count(page, `class="first"`) != 2 {
		t.Fatalf("blame runs:\n%s", page)
	}
	wantIn(t, get(t, b, "/alice/app/-/blob/feature/a.txt", 200), `href="/alice/app/-/blame/refs/heads/feature/a.txt"`)
	if code, _ := b.get("/alice/app/-/blame/feature/nosuch"); code != http.StatusNotFound {
		t.Fatalf("blame of a missing file: %d", code)
	}

	// Search: literal, case ignored, matches marked and escaped.
	page = get(t, b, "/alice/app/-/search/feature?q=NEEDLE", 200)
	wantIn(t, page, "2 matching lines", "two &lt;<mark>needle</mark>&gt;", "<mark>Needle</mark> too",
		`href="/alice/app/-/blob/refs/heads/feature/docs/b.md?plain=1#L2"`)
	wantIn(t, get(t, b, "/alice/app/-/search?q=needle", 200), "No text files")
	wantIn(t, get(t, b, "/alice/app/-/search?q=x", 200), "at least two characters")
	wantIn(t, get(t, b, "/alice/app/-/search?q=<b>", 200), "&lt;b&gt;")
	// The text is taken as given: spaces count, and one too long is
	// refused rather than cut down to a broader search.
	wantIn(t, get(t, b, "/alice/app/-/search/feature?q="+url.QueryEscape(" t"), 200), "1 matching line", "Needle<mark> t</mark>oo")
	wantIn(t, get(t, b, "/alice/app/-/search/feature?q="+url.QueryEscape(strings.Repeat("说", 257)), 200), "at most 256 characters")
	wantIn(t, get(t, b, "/alice/app/-/search/feature?q="+url.QueryEscape(strings.Repeat("说", 256)), 200), "No text files")
	wantIn(t, get(t, b, "/alice/app", 200), `action="/alice/app/-/search/refs/heads/main"`,
		`href="/alice/app/-/archive/main.zip"`, `href="/alice/app/-/compare"`)

	// Archives: the tree under <repo>-<rev>/.
	resp, err := http.Get(r.srv.URL + "/alice/app/-/archive/feature.zip")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), `filename="app-feature.zip"`) {
		t.Fatalf("zip: %d %v", resp.StatusCode, resp.Header)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "app-feature/,app-feature/a.txt,app-feature/docs/,app-feature/docs/b.md" {
		t.Fatalf("zip: %v", names)
	}
	resp, err = http.Get(r.srv.URL + "/alice/app/-/archive/refs/tags/v1.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	names = nil
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag != tar.TypeXGlobalHeader {
			names = append(names, h.Name)
		}
	}
	resp.Body.Close()
	sort.Strings(names)
	if strings.Join(names, ",") != "app-v1/,app-v1/a.txt" {
		t.Fatalf("tar: %v", names)
	}
	for _, bad := range []string{"feature", "feature.rar", "nosuch.zip", "feature/a.txt.zip"} {
		if code, _ := b.get("/alice/app/-/archive/" + bad); code != http.StatusNotFound {
			t.Errorf("archive %s: %d", bad, code)
		}
	}
}

// A private repository's compare, blame, search and archives are its
// members' only, as its other pages are.
func TestExploreViewsPrivate(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	secret, _ := NewClient(w.srv.URL, w.aliceS, "alice/secret", w.s.As(w.aliceS))
	if err := secret.Create(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	anon := newBrowser(t, w.srv.URL)
	for _, p := range []string{"compare", "compare/main...dev", "blame/main/a.txt", "search?q=key", "archive/main.zip", "pulls", "pulls/1", "pulls/1/files"} {
		for _, b := range []*browser{bob, anon} {
			if code, body := b.get("/alice/secret/-/" + p); code != http.StatusNotFound || strings.Contains(body, "secret/-/") {
				t.Errorf("outsider %s: %d", p, code)
			}
		}
	}
}

func TestMarkMatches(t *testing.T) {
	for _, c := range []struct{ text, q, want string }{
		{"Hello hello", "HELLO", "<mark>Hello</mark> <mark>hello</mark>"},
		{"a<b>c", "<b>", "a<mark>&lt;b&gt;</mark>c"},
		{"文档 Doc", "doc", "文档 <mark>Doc</mark>"},
		{"none", "x", "none"},
	} {
		if got := string(markMatches(c.text, c.q)); got != c.want {
			t.Errorf("mark(%q, %q) = %q, want %q", c.text, c.q, got, c.want)
		}
	}
}

func TestFileType(t *testing.T) {
	for name, want := range map[string]string{
		"main.go": "go", "README.md": "md", "Makefile": "makefile", "go.mod": "deps", ".gitignore": "git",
		"a.YAML": "yml", "logo.PNG": "img", "noext": "", "x.weird": "", "LICENSE": "license",
	} {
		if got := fileType(name); got != want {
			t.Errorf("fileType(%q) = %q, want %q", name, got, want)
		}
	}
}

// A commit id draws as cells whose strength is its hex digits, in order;
// anything but hex draws nothing.
func TestGlyph(t *testing.T) {
	g := string(glyph("0f48c000", 1, 8, 3, 10, 1, false))
	for _, want := range []string{`<rect class="g0" x="0" y="0"`, `<rect class="g3" x="4" y="0"`, `<rect class="g1" x="8"`, `<rect class="g2" x="12"`, `viewBox="0 0 31 10"`} {
		if !strings.Contains(g, want) {
			t.Errorf("glyph lacks %q: %s", want, g)
		}
	}
	if strings.Count(g, "<rect") != 8 || strings.Contains(g, "--i") {
		t.Errorf("glyph: %s", g)
	}
	lg := string(glyph(strings.Repeat("a", 40), 2, 12, 8, 8, 2, true))
	if strings.Count(lg, "<rect") != 24 || !strings.Contains(lg, `x="110" y="10"`) || !strings.Contains(lg, `style="--i:23"`) {
		t.Errorf("large glyph: %s", lg)
	}
	for _, bad := range []string{"", "abc", `"><script>`, "zzzzzzzz"} {
		if g := glyph(bad, 1, 8, 3, 10, 1, false); g != "" {
			t.Errorf("glyph(%q) = %s", bad, g)
		}
	}
}

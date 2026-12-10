package gateway

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/repo"
)

// post sends an issue form, returning where it redirected to.
func post(t *testing.T, b *browser, path string, vals url.Values) string {
	t.Helper()
	if vals == nil {
		vals = url.Values{}
	}
	vals.Set("csrf", b.csrf("/"))
	code, body, hdr := b.form(path, vals)
	if code != http.StatusSeeOther {
		t.Fatalf("POST %s: %d %s", path, code, body)
	}
	return hdr.Get("Location")
}

func TestIssues(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	if err := w.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	anon := newBrowser(t, w.srv.URL)
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL) // signed in, no role in alice/app
	bob.signIn(w.bobK)

	if _, body := anon.get("/alice/app/-/issues"); !strings.Contains(body, "No open issues") || !strings.Contains(body, "Sign in to open an issue") {
		t.Fatalf("empty list:\n%s", body)
	}

	// Anyone signed in opens an issue on a public repository; its text is
	// Markdown, safely.
	loc := post(t, bob, "/alice/app/-/issues", url.Values{
		"title": {"Crash on <b>start</b>"},
		"body":  {"See #1, (#2) and **this**.\r\n\n<script>alert(1)</script>\n\nText <b>x</b> [x](javascript:alert(2)) a#1 #01 #3x `#4`"},
	})
	if loc != "/alice/app/-/issues/1" {
		t.Fatalf("opened at %q", loc)
	}
	_, page := anon.get(loc)
	for _, want := range []string{"Crash on &lt;b&gt;start&lt;/b&gt;", `<a href="/alice/app/-/issues/1">#1</a>`, `(<a href="/alice/app/-/issues/2">#2</a>)`, "<strong>this</strong>", "a#1 #01 #3x <code>#4</code>", "Sign in to comment"} {
		if !strings.Contains(page, want) {
			t.Fatalf("issue page lacks %q:\n%s", want, page)
		}
	}
	for _, bad := range []string{"<script>alert", "javascript:alert", "<b>start"} {
		if strings.Contains(page, bad) {
			t.Fatalf("issue page has %q", bad)
		}
	}
	if _, body := anon.get("/alice/app"); !strings.Contains(body, `Issues <span class="count">1</span>`) {
		t.Fatal("no open count in the tab")
	}

	// The conversation: comments, an author closing their own issue, an
	// admin reopening it.
	if loc := post(t, alice, "/alice/app/-/issues/1/comment", url.Values{"body": {"Thanks, looking."}}); loc != "/alice/app/-/issues/1#e1" {
		t.Fatalf("comment at %q", loc)
	}
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {"Fixed by a restart."}, "close": {"1"}})
	is, evs, _ := w.issue(t, 1)
	if is.IsOpen() || is.ClosedBy != addrOf(w.bobK) || is.Comments != 2 || len(evs) != 3 || evs[2].Kind != repo.EventClosed {
		t.Fatalf("after close: %+v %+v", is, evs)
	}
	if _, body := anon.get("/alice/app/-/issues?state=closed"); !strings.Contains(body, "Crash on") || !strings.Contains(body, "1 Closed") {
		t.Fatalf("closed list:\n%s", body)
	}
	post(t, alice, "/alice/app/-/issues/1/reopen", nil)

	// Bob may not edit Alice's comment, lock, or close someone else's issue.
	post(t, bob, "/alice/app/-/issues/1/c/1/edit", url.Values{"body": {"hijacked"}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "only its author edits") {
		t.Fatalf("edit someone else's comment: %q", fl)
	}
	post(t, bob, "/alice/app/-/issues/1/lock", nil)
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "only admins lock") {
		t.Fatalf("lock: %q", fl)
	}
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"Alice's own"}})
	post(t, bob, "/alice/app/-/issues/2/close", nil)
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/2")); !strings.Contains(fl, "only its author and people who can push") {
		t.Fatalf("close someone else's: %q", fl)
	}

	// Editing, retitling, removing.
	post(t, bob, "/alice/app/-/issues/1/edit", url.Values{"title": {"Crash on start"}, "body": {"Edited."}})
	post(t, alice, "/alice/app/-/issues/1/c/2/remove", nil)
	_, page = anon.get("/alice/app/-/issues/1")
	for _, want := range []string{"changed the title from <s>Crash on &lt;b&gt;start&lt;/b&gt;</s>", "<p>Edited.</p>", "This comment was removed by"} {
		if !strings.Contains(page, want) {
			t.Fatalf("issue page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "Fixed by a restart") {
		t.Fatal("a removed comment still shows")
	}

	// A locked issue takes comments from people who can push only.
	post(t, alice, "/alice/app/-/issues/1/lock", nil)
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {"me too"}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "locked") {
		t.Fatalf("comment on a locked issue: %q", fl)
	}
	post(t, alice, "/alice/app/-/issues/1/comment", url.Values{"body": {"Still on it."}})

	// Limits: a title's length, and an outsider's posts per hour.
	post(t, bob, "/alice/app/-/issues", url.Values{"title": {strings.Repeat("x", repo.MaxIssueTitle+1)}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/new")); !strings.Contains(fl, "longer than 256") {
		t.Fatalf("long title: %q", fl)
	}
	// Bob's issue and his comment (with its close) counted; his refused
	// and non-posting actions did not.
	posted := 0
	for i := 0; i < 2*issuePosts; i++ {
		post(t, bob, "/alice/app/-/issues/2/comment", url.Values{"body": {"spam"}})
		if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/2")); strings.Contains(fl, "in the last hour") {
			break
		}
		posted++
	}
	if posted != issuePosts-2 {
		t.Fatalf("bob posted %d more times before the limit, want %d", posted, issuePosts-2)
	}
	// The limit is for outsiders: Alice is not limited.
	for i := 0; i < issuePosts+1; i++ {
		post(t, alice, "/alice/app/-/issues/2/comment", url.Values{"body": {"note"}})
	}
	if fl := strings.ToLower(flashOf(t, alice, "/alice/app/-/issues/2")); fl != "" {
		t.Fatalf("alice limited: %q", fl)
	}

	// Turning issues off hides them and refuses writes; on again, they are back.
	post(t, alice, "/alice/app/-/settings/issues", url.Values{"on": {"0"}})
	if code, _ := anon.get("/alice/app/-/issues/1"); code != http.StatusNotFound {
		t.Fatalf("issues off: %d", code)
	}
	if _, body := anon.get("/alice/app"); strings.Contains(body, "/alice/app/-/issues") {
		t.Fatal("issues off: the tab still shows")
	}
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"while off"}})
	if fl := strings.ToLower(flashOf(t, alice, "/alice/app")); !strings.Contains(fl, "turned off") {
		t.Fatalf("open while off: %q", fl)
	}
	post(t, alice, "/alice/app/-/settings/issues", url.Values{"on": {"1"}})
	anon.get("/alice/app/-/issues/1")
	if _, body := anon.get("/alice/app/-/issues"); !strings.Contains(body, "Alice&#39;s own") {
		t.Fatal("issues back on: list lacks issue 2")
	}
	// Bob is no admin.
	post(t, bob, "/alice/app/-/settings/issues", url.Values{"on": {"0"}})
	if w.acl("app").NoIssues {
		t.Fatal("bob turned issues off")
	}
}

// A private repository's issues are its organization's members' only, and
// sealed in the stream like its refs.
func TestPrivateIssues(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	secret, _ := NewClient(w.srv.URL, w.aliceS, "alice/secret", w.s.As(w.aliceS))
	if err := secret.Create(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)

	post(t, alice, "/alice/secret/-/issues", url.Values{"title": {"launch plan"}, "body": {"the codes are 1234"}})
	if _, body := alice.get("/alice/secret/-/issues/1"); !strings.Contains(body, "launch plan") {
		t.Fatal("alice cannot read her issue")
	}
	if code, _ := bob.get("/alice/secret/-/issues/1"); code != http.StatusNotFound {
		t.Fatalf("outsider reads a private issue: %d", code)
	}
	if code, _, _ := bob.form("/alice/secret/-/issues", url.Values{"csrf": {bob.csrf("/")}, "title": {"hi"}}); code != http.StatusNotFound {
		t.Fatalf("outsider opens a private issue: %d", code)
	}
	rec, _ := w.gw.registry().Lookup(ctx, "alice")
	kvs, _ := w.s.Scan(ctx, rec.Stream, nil)
	seen := false
	for _, kv := range kvs {
		if strings.HasPrefix(string(kv.Key), "i/") {
			seen = true
		}
		if strings.Contains(string(kv.Value), "launch") || strings.Contains(string(kv.Value), "1234") {
			t.Fatalf("%s is not sealed: %s", kv.Key, kv.Value)
		}
	}
	if !seen {
		t.Fatal("no issue keys in the stream")
	}

	// Bob joins; he reads it now, and comments.
	w.join("member")
	post(t, bob, "/alice/secret/-/issues/1/comment", url.Values{"body": {"on it"}})
	if _, body := bob.get("/alice/secret/-/issues/1"); !strings.Contains(body, "on it") {
		t.Fatal("a member cannot comment")
	}
}

func TestIssueRefs(t *testing.T) {
	got := string(issueHTML("/a/b/-/issues/", "#7 x#8 &#9; #10b #11_ [#12](https://e.org) `#13` #0 #14."))
	re := regexp.MustCompile(`href="/a/b/-/issues/(\d+)"`)
	var ns []string
	for _, m := range re.FindAllStringSubmatch(got, -1) {
		ns = append(ns, m[1])
	}
	if strings.Join(ns, ",") != "7,14" {
		t.Fatalf("linked %v in %s", ns, got)
	}
}

func (w *webRig) issue(t *testing.T, n int) (*repo.Issue, []repo.IssueEvent, error) {
	t.Helper()
	tg, err := w.gw.resolve(context.Background(), "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	return tg.rp.Issue(context.Background(), n)
}

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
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
	shown, _, _ := w.issue(t, 1)
	post(t, bob, "/alice/app/-/issues/1/edit", url.Values{"title": {"Crash on start"}, "body": {"Edited."},
		"was_title": {shown.Title}, "was_body": {textHash(shown.Body)}})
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

	post(t, alice, "/alice/secret/-/issues", url.Values{"title": {"launch plan"}, "body": {"the code word is quokka"}})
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
		// Words no hex key or address in the stream can contain.
		if strings.Contains(string(kv.Value), "launch") || strings.Contains(string(kv.Value), "quokka") {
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

// Issues #34 and #35: after a member is removed, a private repository's
// issue writes are sealed under the new key (no maintenance key needed),
// a write sealed under the old one is refused in its transaction, and the
// removed member writes nothing, whatever they authored.
func TestIssueWritesAfterRemoval(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	w.join("member")
	secret, _ := NewClient(w.srv.URL, w.aliceS, "alice/secret", w.s.As(w.aliceS))
	if err := secret.Create(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	post(t, bob, "/alice/secret/-/issues", url.Values{"title": {"bob's"}, "body": {"before"}})

	stale, err := w.gw.resolve(ctx, "alice", "secret")
	if err != nil || stale.rr.Epoch != 1 {
		t.Fatalf("%+v %v", stale, err)
	}
	if err := w.wallet(w.aliceK).SetOrgMember(ctx, "alice", addrOf(w.bobK), "none"); err != nil {
		t.Fatal(err)
	}

	// A write resolved before the removal committed: refused.
	if _, err := stale.rp.OpenIssue(ctx, addrOf(w.aliceK), "late", "sealed with the old key", func(store.Tx) error { return nil }); !errors.Is(err, errKeyChanged) {
		t.Fatalf("a write under the old key: %v", err)
	}
	if err := stale.rp.UpdateIssue(ctx, 1, func(store.Tx, *repo.Issue) ([]repo.IssueEvent, error) {
		return []repo.IssueEvent{{Kind: repo.EventComment, Author: addrOf(w.aliceK), Body: "old key"}}, nil
	}); !errors.Is(err, errKeyChanged) {
		t.Fatalf("a comment under the old key: %v", err)
	}

	// Alice comments on the web: her comment is sealed under epoch 2 at
	// once, and the repository is re-sealed in the background (#87).
	post(t, alice, "/alice/secret/-/issues/1/comment", url.Values{"body": {"after removal"}})
	if fl := flashOf(t, alice, "/alice/secret/-/issues/1"); fl != "" {
		t.Fatalf("comment refused: %q", fl)
	}
	w.gw.WaitBackground()
	tg, err := w.gw.resolve(ctx, "alice", "secret")
	if err != nil || tg.rr.Epoch != 2 {
		t.Fatalf("not re-sealed: %+v %v", tg.rr, err)
	}
	k1, _ := tg.ring.RepoKey(1, tg.rr.ID)
	k2, _ := tg.ring.RepoKey(2, tg.rr.ID)
	rec := mustOrg(t, w.rig, "alice")
	kvs, _ := w.s.Scan(ctx, rec.Stream, []byte(tg.rp.IssuePrefix()))
	for _, kv := range kvs {
		if opensWith(k1, kv) {
			t.Fatalf("%s opens with the removed member's key", kv.Key)
		}
		if !opensWith(k2, kv) {
			t.Fatalf("%s does not open with the current key", kv.Key)
		}
	}
	if _, evs, err := tg.rp.Issue(ctx, 1); err != nil || len(evs) != 1 || evs[0].Body != "after removal" {
		t.Fatalf("timeline: %+v %v", evs, err)
	}

	// Bob, removed, writes nothing to his own issue: the web refuses him,
	// and so does the transaction, for a request already past that check.
	if code, _, _ := bob.form("/alice/secret/-/issues/1/close", url.Values{"csrf": {bob.csrf("/")}}); code != http.StatusNotFound {
		t.Fatalf("a removed member closes: %d", code)
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	err = tg.rp.UpdateIssue(ctx, 1, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
		if _, err := issueGuard(req, tg, tx, addrOf(w.bobK)); err != nil {
			return nil, err
		}
		return []repo.IssueEvent{{Kind: repo.EventComment, Author: addrOf(w.bobK), Body: "still here"}}, nil
	})
	if !errors.Is(err, repo.ErrNoRepo) {
		t.Fatalf("the guard let a removed member write: %v", err)
	}
}

// Issue #36: an author who cannot push keeps Close and Reopen on their
// locked issue, and still cannot comment.
func TestLockedIssueAuthorClosesAndReopens(t *testing.T) {
	w := newWebRig(t)
	if err := w.alice.Create(context.Background(), "public"); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	post(t, bob, "/alice/app/-/issues", url.Values{"title": {"bob's"}})
	post(t, alice, "/alice/app/-/issues/1/lock", nil)

	_, page := bob.get("/alice/app/-/issues/1")
	if !strings.Contains(page, `action="/alice/app/-/issues/1/close"`) || strings.Contains(page, "Add a comment") {
		t.Fatalf("locked issue, its author's page:\n%s", page)
	}
	post(t, bob, "/alice/app/-/issues/1/close", nil)
	_, page = bob.get("/alice/app/-/issues/1")
	if is, _, _ := w.issue(t, 1); is.IsOpen() || !strings.Contains(page, `action="/alice/app/-/issues/1/reopen"`) {
		t.Fatalf("after closing: %+v\n%s", is, page)
	}
	post(t, bob, "/alice/app/-/issues/1/reopen", nil)
	if is, _, _ := w.issue(t, 1); !is.IsOpen() {
		t.Fatal("not reopened")
	}
	// Someone else without push access sees neither.
	carol := newBrowser(t, w.srv.URL)
	carolK, _ := crypto.GenerateKey()
	carol.signIn(carolK)
	if _, page := carol.get("/alice/app/-/issues/1"); strings.Contains(page, "/close\"") {
		t.Fatal("a stranger sees Close on a locked issue")
	}
}

// Issue #37: posts that are not stored do not count against an outsider's
// hourly limit, and one that is counts once.
func TestRefusedPostsDoNotCount(t *testing.T) {
	w := newWebRig(t)
	if err := w.alice.Create(context.Background(), "public"); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"alice's"}})

	// Too long (in bytes: 3 per rune, under the browser's character limit).
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {strings.Repeat("€", repo.MaxIssueBody/3+1)}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "longer than") {
		t.Fatalf("oversized comment: %q", fl)
	}
	// A comment with a close he may not make: refused as a whole.
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {"closing"}, "close": {"1"}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "only its author") {
		t.Fatalf("close by a stranger: %q", fl)
	}
	// An issue whose body is too long.
	post(t, bob, "/alice/app/-/issues", url.Values{"title": {"t"}, "body": {strings.Repeat("x", repo.MaxIssueBody+1)}})

	for i := 0; i < issuePosts; i++ {
		post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {fmt.Sprintf("post %d", i)}})
		if fl := flashOf(t, bob, "/alice/app/-/issues/1"); fl != "" {
			t.Fatalf("post %d refused: %q", i, fl)
		}
	}
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {"one too many"}})
	if fl := strings.ToLower(flashOf(t, bob, "/alice/app/-/issues/1")); !strings.Contains(fl, "in the last hour") {
		t.Fatalf("post %d: %q", issuePosts+1, fl)
	}
	if is, _, _ := w.issue(t, 1); is.Comments != issuePosts || !is.IsOpen() {
		t.Fatalf("issue: %+v", is)
	}
}

func TestLimiterRefund(t *testing.T) {
	l := limiter{n: 2, window: time.Hour}
	t0 := time.Unix(1000, 0)
	if !l.allow("a", t0) || !l.allow("a", t0.Add(time.Second)) || l.allow("a", t0.Add(2*time.Second)) {
		t.Fatal("allow")
	}
	if !l.allow("b", t0) {
		t.Fatal("clients share a budget")
	}
	l.refund("a", t0.Add(time.Second))
	l.refund("a", t0.Add(time.Minute)) // never counted: no effect
	if !l.allow("a", t0.Add(3*time.Second)) || l.allow("a", t0.Add(4*time.Second)) {
		t.Fatal("after a refund")
	}
	if !l.allow("a", t0.Add(time.Hour+2*time.Second)) {
		t.Fatal("the window did not slide")
	}
}

// Concurrent posts number issues and timeline entries without gaps or
// repeats, and the counts add up.
func TestConcurrentIssueWrites(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	if err := w.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	tg, err := w.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	nums := make(chan int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			num, err := tg.rp.OpenIssue(ctx, addrOf(w.aliceK), fmt.Sprintf("issue %d", i), "", func(store.Tx) error { return nil })
			if err != nil {
				t.Error(err)
			}
			nums <- num
		}()
	}
	wg.Wait()
	close(nums)
	seen := map[int]bool{}
	for num := range nums {
		if seen[num] || num < 1 || num > n {
			t.Fatalf("issue number %d repeated or out of range", num)
		}
		seen[num] = true
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := tg.rp.UpdateIssue(ctx, 1, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
				evs := []repo.IssueEvent{{Kind: repo.EventComment, Author: addrOf(w.aliceK), Body: fmt.Sprint(i)}}
				if i%2 == 0 { // closes and reopens race too
					if is.IsOpen() {
						is.State = repo.IssueClosed
						evs = append(evs, repo.IssueEvent{Kind: repo.EventClosed, Author: addrOf(w.aliceK)})
					} else {
						is.State = repo.IssueOpen
						evs = append(evs, repo.IssueEvent{Kind: repo.EventReopened, Author: addrOf(w.aliceK)})
					}
				}
				return evs, nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	is, evs, err := tg.rp.Issue(ctx, 1)
	if err != nil || is.Comments != n || is.Seq != n+n/2 || len(evs) != is.Seq {
		t.Fatalf("issue %+v, %d events, %v", is, len(evs), err)
	}
	for i, e := range evs {
		if e.Seq != i+1 {
			t.Fatalf("timeline numbering: %d at %d", e.Seq, i)
		}
	}
	ix, _ := tg.rp.IssueCounts(ctx)
	all, _ := tg.rp.Issues(ctx)
	open := 0
	for _, is := range all {
		if is.IsOpen() {
			open++
		}
	}
	if ix.Last != n || ix.Open != open || len(all) != n {
		t.Fatalf("index %+v, %d issues, %d open", ix, len(all), open)
	}
}

// A private repository's settings change after a member's removal
// re-seals it first, like any other write: no maintenance key needed.
func TestSettingsAfterRemoval(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	w.join("member")
	secret, _ := NewClient(w.srv.URL, w.aliceS, "alice/secret", w.s.As(w.aliceS))
	if err := secret.Create(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	if err := w.wallet(w.aliceK).SetOrgMember(ctx, "alice", addrOf(w.bobK), "none"); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/secret/-/settings/issues", url.Values{})
	if fl := strings.ToLower(flashOf(t, alice, "/alice/secret/-/settings")); strings.Contains(fl, "try again") || strings.Contains(fl, "key") {
		t.Fatalf("settings refused: %q", fl)
	}
	if acl := w.acl("secret"); !acl.NoIssues {
		t.Fatal("issues not turned off")
	}
	if tg, _ := w.gw.resolve(ctx, "alice", "secret"); tg.rr.Epoch != 2 {
		t.Fatalf("not re-sealed: epoch %d", tg.rr.Epoch)
	}
}

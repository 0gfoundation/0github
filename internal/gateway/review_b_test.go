package gateway

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Follow-ups on the review of #74-#80, part 2.

// #69: a tag-only repository opens on its last tag that is a commit, past
// a tag of a file; with tags of files only, it lists its refs.
func TestTagOnlySkipsFileTags(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	v1 := r.file("f", "1\n", "one")
	blob := r.git("rev-parse", v1+":f")
	r.pushRefs(map[string]string{"refs/tags/v1": v1, "refs/tags/z-blob": blob})
	b := newBrowser(t, r.srv.URL)
	wantIn(t, get(t, b, "/alice/app", 200), `href="/alice/app/-/blob/refs/tags/v1/f"`)

	r2 := newRig(t)
	r2.alice.Create(ctx, "public")
	c := r2.file("f", "1\n", "one")
	r2.pushRefs(map[string]string{"refs/tags/only-blob": r2.git("rev-parse", c+":f")})
	code, _, h := newBrowser(t, r2.srv.URL).do("GET", "/alice/app", "", nil, nil)
	if code != 303 || h.Get("Location") != "/alice/app/-/refs" {
		t.Fatalf("tags of files only: %d %s", code, h.Get("Location"))
	}
}

// #68: a branch whose name is a tag's full name (refs/tags/v1) and that
// tag each open their own revision.
func TestBranchNamedLikeTagRef(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	tagged := r.file("f", "tag\n", "tag")
	branch := r.file("f", "branch\n", "branch")
	r.pushRefs(map[string]string{"refs/heads/main": branch, "refs/tags/v1": tagged, "refs/heads/refs/tags/v1": branch})
	b := newBrowser(t, r.srv.URL)
	refs := get(t, b, "/alice/app/-/refs", 200)
	wantIn(t, refs, `href="/alice/app/-/tree/refs/tags/v1"`, `href="/alice/app/-/tree/refs/heads/refs/tags/v1"`)
	for range 5 { // whatever order the refs come in
		if got := get(t, b, "/alice/app/-/raw/refs/tags/v1/f", 200); got != "tag\n" {
			t.Fatalf("the tag's file: %q", got)
		}
		if got := get(t, b, "/alice/app/-/raw/refs/heads/refs/tags/v1/f", 200); got != "branch\n" {
			t.Fatalf("the branch's file: %q", got)
		}
	}
}

// #66, #67: a type change of a file whose name git quotes, beside a
// deletion: each section keeps its file, and the deletion links to the
// parent.
func TestQuotedTypeChange(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.file(`a"q.txt`, "plain\n", "plain")
	r.file("target.txt", "t\n", "target")
	r.file("z.txt", "z\n", "z")
	os.Remove(filepath.Join(r.src, `a"q.txt`))
	os.Symlink("target.txt", filepath.Join(r.src, `a"q.txt`))
	r.git("rm", "-q", "z.txt")
	r.git("add", "-A")
	r.git("commit", "-qm", "type change")
	tip := r.git("rev-parse", "HEAD")
	parent := r.git("rev-parse", tip+"^")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	page := get(t, newBrowser(t, r.srv.URL), "/alice/app/-/commit/"+tip, 200)
	wantIn(t, page, `href="/alice/app/-/blob/`+parent+`/z.txt"`, `href="/alice/app/-/blob/`+tip+`/a%22q.txt"`)
	if n := strings.Count(page, `>z.txt<`); n != 1 {
		t.Fatalf("z.txt labels %d sections", n)
	}
}

// #60: an edit refused for a conflict keeps its text: the answer is the
// editor, with it beside the current version, and saving it applies it.
// A field the person did not change shows as it is now, and saving does
// not revert it (review of #60); nothing is kept on the gateway.
func TestConflictingEditKeepsDraft(t *testing.T) {
	w := newWebRig(t)
	w.alice.Create(context.Background(), "public")
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"Original"}, "body": {"Start"}})
	shown := url.Values{"was_title": {"Original"}, "was_body": {textHash("Start")}}
	first := url.Values{"title": {"Updated"}, "body": {"First edit"}}
	for k, v := range shown {
		first[k] = v
	}
	post(t, alice, "/alice/app/-/issues/1/edit", first)
	second := url.Values{"title": {"Original"}, "body": {"Second draft"}, "csrf": {alice.csrf("/")}}
	for k, v := range shown {
		second[k] = v
	}
	code, page, _ := alice.form("/alice/app/-/issues/1/edit", second)
	if code != http.StatusConflict {
		t.Fatalf("a conflicting edit: %d", code)
	}
	wantIn(t, page, "Second draft", "Current description", "First edit", `value="Updated"`,
		`name="was_title" value="Updated"`, `name="was_body" value="`+textHash("First edit")+`"`)
	if strings.Contains(page, `value="Original"`) {
		t.Fatalf("the untouched title shows as it was:\n%s", page)
	}
	// Saved as the editor came back (the title as shown).
	post(t, alice, "/alice/app/-/issues/1/edit", url.Values{"title": {"Updated"}, "body": {"Second draft"},
		"was_title": {"Updated"}, "was_body": {textHash("First edit")}})
	is, evs, _ := w.issue(t, 1)
	if is.Body != "Second draft" || is.Title != "Updated" {
		t.Fatalf("after saving the draft: %q %q", is.Title, is.Body)
	}
	retitles := 0
	for _, e := range evs {
		if e.Kind == repo.EventRetitled {
			retitles++
		}
	}
	if retitles != 1 {
		t.Fatalf("%d title changes, want the first edit's", retitles)
	}
	// Nothing was kept: the editor opened later is the plain one.
	if _, page := alice.get("/alice/app/-/issues/1?edit=issue"); strings.Contains(page, "(your edit)") {
		t.Fatal("a draft was kept on the gateway")
	}
}

// scanHookStreams runs fn before each Scan whose prefix holds match,
// while armed (outside transactions: a timeline read for a page).
type scanHookStreams struct {
	store.Streams
	match string
	armed atomic.Bool
	fn    func()
}

func (h *scanHookStreams) Scan(ctx context.Context, s store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if h.armed.Load() && strings.Contains(string(prefix), h.match) {
		h.fn()
	}
	return h.Streams.Scan(ctx, s, prefix)
}

// #102: a conflicting edit whose issue keeps changing while the answer is
// built (a comment between the issue read and the timeline scan, on every
// try) still answers with the refused text: 409, read-only, no form to
// resubmit on a mixed read; the stored edit is kept. Without the comments,
// the answer is the editor, as before.
func TestConflictingEditOnBusyIssueKeepsDraft(t *testing.T) {
	w := newWebRig(t)
	hook := &scanHookStreams{Streams: w.gw.Streams, match: "c/1/"}
	w.gw.Streams = hook // before any request reads it
	ctx := context.Background()
	w.alice.Create(ctx, "public")
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"Original"}, "body": {"Start"}})
	shown := url.Values{"was_title": {"Original"}, "was_body": {textHash("Start")}}
	first := url.Values{"title": {"Original"}, "body": {"already saved"}}
	for k, v := range shown {
		first[k] = v
	}
	post(t, alice, "/alice/app/-/issues/1/edit", first)

	tg, err := w.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	comments := 0
	hook.fn = func() {
		comments++
		err := tg.rp.UpdateIssue(ctx, 1, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
			return []repo.IssueEvent{{Kind: repo.EventComment, Author: repo.UserID(addrOf(w.aliceK)), Body: "busy"}}, nil
		})
		if err != nil {
			t.Errorf("comment: %v", err)
		}
	}
	const draft = "\n\na draft that <must> survive & keep &amp;, \"+%\" and 'quotes'\n\tlast line\n"
	checkDraft := func(page string, wantReadonly bool) {
		t.Helper()
		doc, err := html.Parse(strings.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		for n := range doc.Descendants() {
			if n.Type != html.ElementNode || n.Data != "textarea" ||
				!slices.Contains(n.Attr, html.Attribute{Key: "id", Val: "body"}) {
				continue
			}
			readonly := slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "readonly" })
			if readonly != wantReadonly {
				t.Errorf("draft textarea readonly = %t; want %t", readonly, wantReadonly)
			}
			if got := nodeText(n); got != draft {
				t.Errorf("draft textarea (readonly=%t) = %q; want %q", readonly, got, draft)
			}
			return
		}
		t.Fatal("response has no draft textarea")
	}
	second := url.Values{"title": {"Original"}, "body": {draft}, "csrf": {alice.csrf("/")}}
	for k, v := range shown {
		second[k] = v
	}
	hook.armed.Store(true)
	code, page, _ := alice.form("/alice/app/-/issues/1/edit", second)
	hook.armed.Store(false)
	if comments == 0 {
		t.Fatal("the hook did not run")
	}
	if code != http.StatusConflict {
		t.Fatalf("a conflicting edit on a busy issue: %d\n%s", code, page)
	}
	wantIn(t, page, "not saved", `href="/alice/app/-/issues/1"`)
	checkDraft(page, true)
	for _, bad := range []string{"was_title", "was_body", `action="/alice/app/-/issues/1/edit"`, "already saved"} {
		if strings.Contains(page, bad) {
			t.Fatalf("the recovery page holds %q:\n%s", bad, page)
		}
	}
	if strings.Contains(page, `id="title"`) {
		t.Fatalf("the title, which this edit left alone, shows:\n%s", page)
	}
	is, _, err := w.issue(t, 1)
	if err != nil || is.Body != "already saved" || is.Title != "Original" {
		t.Fatalf("stored: %+v %v", is, err)
	}

	// Quiet again: the same edit gets the editor.
	second["csrf"] = []string{alice.csrf("/")}
	code, page, _ = alice.form("/alice/app/-/issues/1/edit", second)
	if code != http.StatusConflict {
		t.Fatalf("a conflicting edit: %d", code)
	}
	wantIn(t, page, "Current description", "already saved",
		`name="was_body" value="`+textHash("already saved")+`"`)
	checkDraft(page, false)
}

// #15: a sweep cannot start an aged reservation, but a later pass can
// take it over once the reservation expires.
func TestSweepSkipsAgedClaim(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.gw.Grace = time.Hour
	r.alice.Create(ctx, "public")
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	_, _, id := orphanPack(t, r)
	rec := mustOrg(t, r, "alice")
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	agent, _, _ := r.gw.agent(ctx, rec)
	now := time.Now().Truncate(time.Second)
	r.gw.Now = func() time.Time { return now }
	if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 1 {
		t.Fatalf("claim: %v %v", got, err)
	}
	now = now.Add(40 * time.Minute)
	if started, err := r.gw.startDelete(ctx, tg, id, "test"); err != nil || started {
		t.Fatalf("start on an aged claim: %v %v", started, err)
	}
	// The aged claim holds until a pass takes it over, after the grace
	// period; that pass deletes on its own, fresh claim.
	if res, err := r.gw.sweep(ctx, tg, agent); err != nil || res.Deleted != 0 || res.Waiting != 1 {
		t.Fatalf("sweep while the claim holds: %+v %v", res, err)
	}
	now = now.Add(21 * time.Minute)
	if res, err := r.gw.sweep(ctx, tg, agent); err != nil || res.Deleted != 1 {
		t.Fatalf("sweep taking the claim over: %+v %v", res, err)
	}
}

// #56: set-up records the stream's id before creating it. A record that
// fails leaves nothing created; one recorded by another set-up still under
// way is waited for; one recorded long ago and never created is replaced.
func TestSetUpRecordsStreamFirst(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	var made atomic.Int32
	as := z.gw.As
	granted := &atomic.Bool{}
	granted.Store(true) // its grants do not fail: it only counts streams
	z.gw.As = func(k *ecdsa.PrivateKey) (Agent, error) {
		a, err := as(k)
		return failGrantOnce{a, granted, &made}, err
	}
	reg := z.gw.registry()
	// A first set-up 0G refuses (the key is unknown to it): nothing is
	// made, and nothing is left recorded to wait for.
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	z.noSetUp.Store(true)
	choose(t, carol, "carol")
	z.noSetUp.Store(false)
	if c, _ := reg.Lookup(ctx, "carol"); !c.Pending() || !c.Made.IsZero() {
		t.Fatalf("after a refused set-up: %+v", c)
	}
	// The record of the stream fails: it is not created.
	z.gw.Streams = failingUpdates{z.s}
	carol.form("/carol/-/setup", url.Values{"csrf": {carol.csrf("/")}})
	z.gw.Streams = z.s
	if made.Load() != 0 {
		t.Fatalf("%d streams made though the record of it failed", made.Load())
	}
	carol.form("/carol/-/setup", url.Values{"csrf": {carol.csrf("/")}})
	if c, _ := reg.Lookup(ctx, "carol"); c.Pending() || made.Load() != 1 {
		t.Fatalf("set-up: %+v, %d made", c, made.Load())
	}

	// Another set-up's record, recent, of a stream not created yet.
	dave := newBrowser(t, z.srv.URL)
	zgSignIn(t, dave, z.f, "dave@example.com")
	z.noSetUp.Store(true)
	choose(t, dave, "dave")
	z.noSetUp.Store(false)
	foreign := store.StreamIDFor("0x000000000000000000000000000000000000dEaD", "0github/dave")
	if err := reg.Made(ctx, "dave", foreign, store.StreamID{}, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	before := made.Load()
	dave.form("/dave/-/setup", url.Values{"csrf": {dave.csrf("/")}})
	if d, _ := reg.Lookup(ctx, "dave"); !d.Pending() || d.Made != foreign || made.Load() != before {
		t.Fatalf("set up over another set-up under way: %+v", d)
	}
	// Long ago: that set-up went away; this one makes and records its own.
	z.gw.Now = func() time.Time { return time.Now().Add(madeSetUpWait + time.Minute) }
	dave.form("/dave/-/setup", url.Values{"csrf": {dave.csrf("/")}})
	z.gw.Now = nil
	d, _ := reg.Lookup(ctx, "dave")
	if d.Pending() || d.Stream == foreign || made.Load() != before+1 {
		t.Fatalf("after the other set-up went away: %+v, %d made", d, made.Load()-before)
	}
	if _, err := z.s.Stream(ctx, d.Stream); err != nil {
		t.Fatalf("the recorded stream: %v", err)
	}
	// Review of #56: the stream taken for gone stays tracked, in case
	// that set-up was only slow and creates it yet; and it cannot bind.
	if !slices.Contains(d.Superseded, foreign) {
		t.Fatalf("the superseded stream is not tracked: %+v", d)
	}
	if _, err := reg.SetUp(ctx, "dave", foreign, time.Now().Unix()); err == nil {
		t.Fatal("a superseded set-up bound its stream")
	}
}

// Review of #56: a set-up whose record was replaced while it was still
// creating its stream does not bind it over the record's.
func TestSupersededSetUpDoesNotBind(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	reg := z.gw.registry()
	erin := newBrowser(t, z.srv.URL)
	zgSignIn(t, erin, z.f, "erin@example.com")
	z.noSetUp.Store(true)
	choose(t, erin, "erin")
	z.noSetUp.Store(false)
	a := store.StreamIDFor("0x000000000000000000000000000000000000aaaa", "0github/erin")
	b := store.StreamIDFor("0x000000000000000000000000000000000000bbbb", "0github/erin")
	if err := reg.Made(ctx, "erin", a, store.StreamID{}, 0); err != nil {
		t.Fatal(err)
	}
	if err := reg.Made(ctx, "erin", b, a, time.Now().Unix()); err != nil { // a taken for gone
		t.Fatal(err)
	}
	if _, err := reg.SetUp(ctx, "erin", a, time.Now().Unix()); !errors.Is(err, org.ErrMadeChanged) {
		t.Fatalf("the superseded set-up binding: %v", err)
	}
	if e, _ := reg.Lookup(ctx, "erin"); !e.Pending() || e.Made != b || !slices.Contains(e.Superseded, a) {
		t.Fatalf("after: %+v", e)
	}
}

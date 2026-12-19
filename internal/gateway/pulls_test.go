package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// move pushes, as alice through the gateway, refs to new values (""
// deletes) from what they hold now.
func (r *rig) move(refs map[string]string) { r.t.Helper(); r.moveVia(r.alice, refs) }

// moveVia is move through client c.
func (r *rig) moveVia(c *Client, refs map[string]string) {
	r.t.Helper()
	ctx := context.Background()
	st, err := c.Load(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	var wants, haves []string
	var us []repo.RefUpdate
	for _, e := range st.Refs {
		haves = append(haves, e.OID)
	}
	for name, oid := range refs {
		u := repo.RefUpdate{Name: name, New: oid}
		if e, ok := st.Refs[name]; ok {
			u.Old = e.OID
		}
		if oid != "" {
			wants = append(wants, oid)
		}
		us = append(us, u)
	}
	var pack *helper.PackFile
	if len(wants) > 0 {
		pack = r.pack(wants, haves)
	}
	res, _, err := c.Push(ctx, st.Gen, pack, us)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, x := range res {
		if x.Err != "" {
			r.t.Fatalf("push %s: %s", x.Name, x.Err)
		}
	}
}

func TestPullRequestFlow(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	w.alice.Create(ctx, "public")
	base := w.file("a.txt", "one\n", "base")
	w.git("checkout", "-q", "-b", "feature")
	w.file("b.txt", "b\n", "add b")
	head := w.file("c.txt", "c\n", "add c")
	w.git("checkout", "-q", "main")
	w.pushRefs(map[string]string{"refs/heads/main": base, "refs/heads/feature": head})
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	anon := newBrowser(t, w.srv.URL)

	// Anyone signed in opens one from the compare page.
	wantIn(t, get(t, anon, "/alice/app/-/compare/main...feature", 200), "Sign in</a> to open a pull request")
	page := get(t, bob, "/alice/app/-/compare/main...feature", 200)
	wantIn(t, page, "Open a pull request", `name="base" value="main"`, `name="head" value="feature"`)
	loc := post(t, bob, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"Add b and c"}, "body": {"See #1."}})
	if loc != "/alice/app/-/pulls/1" {
		t.Fatalf("opened at %s", loc)
	}
	// One open pull request per pair of branches.
	if loc := post(t, bob, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"again"}}); loc != "/alice/app/-/pulls/1" {
		t.Fatalf("second open went to %s", loc)
	}
	wantIn(t, get(t, bob, "/alice/app/-/compare/main...feature", 200), `href="/alice/app/-/pulls/1">Pull request #1</a> is open`)
	for _, bad := range []url.Values{
		{"base": {"main"}, "head": {"main"}, "title": {"x"}},
		{"base": {"main"}, "head": {"nosuch"}, "title": {"x"}},
		{"base": {"feature"}, "head": {"main"}, "title": {"nothing to merge"}},
		{"base": {"refs/tags/v1"}, "head": {"feature"}, "title": {"x"}},
	} {
		if loc := post(t, bob, "/alice/app/-/pulls", bad); !strings.Contains(loc, "/-/compare/") {
			t.Errorf("open %v went to %s", bad, loc)
		}
	}

	page = get(t, bob, "/alice/app/-/pulls/1", 200)
	wantIn(t, page, "Add b and c", "wants to merge 2 commits into", ">main</a>", ">feature</a>",
		"main can fast-forward to feature", "git fetch origin &amp;&amp; git push --force-with-lease=refs/heads/main:"+base+" origin "+head+":refs/heads/main", "Close pull request",
		`href="/alice/app/-/issues/1">#1</a>`, `<span class="count">1</span>`)
	wantIn(t, get(t, bob, "/alice/app/-/pulls/1/commits", 200), "add b", "add c")
	wantIn(t, get(t, anon, "/alice/app/-/refs", 200), `href="/alice/app/-/pulls/1"`)
	wantIn(t, get(t, bob, "/alice/app/-/pulls/1/files", 200), "b.txt", "c.txt", "&#43;c")
	if code, _ := bob.get("/alice/app/-/pulls/1/nosuch"); code != http.StatusNotFound {
		t.Fatalf("unknown tab: %d", code)
	}
	// Each number lives under its own path; the lists keep apart.
	if code, _ := bob.get("/alice/app/-/issues/1"); code != http.StatusSeeOther {
		t.Fatalf("issue path of a pull request: %d", code)
	}
	if strings.Contains(get(t, bob, "/alice/app/-/issues", 200), "Add b and c") {
		t.Fatal("the issue list shows a pull request")
	}
	wantIn(t, get(t, anon, "/alice/app/-/pulls", 200), "Add b and c", "1 Open", "0 Merged")
	post(t, bob, "/alice/app/-/pulls/1/comment", url.Values{"body": {"ready"}})
	wantIn(t, get(t, bob, "/alice/app/-/pulls/1", 200), "ready")

	// A push to head shows in the timeline.
	w.git("checkout", "-q", "feature")
	head2 := w.file("d.txt", "d\n", "add d")
	w.move(map[string]string{"refs/heads/feature": head2})
	wantIn(t, get(t, bob, "/alice/app/-/pulls/1", 200), "pushed to the branch", "wants to merge 3 commits")

	// A push that puts head into base merges it, by whoever pushed.
	w.move(map[string]string{"refs/heads/main": head2})
	is, _, err := w.gwRepo("app").Issue(ctx, 1)
	if err != nil || !is.IsMerged() || is.PR.MergeOID != head2 || is.PR.MergedBy == "" || is.IsOpen() {
		t.Fatalf("after the merging push: %+v %v", is.PR, err)
	}
	page = get(t, bob, "/alice/app/-/pulls/1", 200)
	wantIn(t, page, "Merged", "merged this in")
	// The header names who merged it (alice pushed), not who opened it.
	wantIn(t, page, shortAddr(addrOf(w.aliceK))+"</b> merged 3 commits into")
	if strings.Contains(page, shortAddr(addrOf(w.bobK))+"</b> merged") {
		t.Fatal("the header says the author merged it")
	}
	if strings.Contains(page, "Reopen pull request") {
		t.Fatal("a merged pull request offers to reopen")
	}
	post(t, bob, "/alice/app/-/pulls/1/reopen", nil)
	if is, _, _ := w.gwRepo("app").Issue(ctx, 1); is.IsOpen() {
		t.Fatal("a merged pull request reopened")
	}
	wantIn(t, get(t, anon, "/alice/app/-/pulls?state=merged", 200), "Add b and c", "0 Open", "1 Merged")
	ix, _ := w.gwRepo("app").IssueCounts(ctx)
	if ix.OpenPulls != 0 {
		t.Fatalf("open count after merge: %+v", ix)
	}

	// A deleted head: the pull request says so, closes, and does not
	// reopen until the branch is back.
	w.git("checkout", "-q", "-b", "gone", "main")
	gone := w.file("e.txt", "e\n", "add e")
	w.move(map[string]string{"refs/heads/gone": gone})
	if loc := post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"gone"}, "title": {"Add e"}}); loc != "/alice/app/-/pulls/2" {
		t.Fatalf("second pull at %s", loc)
	}
	w.move(map[string]string{"refs/heads/gone": ""})
	wantIn(t, get(t, alice, "/alice/app/-/pulls/2", 200), "The branch was deleted", "The branch gone is deleted")
	post(t, alice, "/alice/app/-/pulls/2/close", nil)
	post(t, alice, "/alice/app/-/pulls/2/reopen", nil)
	if is, _, _ := w.gwRepo("app").Issue(ctx, 2); is.IsOpen() {
		t.Fatal("reopened with its branch deleted")
	}
	// Closed pull requests do not follow their branches, but reopening
	// looks at the branch as it is now.
	w.move(map[string]string{"refs/heads/gone": gone})
	post(t, alice, "/alice/app/-/pulls/2/reopen", nil)
	if is, _, _ := w.gwRepo("app").Issue(ctx, 2); !is.IsOpen() || is.PR.HeadGone {
		t.Fatalf("not reopened with its branch back: %+v", is.PR)
	}
	post(t, alice, "/alice/app/-/pulls/2/close", nil)
	wantIn(t, get(t, alice, "/alice/app/-/pulls/2", 200), "Closed")
}

// gwRepo is repository name of alice's, as the gateway reads it.
func (r *rig) gwRepo(name string) *repo.Repo {
	r.t.Helper()
	t, err := r.gw.resolve(context.Background(), "alice", name)
	if err != nil {
		r.t.Fatal(err)
	}
	return t.rp
}

// A merge the gateway did not see happen (no write after the push) is
// noticed when the pull request is shown; merge status needs git 2.38.
func TestPullMergeSeenOnRead(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	w.alice.Create(ctx, "public")
	base := w.file("a.txt", "one\n", "base")
	w.git("checkout", "-q", "-b", "side")
	side := w.file("s.txt", "s\n", "side")
	w.git("checkout", "-q", "main")
	main2 := w.file("m.txt", "m\n", "main moves")
	w.pushRefs(map[string]string{"refs/heads/main": main2, "refs/heads/side": side})
	_ = base
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"side"}, "title": {"Side"}})
	page := get(t, alice, "/alice/app/-/pulls/1", 200)
	if gitx.CanMergeTree() {
		wantIn(t, page, "no conflicts with main")
	} else {
		wantIn(t, page, "not known here")
	}

	// Merge behind the gateway's back: straight into the store.
	w.git("merge", "-q", "--no-ff", "-m", "merge side", "side")
	merge := w.git("rev-parse", "HEAD")
	// Its objects arrive with a branch no pull request names.
	w.move(map[string]string{"refs/heads/tmp": merge})
	rp := w.gwRepo("app")
	st, _ := rp.Load(ctx)
	res, err := rp.Push(ctx, st.Gen, nil, []repo.RefUpdate{{Name: "refs/heads/main", Old: main2, New: merge}})
	if err != nil || res[0].Err != "" {
		t.Fatalf("direct push: %v %v", res, err)
	}
	wantIn(t, get(t, alice, "/alice/app/-/pulls", 200), "0 Open", "1 Merged")
	wantIn(t, get(t, alice, "/alice/app/-/pulls/1", 200), "Merged in")
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"main": "main", "feature/x-1.2_b": "feature/x-1.2_b", "a;b": "'a;b'", "$(x)": "'$(x)'", "it's": `'it'\''s'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

// updateHook runs fn once, just before the next transaction, when armed:
// a write that lands between a handler's reads and its transaction.
type updateHook struct {
	store.Streams
	armed atomic.Bool
	fn    func()
}

func (h *updateHook) Update(ctx context.Context, fn func(tx store.MultiTx) error) error {
	if h.armed.CompareAndSwap(true, false) {
		h.fn()
	}
	return h.Streams.Update(ctx, fn)
}

// prRig is a public repository with main at a base commit and branches
// pushed, and alice signed in.
func prRig(t *testing.T) (*webRig, *browser, *updateHook) {
	w := newWebRig(t)
	hook := &updateHook{Streams: w.gw.Streams}
	w.gw.Streams = hook
	w.alice.Create(context.Background(), "public")
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	return w, alice, hook
}

// pull reads pull request n as stored.
func (r *rig) pull(n int) *repo.Issue {
	r.t.Helper()
	is, err := r.gwRepo("app").IssueRecord(context.Background(), n)
	if err != nil {
		r.t.Fatal(err)
	}
	return is
}

// A push that lost a race (it committed before a pull request was opened
// on a branch that moved since) does not apply what it saw to it.
func TestPullStalePushDoesNotMerge(t *testing.T) {
	w, alice, _ := prRig(t)
	ctx := context.Background()
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "feature")
	b := w.file("b.txt", "b\n", "b")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/feature": b})
	w.move(map[string]string{"refs/heads/main": b})
	c := w.file("c.txt", "c\n", "c")
	w.move(map[string]string{"refs/heads/feature": c})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"C"}})
	// The push of main a→b, finishing only now, when feature held b.
	tg, err := w.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := tg.rp.Load(ctx)
	g, _, err := w.gw.mirror(ctx, tg, st)
	if err != nil {
		t.Fatal(err)
	}
	w.gw.afterPush(ctx, tg, g, []repo.RefUpdate{{Name: "refs/heads/main", Old: a, New: b}}, addrOf(w.aliceK))
	if is := w.pull(1); !is.IsOpen() || is.IsMerged() {
		t.Fatalf("a stale push merged it: %+v", is.PR)
	}
}

// Opening and reopening check the branches in their transaction: one
// deleted after the page read them refuses.
func TestPullOpenReopenRaceBranchDeletion(t *testing.T) {
	w, alice, hook := prRig(t)
	ctx := context.Background()
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "feature")
	b := w.file("b.txt", "b\n", "b")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/feature": b})
	deleteFeature := func() {
		rp := w.gwRepo("app")
		st, _ := rp.Load(ctx)
		if res, err := rp.Push(ctx, st.Gen, nil, []repo.RefUpdate{{Name: "refs/heads/feature", Old: b}}); err != nil || res[0].Err != "" {
			t.Errorf("delete: %v %v", res, err)
		}
	}
	hook.fn = deleteFeature
	hook.armed.Store(true)
	if loc := post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"B"}}); !strings.Contains(loc, "/-/compare/") {
		t.Fatalf("opened with its branch deleted meanwhile: %s", loc)
	}
	if ix, _ := w.gwRepo("app").IssueCounts(ctx); ix.Last != 0 || ix.OpenPulls != 0 {
		t.Fatalf("counts: %+v", ix)
	}

	w.move(map[string]string{"refs/heads/feature": b})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"B"}})
	post(t, alice, "/alice/app/-/pulls/1/close", nil)
	hook.armed.Store(true)
	post(t, alice, "/alice/app/-/pulls/1/reopen", nil)
	if is := w.pull(1); is.IsOpen() {
		t.Fatalf("reopened with its branch deleted meanwhile: %+v", is.PR)
	}
	if ix, _ := w.gwRepo("app").IssueCounts(ctx); ix.OpenPulls != 0 {
		t.Fatalf("counts: %+v", ix)
	}
}

// A closed or merged pull request shows the commits it had when it
// closed, against base as it then was.
func TestPullSnapshotsBase(t *testing.T) {
	w, alice, _ := prRig(t)
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "feature")
	b := w.file("b.txt", "b\n", "add b")
	c := w.file("c.txt", "c\n", "add c")
	w.git("checkout", "-q", "-b", "other", b)
	d := w.file("d.txt", "d\n", "add d")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/feature": c, "refs/heads/other": d})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"C"}})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"other"}, "title": {"D"}})
	w.move(map[string]string{"refs/heads/main": b})
	only := func(n int, want, not string) {
		t.Helper()
		page := get(t, alice, fmt.Sprintf("/alice/app/-/pulls/%d/commits", n), 200)
		wantIn(t, page, want)
		if strings.Contains(page, not) {
			t.Fatalf("pull request %d shows %q:\n%s", n, not, page)
		}
	}
	only(1, "add c", "add b")
	post(t, alice, "/alice/app/-/pulls/1/close", nil)
	only(1, "add c", "add b")
	// Merged by fast-forward from b: shown against b, not a.
	w.move(map[string]string{"refs/heads/main": d})
	if is := w.pull(2); !is.IsMerged() || is.PR.BaseOID != b {
		t.Fatalf("merged: %+v", is.PR)
	}
	only(2, "add d", "add b")
}

// Branches with no common history: no empty diff, no merge command.
func TestPullUnrelatedHistories(t *testing.T) {
	w, alice, _ := prRig(t)
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "--orphan", "lone")
	w.git("rm", "-q", "-rf", ".")
	l := w.file("l.txt", "l\n", "lone")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/lone": l})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"lone"}, "title": {"L"}})
	wantIn(t, get(t, alice, "/alice/app/-/pulls/1/files", 200), "share no history, so there is no diff")
	page := get(t, alice, "/alice/app/-/pulls/1", 200)
	wantIn(t, page, "lone and main share no history.")
	if strings.Contains(page, "git fetch origin") {
		t.Fatal("a merge command for unrelated histories")
	}
}

// A head deleted while the pull request is open cannot merge later; one
// deleted by the very push that merged it does merge.
func TestPullDeletedHeadMerge(t *testing.T) {
	w, alice, _ := prRig(t)
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "one")
	one := w.file("1.txt", "1\n", "one")
	w.git("checkout", "-q", "-b", "two", a)
	two := w.file("2.txt", "2\n", "two")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/one": one, "refs/heads/two": two})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"one"}, "title": {"One"}})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"two"}, "title": {"Two"}})
	w.move(map[string]string{"refs/heads/one": ""})
	if is := w.pull(1); !is.IsOpen() || !is.PR.HeadGone {
		t.Fatalf("after deleting its head: %+v", is.PR)
	}
	w.move(map[string]string{"refs/heads/main": one})
	get(t, alice, "/alice/app/-/pulls/1", 200)
	if is := w.pull(1); is.IsMerged() {
		t.Fatalf("a deleted head merged: %+v", is.PR)
	}
	w.git("checkout", "-q", "main")
	w.git("reset", "-q", "--hard", one)
	w.git("merge", "-q", "--no-ff", "-m", "merge two", "two")
	m := w.git("rev-parse", "HEAD")
	w.move(map[string]string{"refs/heads/main": m, "refs/heads/two": ""})
	if is := w.pull(2); !is.IsMerged() || is.PR.MergeOID != m || is.PR.BaseOID != one {
		t.Fatalf("merged and deleted in one push: %+v", is.PR)
	}
}

// A close that loses a race with a merging push (whose own write about the
// pull request was missed) leaves it merged; reopening a closed pull
// request whose head is already in base is refused, and its page shows
// (with the local store, which once deadlocked here).
func TestPullCloseAfterMergeAndReopen(t *testing.T) {
	w, alice, _ := prRig(t)
	ctx := context.Background()
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "one")
	one := w.file("1.txt", "1\n", "one")
	w.git("checkout", "-q", "-b", "two", a)
	two := w.file("2.txt", "2\n", "two")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/one": one, "refs/heads/two": two})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"one"}, "title": {"One"}})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"two"}, "title": {"Two"}})
	rp := w.gwRepo("app")
	st, _ := rp.Load(ctx)
	if res, err := rp.Push(ctx, st.Gen, nil, []repo.RefUpdate{{Name: "refs/heads/main", Old: a, New: one}}); err != nil || res[0].Err != "" {
		t.Fatalf("direct push: %v %v", res, err)
	}
	post(t, alice, "/alice/app/-/pulls/1/close", nil)
	if is := w.pull(1); !is.IsMerged() {
		t.Fatalf("closed rather than merged: %+v", is.PR)
	}

	post(t, alice, "/alice/app/-/pulls/2/close", nil)
	w.git("checkout", "-q", "main")
	w.git("reset", "-q", "--hard", one)
	w.git("merge", "-q", "--no-ff", "-m", "merge two", "two")
	m := w.git("rev-parse", "HEAD")
	w.move(map[string]string{"refs/heads/main": m})
	post(t, alice, "/alice/app/-/pulls/2/reopen", nil)
	if is := w.pull(2); is.IsOpen() {
		t.Fatalf("reopened with nothing left to merge: %+v", is.PR)
	}
	wantIn(t, get(t, alice, "/alice/app/-/pulls/2", 200), "Closed")
}

func TestMergeCommand(t *testing.T) {
	oid, bo := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	if got, want := mergeCommand(3, "main", "feature", bo, oid, true), "git fetch origin && git push --force-with-lease=refs/heads/main:"+bo+" origin "+oid+":refs/heads/main"; got != want {
		t.Errorf("fast-forward:\n%s\nwant\n%s", got, want)
	}
	got := mergeCommand(3, "main", "it's", bo, oid, false)
	want := "git fetch origin && git switch --detach " + bo + " && git merge --no-ff -m 'Merge pull request #3 from it'\\''s' " + oid + " && git push --force-with-lease=refs/heads/main:" + bo + " origin HEAD:refs/heads/main"
	if got != want {
		t.Errorf("merge:\n%s\nwant\n%s", got, want)
	}
}

// noIssueWrites refuses, while on, every write of an issue record: a
// gateway whose writes after a push are lost.
type noIssueWrites struct {
	store.Streams
	on atomic.Bool
}

func (n *noIssueWrites) Update(ctx context.Context, fn func(tx store.MultiTx) error) error {
	return n.Streams.Update(ctx, func(tx store.MultiTx) error { return fn(&noIssueTx{tx, n}) })
}

type noIssueTx struct {
	store.MultiTx
	n *noIssueWrites
}

func (t *noIssueTx) Put(s store.StreamID, key, value []byte) error {
	if t.n.on.Load() && strings.HasPrefix(string(key), "i/") {
		return errors.New("injected: issue write lost")
	}
	return t.MultiTx.Put(s, key, value)
}

// secondGateway is another gateway on the same store, with its own mirror
// and its writes after pushes lost: alice's client through it.
func (r *rig) secondGateway() *Client {
	r.t.Helper()
	streams := &noIssueWrites{Streams: r.s}
	streams.on.Store(true)
	gw2 := &Server{Streams: streams, Registry: r.gw.Registry, Principal: r.gw.Principal, Blobs: r.gw.Blobs, Ledger: r.gw.Ledger, Key: r.gw.Key, CacheDir: r.t.TempDir()}
	r.t.Cleanup(gw2.WaitBackground)
	srv := httptest.NewServer(gw2.Handler())
	r.t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, r.aliceS, "alice/app", r.s.As(r.aliceS))
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// A close or reopen whose transaction reads branches at commits this
// gateway's mirror lacks (another gateway just pushed them) catches up and
// judges them with their commits.
func TestPullPostCatchesUpMirror(t *testing.T) {
	w, alice, hook := prRig(t)
	other := w.secondGateway()
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "one")
	w.file("1.txt", "1\n", "one")
	w.git("checkout", "-q", "-b", "two", a)
	w.file("2.txt", "2\n", "two")
	w.git("checkout", "-q", "main")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/one": w.git("rev-parse", "one"), "refs/heads/two": w.git("rev-parse", "two")})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"one"}, "title": {"One"}})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"two"}, "title": {"Two"}})

	// Merged by a new merge commit through the other gateway, just as
	// this one closes it.
	w.git("merge", "-q", "--no-ff", "-m", "merge one", "one")
	m1 := w.git("rev-parse", "HEAD")
	hook.fn = func() { w.moveVia(other, map[string]string{"refs/heads/main": m1}) }
	hook.armed.Store(true)
	post(t, alice, "/alice/app/-/pulls/1/close", nil)
	if is := w.pull(1); !is.IsMerged() || is.PR.MergeOID != m1 {
		t.Fatalf("closed rather than merged: %+v", is.PR)
	}

	post(t, alice, "/alice/app/-/pulls/2/close", nil)
	w.git("merge", "-q", "--no-ff", "-m", "merge two", "two")
	m2 := w.git("rev-parse", "HEAD")
	hook.fn = func() { w.moveVia(other, map[string]string{"refs/heads/main": m2}) }
	hook.armed.Store(true)
	post(t, alice, "/alice/app/-/pulls/2/reopen", nil)
	if is := w.pull(2); is.IsOpen() {
		t.Fatalf("reopened with nothing left to merge: %+v", is.PR)
	}
}

// A form from a compare page that showed other commits than the branches
// now hold opens nothing.
func TestPullOpenFromStaleComparePage(t *testing.T) {
	w, alice, _ := prRig(t)
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "feature")
	b := w.file("b.txt", "b\n", "b")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/feature": b})
	wantIn(t, get(t, alice, "/alice/app/-/compare/main...feature", 200), `name="base_oid" value="`+a+`"`, `name="head_oid" value="`+b+`"`)
	c := w.file("c.txt", "c\n", "c")
	w.move(map[string]string{"refs/heads/feature": c})
	shown := url.Values{"base": {"main"}, "head": {"feature"}, "base_oid": {a}, "head_oid": {b}, "title": {"B"}}
	if loc := post(t, alice, "/alice/app/-/pulls", shown); !strings.Contains(loc, "/-/compare/") {
		t.Fatalf("opened from a stale page: %s", loc)
	}
	shown.Set("head_oid", c)
	if loc := post(t, alice, "/alice/app/-/pulls", shown); loc != "/alice/app/-/pulls/1" {
		t.Fatalf("open from a current page: %s", loc)
	}
}

// A merge whose write after the push was lost, repaired when the pull
// request is shown, keeps base as the merging push found it.
func TestPullRepairKeepsPreMergeBase(t *testing.T) {
	w, alice, _ := prRig(t)
	block := &noIssueWrites{Streams: w.gw.Streams}
	w.gw.Streams = block
	a := w.file("a.txt", "a\n", "a")
	w.git("checkout", "-q", "-b", "feature")
	b := w.file("b.txt", "b\n", "add b")
	c := w.file("c.txt", "c\n", "add c")
	w.pushRefs(map[string]string{"refs/heads/main": a, "refs/heads/feature": c})
	post(t, alice, "/alice/app/-/pulls", url.Values{"base": {"main"}, "head": {"feature"}, "title": {"C"}})
	w.move(map[string]string{"refs/heads/main": b})
	block.on.Store(true)
	w.move(map[string]string{"refs/heads/main": c})
	block.on.Store(false)
	if is := w.pull(1); !is.IsOpen() {
		t.Fatalf("the merge was written after all: %+v", is.PR)
	}
	page := get(t, alice, "/alice/app/-/pulls/1/commits", 200)
	if is := w.pull(1); !is.IsMerged() || is.PR.BaseOID != b {
		t.Fatalf("repaired: %+v", is.PR)
	}
	wantIn(t, page, "add c")
	if strings.Contains(page, "add b") {
		t.Fatal("the repaired pull request shows a commit base already had")
	}
}

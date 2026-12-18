package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/repo"
)

// move pushes, as alice through the gateway, refs to new values (""
// deletes) from what they hold now.
func (r *rig) move(refs map[string]string) {
	r.t.Helper()
	ctx := context.Background()
	st, err := r.alice.Load(ctx)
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
	res, _, err := r.alice.Push(ctx, st.Gen, pack, us)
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
		"main can fast-forward to feature", "git fetch origin &amp;&amp; git switch main", "Close pull request",
		`href="/alice/app/-/issues/1">#1</a>`, `<span class="count">1</span>`)
	wantIn(t, get(t, bob, "/alice/app/-/pulls/1/commits", 200), "add b", "add c")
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

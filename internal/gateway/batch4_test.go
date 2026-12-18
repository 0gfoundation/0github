package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/repo"
)

// Issue #71: the homepage's quick start names this site in 0git login,
// which fails on a fresh computer without -gateway.
func TestHomeQuickStartNamesGateway(t *testing.T) {
	w := newZGRig(t) // 0git login pairs through the account service
	_, body := newBrowser(t, w.srv.URL).get("/")
	if !strings.Contains(body, "0git login -gateway "+w.srv.URL) {
		t.Fatalf("quick start lacks the gateway:\n%s", body)
	}
}

// Issue #105: the empty repository page and the installer recommend
// 0git login only where it pairs (an account service is on); a wallet-only
// site shows the wallet's git config instead. The homepage's quick start
// creates the repository and stages a file before its first commit.
func TestSetupInstructionsFollowLogin(t *testing.T) {
	const login = "0git login -gateway "
	wallet := []string{"git config --global zerog.gateway ", "zerog.walletKeyFile", "zerog.keyFile"}
	quick := []string{"0git repo create 0g://ada/notes", "0git add README.md", `0git commit -m "Ship it"`,
		"0git push -u origin main", "[new branch]      main -&gt; main"}
	for _, on := range []bool{false, true} {
		var r *rig
		if on {
			r = newZGRig(t).rig
		} else {
			r = newRig(t)
		}
		r.alice.Create(context.Background(), "public")
		home := r.page("/", quick...)
		empty := r.page("/alice/app", "0git remote add origin 0g://alice/app &amp;&amp; 0git push origin HEAD:refs/heads/main")
		_, _, script := r.get("/install.sh")
		if strings.Contains(empty, "push -u") {
			t.Fatalf("an existing project's branch must keep its upstream (#115):\n%s", empty)
		}
		if strings.Contains(empty, "branch -M") {
			t.Fatalf("an existing project's main must not be renamed over (#109):\n%s", empty)
		}
		if strings.Contains(home, "commit -am") {
			t.Fatalf("quick start commits nothing:\n%s", home)
		}
		for _, body := range []string{home, empty} {
			if got := strings.Contains(body, login+r.srv.URL); got != on {
				t.Fatalf("account service %v: login shown %v in\n%s", on, got, body)
			}
			for _, w := range wallet {
				if got := strings.Contains(body, w); got == on {
					t.Fatalf("account service %v: %q shown %v in\n%s", on, w, got, body)
				}
			}
		}
		want := "ZEROGIT_LOGIN=no"
		if on {
			want = "ZEROGIT_LOGIN=yes"
		}
		if !strings.Contains(script, want) {
			t.Fatalf("install.sh lacks %s:\n%s", want, script)
		}
	}
}

// Issue #62: a comment posted with "close" on an issue someone closed
// meanwhile (a stale page) is kept, the issue stays closed, and no error
// is shown; one without the right to close is still refused.
func TestCloseAlreadyClosedKeepsComment(t *testing.T) {
	w := newWebRig(t)
	w.alice.Create(context.Background(), "public")
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"Bug"}, "body": {"b"}})
	post(t, alice, "/alice/app/-/issues/1/close", nil)
	post(t, alice, "/alice/app/-/issues/1/comment", url.Values{"body": {"Closing: fixed."}, "close": {"1"}})
	if fl := flashOf(t, alice, "/alice/app/-/issues/1"); strings.Contains(fl, "close or reopen an issue") {
		t.Fatalf("an error for a stale close: %q", fl)
	}
	is, evs, _ := w.issue(t, 1)
	if is.IsOpen() || len(evs) != 2 || evs[1].Kind != repo.EventComment || evs[1].Body != "Closing: fixed." {
		t.Fatalf("after a stale close: %+v %+v", is, evs)
	}
	// Reopening an open issue, likewise.
	post(t, alice, "/alice/app/-/issues/1/reopen", nil)
	post(t, alice, "/alice/app/-/issues/1/comment", url.Values{"body": {"Reopening."}, "reopen": {"1"}})
	if is, evs, _ := w.issue(t, 1); !is.IsOpen() || evs[len(evs)-1].Body != "Reopening." {
		t.Fatalf("after a stale reopen: %+v %+v", is, evs)
	}
	// Bob may not close alice's issue: his comment with close is refused.
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	post(t, bob, "/alice/app/-/issues/1/comment", url.Values{"body": {"x"}, "close": {"1"}})
	if fl := flashOf(t, bob, "/alice/app/-/issues/1"); !strings.Contains(fl, "close or reopen an issue") {
		t.Fatalf("bob closed: %q", fl)
	}
}

// Issue #60: two edit forms opened on the same issue. Each writes only the
// fields its person changed; a field changed meanwhile by the other is
// refused, not reverted; a form without the shown values (an older page)
// writes as before.
func TestConcurrentIssueEdits(t *testing.T) {
	w := newWebRig(t)
	w.alice.Create(context.Background(), "public")
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	post(t, alice, "/alice/app/-/issues", url.Values{"title": {"Title"}, "body": {"Body"}})
	_, page := alice.get("/alice/app/-/issues/1?edit=issue")
	wantIn(t, page, `name="was_title" value="Title"`, `name="was_body" value="`+textHash("Body")+`"`)
	shown := url.Values{"was_title": {"Title"}, "was_body": {textHash("Body")}}
	edit := func(title, body string) string {
		v := url.Values{"title": {title}, "body": {body}, "csrf": {alice.csrf("/")}}
		for k, x := range shown {
			v[k] = x
		}
		code, page, _ := alice.form("/alice/app/-/issues/1/edit", v)
		if code == http.StatusConflict {
			return page // the editor again, for review
		}
		if code != http.StatusSeeOther {
			t.Fatalf("edit: %d %s", code, page)
		}
		return flashOf(t, alice, "/alice/app/-/issues/1")
	}
	edit("New title", "Body") // the first form: a new title
	edit("Title", "New body") // the second, stale: a new body only
	is, _, _ := w.issue(t, 1)
	if is.Title != "New title" || is.Body != "New body" {
		t.Fatalf("after two edits: %q %q", is.Title, is.Body)
	}
	if fl := edit("Third title", "Body"); !strings.Contains(fl, "edited since you opened it") {
		t.Fatalf("a stale title edit over a newer title: %q", fl)
	}
	if is, _, _ := w.issue(t, 1); is.Title != "New title" {
		t.Fatalf("the newer title was reverted: %q", is.Title)
	}
	// A form without what it showed (an older page) is not written
	// blind: it comes back for review, and saving that applies it.
	code, page, _ := alice.form("/alice/app/-/issues/1/edit", url.Values{"title": {"Old form"}, "body": {"Old body"}, "csrf": {alice.csrf("/")}})
	if code != http.StatusConflict || !strings.Contains(page, "Old form") || !strings.Contains(page, "Old body") {
		t.Fatalf("an older form's edit: %d", code)
	}
	if is, _, _ := w.issue(t, 1); is.Title != "New title" {
		t.Fatalf("an older form's edit was written blind: %q", is.Title)
	}
	post(t, alice, "/alice/app/-/issues/1/edit", url.Values{"title": {"Old form"}, "body": {"Old body"},
		"was_title": {"New title"}, "was_body": {textHash("New body")}})
	if is, _, _ := w.issue(t, 1); is.Title != "Old form" || is.Body != "Old body" {
		t.Fatalf("the reviewed edit: %q %q", is.Title, is.Body)
	}
}

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Pull requests, on the web (docs/design/pull-requests.md):
//
//	GET  /{ns}/{name}/-/pulls[?state=merged|closed&q=…]   the list
//	GET  /{ns}/{name}/-/pulls/{n}[/commits|/files]
//	POST /{ns}/{name}/-/pulls                            open one (the compare page's form)
//	POST /{ns}/{name}/-/pulls/{n}/…                      as for issues
//
// A pull request is an issue with a PR part: its conversation, rules and
// rate limits are the issues'. It is merged by a push, never by the
// gateway: when its head commit is in its base, whoever moved the base
// merged it. The gateway notices after each push that moves a branch an
// open pull request names (afterPush), and again whenever a pull request
// is shown, in case a write after a push was lost.

type pullsData struct {
	State                string // open | merged | closed
	Q                    string
	Pulls                []repo.Issue
	Open, Merged, Closed int
}

// pullView is what a pull request's page shows besides the issue.
type pullView struct {
	Tab                string // conversation | commits | files
	Base, Head         string // short names
	BaseLink, HeadLink string // as the pages link them, "" if gone
	BaseOID, HeadOID   string // what is compared: live while open
	Commits            []gitx.Commit
	Count              int
	Stat               string
	Files              []diffFile
	Truncated          bool
	FastForward        bool
	Merge              gitx.MergeStatus
	Checked            bool // Merge holds an answer
	BaseGone, HeadGone bool
	CommitsGone        bool // a closed pull request's commits are no longer stored
	MergeCmd           string
	CanMergeHere       bool // the signed-in person can push base
	OpenPullsFor       int  // on the compare page: the open pull request for the pair
}

func (s *Server) uiPullsGet(w http.ResponseWriter, r *http.Request, rest []string) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Repo: b.rv, Tab: "pulls", Title: "Pull requests · " + b.rp.Name}
	if !b.rv.IssuesOn {
		s.notFound(w, r, pg, "This repository has no pull requests.")
		return
	}
	switch {
	case len(rest) == 0 || (len(rest) == 1 && rest[0] == ""):
		s.uiPullList(w, r, b, pg)
	case len(rest) == 1 && rest[0] == "new":
		http.Redirect(w, r, "/"+b.rp.Name+"/-/compare", http.StatusSeeOther)
	case len(rest) <= 2:
		n, err := strconv.Atoi(rest[0])
		if err != nil || n <= 0 || rest[0][0] == '0' {
			s.notFound(w, r, pg, "No such pull request.")
			return
		}
		tab := "conversation"
		if len(rest) == 2 {
			if rest[1] != "commits" && rest[1] != "files" {
				s.notFound(w, r, pg, "No such page.")
				return
			}
			tab = rest[1]
		}
		s.uiIssueWith(w, r, b, pg, n, nil, http.StatusOK, tab)
	default:
		s.notFound(w, r, pg, "No such page.")
	}
}

func (s *Server) uiPullList(w http.ResponseWriter, r *http.Request, b *browse, pg page) {
	all, err := b.rp.Issues(r.Context())
	if err != nil {
		s.uiError(w, err)
		return
	}
	d := pullsData{State: repo.IssueOpen, Q: strings.TrimSpace(r.URL.Query().Get("q"))}
	switch st := r.URL.Query().Get("state"); st {
	case "merged", repo.IssueClosed:
		d.State = st
	}
	q := strings.ToLower(d.Q)
	for _, is := range all {
		if !is.IsPull() {
			continue
		}
		if is.IsOpen() {
			// A merge the post-push write missed shows here as merged.
			if is2, changed := s.syncPull(r.Context(), b, &is); changed {
				is = *is2
			}
		}
		if q != "" && !strings.Contains(strings.ToLower(is.Title), q) && "#"+strconv.Itoa(is.N) != q {
			continue
		}
		state := is.State
		switch {
		case is.IsOpen():
			d.Open++
		case is.IsMerged():
			d.Merged++
			state = "merged"
		default:
			d.Closed++
		}
		if state == d.State {
			d.Pulls = append(d.Pulls, is)
		}
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "pulls.html", pg)
}

// pullFor fills a pull request's page: its branches, commits, diff and,
// while open, whether it can merge.
func (s *Server) pullFor(ctx context.Context, b *browse, is *repo.Issue, tab, user string) *pullView {
	pr := is.PR
	v := &pullView{Tab: tab, Base: shortName(pr.Base), Head: shortName(pr.Head), BaseOID: pr.BaseOID, HeadOID: pr.HeadOID}
	if e, ok := b.st.Refs[pr.Base]; ok {
		v.BaseLink = b.linkRef(pr.Base)
		if is.IsOpen() {
			v.BaseOID = e.OID
		}
	} else {
		v.BaseGone = true
	}
	if e, ok := b.st.Refs[pr.Head]; ok {
		v.HeadLink = b.linkRef(pr.Head)
		if is.IsOpen() {
			v.HeadOID = e.OID
		}
	} else {
		v.HeadGone = true
	}
	if !b.g.Has(v.BaseOID) || !b.g.Has(v.HeadOID) {
		v.CommitsGone = true
		return v
	}
	v.Count = b.g.CountRange(v.BaseOID, v.HeadOID)
	switch tab {
	case "commits":
		v.Commits, _ = b.g.LogRange(v.BaseOID, v.HeadOID, compareCommits)
	case "files":
		if mb, err := b.g.MergeBase(v.BaseOID, v.HeadOID); err == nil && mb != "" {
			if raw, truncated, err := b.g.Diff(v.HeadOID, mb, maxDiff); err == nil {
				if changes, err := b.g.Changes(v.HeadOID, mb); err == nil {
					v.Truncated = truncated
					v.Stat, v.Files = parseDiff(string(raw), changes, v.HeadOID, mb)
				}
			}
		}
	}
	if is.IsOpen() && !v.BaseGone && !v.HeadGone {
		v.FastForward = b.g.IsAncestor(v.BaseOID, v.HeadOID)
		if !v.FastForward {
			v.Merge, v.Checked = s.mergeStatus(ctx, b.g, v.BaseOID, v.HeadOID)
		}
		bq, hq := shellQuote(v.Base), shellQuote("origin/"+v.Head)
		v.MergeCmd = fmt.Sprintf("git fetch origin && git switch %s && git merge --ff-only %s && git merge %s && git push origin %s",
			bq, shellQuote("origin/"+v.Base), hq, bq)
		// A merge only adds to base, which writers may do to a protected
		// branch too.
		v.CanMergeHere = effective(b.st.ACL, b.rv.OrgRole, user) >= repo.RoleWriter
	}
	return v
}

// shellQuote quotes a branch name for a command shown to copy: a name
// may hold $, ; or backticks, which a shell would run.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// mergeCache keeps merge-tree's answers by commit pair: the same two
// commits always merge the same way.
var mergeCache = struct {
	sync.Mutex
	m map[string]gitx.MergeStatus
}{m: map[string]gitx.MergeStatus{}}

// mergeStatus is whether head merges into base cleanly, and whether that
// is known: unknown when git is older than 2.38, the heavy pool is full,
// or the check took too long.
func (s *Server) mergeStatus(ctx context.Context, g *gitx.Git, base, head string) (gitx.MergeStatus, bool) {
	key := base + ".." + head
	mergeCache.Lock()
	st, ok := mergeCache.m[key]
	mergeCache.Unlock()
	if ok {
		return st, true
	}
	if !gitx.CanMergeTree() {
		return gitx.MergeStatus{}, false
	}
	select {
	case heavySlots <- struct{}{}:
		defer func() { <-heavySlots }()
	default:
		return gitx.MergeStatus{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, heavyTimeout)
	defer cancel()
	st, err := g.MergeCheck(ctx, base, head)
	if err != nil || !st.Known {
		if err != nil && ctx.Err() == nil {
			s.logf("merge check %s: %v", key, err)
		}
		return gitx.MergeStatus{}, false
	}
	mergeCache.Lock()
	if len(mergeCache.m) > 1024 {
		clear(mergeCache.m)
	}
	mergeCache.m[key] = st
	mergeCache.Unlock()
	return st, true
}

// ---- noticing merges and branch moves ----

// pullChanges brings open pull request is up to date with its branches:
// refs holds the live value of each branch (absent when deleted), and
// by(ref) names who set a ref. It changes is and returns the timeline
// entries to add; none when nothing changed. Merged is when head's commit
// is in base: it is then closed as merged, by whoever set base.
func pullChanges(is *repo.Issue, refs map[string]string, g *gitx.Git, by func(ref string) string, now int64) []repo.IssueEvent {
	if is.PR == nil || !is.IsOpen() {
		return nil
	}
	pr := is.PR
	head, headOK := refs[pr.Head]
	base, baseOK := refs[pr.Base]
	tip := head
	if !headOK {
		tip = pr.HeadOID
	}
	if baseOK && tip != "" && g.Has(tip) && g.Has(base) && g.IsAncestor(tip, base) {
		who := by(pr.Base)
		pr.HeadOID, pr.Merged, pr.MergedBy, pr.MergeOID = tip, now, who, base
		is.State, is.Closed, is.ClosedBy = repo.IssueClosed, now, who
		return []repo.IssueEvent{{Kind: repo.EventMerged, Author: who, Body: base}}
	}
	var evs []repo.IssueEvent
	switch {
	case headOK && pr.HeadGone:
		pr.HeadGone, pr.HeadOID = false, head
		evs = append(evs, repo.IssueEvent{Kind: repo.EventHeadRestored, Author: by(pr.Head), Body: head})
	case headOK && head != pr.HeadOID:
		forced := !(g.Has(pr.HeadOID) && g.IsAncestor(pr.HeadOID, head))
		evs = append(evs, repo.IssueEvent{Kind: repo.EventHeadPushed, Author: by(pr.Head), Body: pr.HeadOID + ".." + head, Forced: forced})
		pr.HeadOID = head
	case !headOK && !pr.HeadGone:
		pr.HeadGone = true
		evs = append(evs, repo.IssueEvent{Kind: repo.EventHeadDeleted})
	}
	if len(evs) > 0 && baseOK {
		pr.BaseOID = base
	}
	return evs
}

// applyPull writes pullChanges for pull request n, if any, in a
// transaction that works them out again from the issue as it then is; it
// reports whether it wrote.
func (s *Server) applyPull(ctx context.Context, t *target, g *gitx.Git, n int, refs map[string]string, by func(string) string) (bool, error) {
	wrote := false
	err := t.rp.UpdateIssue(ctx, n, func(_ store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
		evs := pullChanges(is, refs, g, by, s.now().Unix())
		if len(evs) == 0 {
			return nil, errNoChange
		}
		wrote = true
		return evs, nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return wrote, err
}

var errNoChange = errors.New("no change")

// syncPull brings open pull request is up to date with the repository's
// refs as the page read them, and returns it as written when it changed.
func (s *Server) syncPull(ctx context.Context, b *browse, is *repo.Issue) (*repo.Issue, bool) {
	refs := branchValues(b.st)
	probe := *is
	if is.PR != nil {
		pr := *is.PR
		probe.PR = &pr
	}
	if len(pullChanges(&probe, refs, b.g, func(string) string { return "" }, 0)) == 0 {
		return is, false
	}
	by := s.refSetters(ctx, b.st)
	if _, err := s.applyPull(ctx, b.t, b.g, is.N, refs, by); err != nil {
		s.logf("pull %s#%d: %v", b.rp.Name, is.N, err)
		return is, false
	}
	is2, _, err := b.rp.Issue(ctx, is.N)
	if err != nil {
		return is, false
	}
	return is2, true
}

// branchValues is each branch's commit.
func branchValues(st *repo.State) map[string]string {
	refs := map[string]string{}
	for name, e := range st.Refs {
		if strings.HasPrefix(name, "refs/heads/") {
			refs[name] = e.OID
		}
	}
	return refs
}

// refSetters names who set each ref, from its signed statement: the
// person whose key signed it, or the key's address.
func (s *Server) refSetters(ctx context.Context, st *repo.State) func(string) string {
	cache := map[string]string{}
	return func(ref string) string {
		e, ok := st.Refs[ref]
		if !ok || e.Update == nil {
			return ""
		}
		signer := repo.Addr(e.Update.Signer)
		if who, ok := cache[signer]; ok {
			return who
		}
		who := signer
		if ko, err := s.registry().KeyOwner(ctx, signer); err == nil && ko != nil && ko.User != "" {
			who = ko.User
		}
		cache[signer] = who
		return who
	}
}

// afterPush updates the open pull requests that name a branch the push
// moved: merged, head pushed, head deleted or back. It runs after the
// push committed, and its failures are only logged: the pages correct a
// missed write when they show the pull request.
func (s *Server) afterPush(ctx context.Context, t *target, g *gitx.Git, st *repo.State, applied []repo.RefUpdate, user string) {
	moved := map[string]bool{}
	refs := branchValues(st)
	for _, u := range applied {
		if !strings.HasPrefix(u.Name, "refs/heads/") {
			continue
		}
		moved[u.Name] = true
		if u.New == "" {
			delete(refs, u.Name)
		} else {
			refs[u.Name] = u.New
		}
	}
	if len(moved) == 0 {
		return
	}
	rec, err := t.rp.OpenPullsByHead(ctx)
	if err != nil {
		s.logf("pulls %s: %v", t.name, err)
		return
	}
	by := func(string) string { return repo.UserID(user) }
	for head, es := range rec {
		for _, e := range es {
			if !moved[head] && !moved[e.Base] {
				continue
			}
			if wrote, err := s.applyPull(ctx, t, g, e.N, refs, by); err != nil {
				s.logf("pull %s#%d after push: %v", t.name, e.N, err)
			} else if wrote {
				s.logf("pull %s#%d updated by a push of %s", t.name, e.N, user)
			}
		}
	}
}

// ---- opening ----

// uiPullOpen opens a pull request from the compare page's form: base and
// head are branches as the pages link them.
func (s *Server) uiPullOpen(w http.ResponseWriter, r *http.Request) {
	user, ok := s.formUserMax(w, r, issueFormMax)
	if !ok {
		return
	}
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	base, head := fullRef(r.PostFormValue("base")), fullRef(r.PostFormValue("head"))
	back := "/" + b.rp.Name + "/-/compare/" + pathEscape(r.PostFormValue("base")) + "..." + pathEscape(r.PostFormValue("head"))
	fail := func(err error) {
		flash(w, "err", userMessage(err))
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
	if err := repo.CheckPullRefs(base, head); err != nil {
		fail(err)
		return
	}
	be, ok1 := b.st.Refs[base]
	he, ok2 := b.st.Refs[head]
	if !ok1 || !ok2 {
		fail(errors.New("both branches must exist"))
		return
	}
	if b.g.CountRange(be.OID, he.OID) == 0 {
		fail(fmt.Errorf("%s has nothing that %s lacks", shortName(head), shortName(base)))
		return
	}
	me := repo.UserID(user)
	var refund func()
	pr := repo.PullInfo{Base: base, Head: head, BaseOID: be.OID, HeadOID: he.OID}
	n, err := b.rp.OpenPull(ctx, me, r.PostFormValue("title"), normalizeText(r.PostFormValue("body")), pr, func(tx store.Tx) error {
		role, err := issueGuard(r, b.t, tx, user)
		if err != nil {
			return err
		}
		if role >= repo.RoleWriter || refund != nil {
			return nil
		}
		ok, back := s.issuePost(b.t, user)
		if !ok {
			return errTooMany
		}
		refund = back
		return nil
	})
	if err != nil {
		if refund != nil {
			refund()
		}
		var exists *repo.PullExistsError
		if errors.As(err, &exists) {
			flash(w, "err", userMessage(err))
			http.Redirect(w, r, fmt.Sprintf("/%s/-/pulls/%d", b.rp.Name, exists.N), http.StatusSeeOther)
			return
		}
		fail(err)
		return
	}
	s.logf("pull %s#%d opened by %s: %s into %s", b.rp.Name, n, me, head, base)
	http.Redirect(w, r, fmt.Sprintf("/%s/-/pulls/%d", b.rp.Name, n), http.StatusSeeOther)
}

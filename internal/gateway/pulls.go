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
	Unrelated          bool // the branches share no history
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
	mb, err := b.g.MergeBase(v.BaseOID, v.HeadOID)
	if err == nil && mb == "" {
		// Nothing to diff against, and nothing git merges by default.
		v.Unrelated = true
	}
	switch tab {
	case "commits":
		v.Commits, _ = b.g.LogRange(v.BaseOID, v.HeadOID, compareCommits)
	case "files":
		if mb != "" {
			if raw, truncated, err := b.g.Diff(v.HeadOID, mb, maxDiff); err == nil {
				if changes, err := b.g.Changes(v.HeadOID, mb); err == nil {
					v.Truncated = truncated
					v.Stat, v.Files = parseDiff(string(raw), changes, v.HeadOID, mb)
				}
			}
		}
	}
	if is.IsOpen() && !v.BaseGone && !v.HeadGone && !v.Unrelated {
		v.FastForward = b.g.IsAncestor(v.BaseOID, v.HeadOID)
		if !v.FastForward {
			v.Merge, v.Checked = s.mergeStatus(ctx, b.g, v.BaseOID, v.HeadOID)
		}
		v.MergeCmd = mergeCommand(is.N, v.Base, v.Head, v.BaseOID, v.HeadOID, v.FastForward)
		// A merge only adds to base, which writers may do to a protected
		// branch too.
		v.CanMergeHere = effective(b.st.ACL, b.rv.OrgRole, user) >= repo.RoleWriter
	}
	return v
}

// mergeCommand is the git to copy that merges the reviewed commits: head
// as the page showed it (not whatever the branch holds by the time it
// runs) into base as the page showed it, by commit id, so no local branch
// or ref named like origin/<base> can stand in for it. The push is leased
// on that base commit: it fails if base moved or was deleted meanwhile,
// rather than overwriting or recreating it.
func mergeCommand(n int, base, head, baseOID, headOID string, fastForward bool) string {
	dst := shellQuote("refs/heads/" + base)
	lease := "--force-with-lease=" + dst + ":" + baseOID
	if fastForward {
		return fmt.Sprintf("git fetch origin && git push %s origin %s:%s", lease, headOID, dst)
	}
	msg := shellQuote(fmt.Sprintf("Merge pull request #%d from %s", n, head))
	return fmt.Sprintf("git fetch origin && git switch --detach %s && git merge --no-ff -m %s %s && git push %s origin HEAD:%s",
		baseOID, msg, headOID, lease, dst)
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
//
// Every write about a pull request's branches reads them in its own
// transaction (repo.RefsIn), so it commits only if they still hold the
// values it judged: a push that lost a race cannot apply what it saw to a
// pull request opened or moved since. Who set a branch is worked out
// before the transaction (refWho), since looking a key's owner up reads
// the store, which must not happen inside one.

// setBy is who set a branch, and to what.
type setBy struct{ OID, Who string }

// refWho names who set branches, by full ref name.
type refWho map[string]setBy

// name is who set ref to e: as worked out beforehand if it still holds
// that value, else the address of the key that signed it.
func (m refWho) name(ref string, e repo.RefEntry) string {
	if x, ok := m[ref]; ok && x.OID == e.OID {
		return x.Who
	}
	if e.Update != nil {
		return repo.Addr(e.Update.Signer)
	}
	return ""
}

// pullChanges brings open pull request is up to date with its branches:
// refs holds their entries (absent when deleted), before what a push just
// moved them from (nil when not known), and who who set them. It changes
// is and returns the timeline entries to add; none when nothing changed.
//
// It is merged when head's commit is in base: it is then closed as merged,
// by whoever set base. A head deleted and gone when the pull request was
// last written cannot merge (docs/design/pull-requests.md §6); one deleted
// by the same push that merged it, or after a write that was missed, has
// its last known commit checked instead.
func pullChanges(is *repo.Issue, refs map[string]repo.RefEntry, before map[string]string, g *gitx.Git, who refWho, now int64) []repo.IssueEvent {
	if is.PR == nil || !is.IsOpen() {
		return nil
	}
	pr := is.PR
	he, headOK := refs[pr.Head]
	be, baseOK := refs[pr.Base]
	head, base := he.OID, be.OID
	tip := head
	if !headOK {
		tip = ""
		if !pr.HeadGone {
			tip = pr.HeadOID
		}
	}
	if baseOK && tip != "" && g.Has(tip) && g.Has(base) && g.IsAncestor(tip, base) {
		by := who.name(pr.Base, be)
		from := before[pr.Base]
		if from == "" && be.Update != nil && be.Update.New == base {
			// Not seen by the push itself (its write was missed): the
			// signed statement that set base says what it moved from.
			from = be.Update.Old
		}
		pr.BaseOID = preMerge(g, pr.BaseOID, from, base, tip)
		pr.HeadOID, pr.Merged, pr.MergedBy, pr.MergeOID = tip, now, by, base
		is.State, is.Closed, is.ClosedBy = repo.IssueClosed, now, by
		return []repo.IssueEvent{{Kind: repo.EventMerged, Author: by, Body: base}}
	}
	var evs []repo.IssueEvent
	switch {
	case headOK && pr.HeadGone:
		pr.HeadGone, pr.HeadOID = false, head
		evs = append(evs, repo.IssueEvent{Kind: repo.EventHeadRestored, Author: who.name(pr.Head, he), Body: head})
	case headOK && head != pr.HeadOID:
		forced := !(g.Has(pr.HeadOID) && g.IsAncestor(pr.HeadOID, head))
		evs = append(evs, repo.IssueEvent{Kind: repo.EventHeadPushed, Author: who.name(pr.Head, he), Body: pr.HeadOID + ".." + head, Forced: forced})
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

// preMerge is base as it was just before the push that merged tip, which
// a merged pull request's commits are shown against: what the push moved
// it from when known (from the push, or the signed statement that set
// base); else, for a merge commit that brought tip in through
// a later parent, its first parent; else the base last written (stored).
func preMerge(g *gitx.Git, stored, from, merge, tip string) string {
	if from != "" && from != merge && g.Has(from) && !g.IsAncestor(tip, from) {
		return from
	}
	if merge != tip {
		if c, err := g.CommitInfo(merge); err == nil && len(c.Parents) > 1 && !g.IsAncestor(tip, c.Parents[0]) {
			return c.Parents[0]
		}
	}
	return stored
}

// applyPull writes pullChanges for open pull request n, if any, reading
// its branches in the transaction; it reports whether it wrote.
func (s *Server) applyPull(ctx context.Context, t *target, g *gitx.Git, n int, before map[string]string, who refWho) (bool, error) {
	err := t.rp.UpdateIssue(ctx, n, func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
		if !is.IsPull() || !is.IsOpen() {
			return nil, errNoChange
		}
		refs, err := t.rp.RefsIn(ctx, tx, is.PR.Base, is.PR.Head)
		if err != nil {
			return nil, err
		}
		if !hasAll(g, refs) {
			// Moved since, by another gateway: left to the next push or
			// read, which sees their commits.
			return nil, errNoChange
		}
		evs := pullChanges(is, refs, before, g, who, s.now().Unix())
		if len(evs) == 0 {
			return nil, errNoChange
		}
		return evs, nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return err == nil, err
}

var errNoChange = errors.New("no change")

// errMirrorBehind is a transaction that read branches at commits the
// mirror does not hold yet.
var errMirrorBehind = errors.New("the branches moved just now: try again")

// hasAll reports whether the mirror holds every ref's commit.
func hasAll(g *gitx.Git, refs map[string]repo.RefEntry) bool {
	for _, e := range refs {
		if !g.Has(e.OID) {
			return false
		}
	}
	return true
}

var errBranchesMoved = errors.New("a branch moved or was deleted just now: look at the comparison again")

// syncPull brings open pull request is up to date with the repository's
// branches, when the refs the page read differ from it, and returns it as
// written when it changed.
func (s *Server) syncPull(ctx context.Context, b *browse, is *repo.Issue) (*repo.Issue, bool) {
	probe := *is
	if is.PR != nil {
		pr := *is.PR
		probe.PR = &pr
	}
	if len(pullChanges(&probe, b.st.Refs, nil, b.g, nil, 0)) == 0 {
		return is, false
	}
	who := s.refSetters(ctx, b.st, is.PR.Base, is.PR.Head)
	if wrote, err := s.applyPull(ctx, b.t, b.g, is.N, nil, who); err != nil || !wrote {
		if err != nil {
			s.logf("pull %s#%d: %v", b.rp.Name, is.N, err)
		}
		return is, false
	}
	is2, _, err := b.rp.Issue(ctx, is.N)
	if err != nil {
		return is, false
	}
	return is2, true
}

// refSetters names who set each of refs as st holds them, from its signed
// statement: the person whose key signed it, or the key's address.
func (s *Server) refSetters(ctx context.Context, st *repo.State, refs ...string) refWho {
	out := refWho{}
	names := map[string]string{}
	for _, ref := range refs {
		e, ok := st.Refs[ref]
		if !ok || e.Update == nil {
			continue
		}
		signer := repo.Addr(e.Update.Signer)
		who, ok := names[signer]
		if !ok {
			who = signer
			if ko, err := s.registry().KeyOwner(ctx, signer); err == nil && ko != nil && ko.User != "" {
				who = ko.User
			}
			names[signer] = who
		}
		out[ref] = setBy{OID: e.OID, Who: who}
	}
	return out
}

// afterPush updates the open pull requests that name a branch the push
// moved: merged, head pushed, head deleted or back. It runs after the
// push committed, and its failures are only logged: the pages correct a
// missed write when they show the pull request, though not every one
// (a merge missed here is lost if head moves on before anyone looks;
// docs/design/pull-requests.md §5.1).
func (s *Server) afterPush(ctx context.Context, t *target, g *gitx.Git, applied []repo.RefUpdate, user string) {
	moved := map[string]bool{}
	before := map[string]string{}
	who := refWho{}
	for _, u := range applied {
		if !strings.HasPrefix(u.Name, "refs/heads/") {
			continue
		}
		moved[u.Name] = true
		before[u.Name] = u.Old
		if u.New != "" {
			who[u.Name] = setBy{OID: u.New, Who: repo.UserID(user)}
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
	for head, es := range rec {
		for _, e := range es {
			if !moved[head] && !moved[e.Base] {
				continue
			}
			if wrote, err := s.applyPull(ctx, t, g, e.N, before, who); err != nil {
				s.logf("pull %s#%d after push: %v", t.name, e.N, err)
			} else if wrote {
				s.logf("pull %s#%d updated by a push of %s", t.name, e.N, user)
			}
		}
	}
}

// ---- posts: close and reopen ----

// pullPost is what a post to a pull request needs to look at its
// branches: worked out before its transaction, then the branches as the
// transaction read them. A nil *pullPost is a post to an issue.
type pullPost struct {
	g    *gitx.Git
	who  refWho
	live map[string]repo.RefEntry
}

// pullPostFor prepares a post to issue n, nil when it is no pull request.
func (s *Server) pullPostFor(ctx context.Context, t *target, n int) (*pullPost, error) {
	is, err := t.rp.IssueRecord(ctx, n)
	if err != nil || !is.IsPull() {
		return nil, err
	}
	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, err
	}
	g, st, err := s.mirror(ctx, t, st)
	if err != nil {
		return nil, err
	}
	return &pullPost{g: g, who: s.refSetters(ctx, st, is.PR.Base, is.PR.Head)}, nil
}

// wrap runs fn, a post's change, after reading the pull request's
// branches in the transaction and bringing it up to date with them: a
// close that loses a race with a merging push finds it merged. preN is
// set to the number of timeline entries that adds before fn's.
func (p *pullPost) wrap(ctx context.Context, t *target, now int64, preN *int, fn func(store.Tx, *repo.Issue) ([]repo.IssueEvent, error)) func(store.Tx, *repo.Issue) ([]repo.IssueEvent, error) {
	if p == nil {
		return fn
	}
	return func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
		*preN, p.live = 0, nil
		var pre []repo.IssueEvent
		if is.IsPull() {
			live, err := t.rp.RefsIn(ctx, tx, is.PR.Base, is.PR.Head)
			if err != nil {
				return nil, err
			}
			if !hasAll(p.g, live) {
				return nil, errMirrorBehind
			}
			p.live = live
			pre = pullChanges(is, live, nil, p.g, p.who, now)
			*preN = len(pre)
		}
		evs, err := fn(tx, is)
		if err != nil {
			return nil, err
		}
		return append(pre, evs...), nil
	}
}

// reopen checks that closed pull request is may reopen, against its
// branches as they are now (a closed pull request does not follow them),
// and takes them up.
func (p *pullPost) reopen(is *repo.Issue) error {
	if p == nil || p.live == nil {
		return errors.New("the pull request changed just now: try again")
	}
	pr := is.PR
	head, headOK := p.live[pr.Head]
	base, baseOK := p.live[pr.Base]
	switch {
	case is.IsMerged():
		return errors.New("a merged pull request cannot be reopened")
	case !headOK:
		return errors.New("its branch is deleted: push it again to reopen the pull request")
	case !baseOK:
		return fmt.Errorf("the branch it would merge into, %s, is deleted", shortName(pr.Base))
	case p.g.Has(head.OID) && p.g.Has(base.OID) && p.g.IsAncestor(head.OID, base.OID):
		return fmt.Errorf("%s already has every commit of %s: there is nothing left to merge", shortName(pr.Base), shortName(pr.Head))
	}
	pr.HeadGone, pr.HeadOID, pr.BaseOID = false, head.OID, base.OID
	return nil
}

// snapshot keeps an open pull request's branches as they are now, for
// showing its commits once it is closed.
func (p *pullPost) snapshot(is *repo.Issue) {
	if p == nil {
		return
	}
	if e, ok := p.live[is.PR.Base]; ok {
		is.PR.BaseOID = e.OID
	}
	if e, ok := p.live[is.PR.Head]; ok {
		is.PR.HeadOID = e.OID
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
	// The commits the compare page showed (a form from an older page
	// carries none): opened only if the branches are still there.
	if want := r.PostFormValue("base_oid"); want != "" && want != be.OID {
		fail(errBranchesMoved)
		return
	}
	if want := r.PostFormValue("head_oid"); want != "" && want != he.OID {
		fail(errBranchesMoved)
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
		// The branches as checked above, or the pull request is not
		// opened: one deleted or moved meanwhile is looked at again.
		live, err := b.rp.RefsIn(ctx, tx, base, head)
		if err != nil {
			return err
		}
		if live[base].OID != be.OID || live[head].OID != he.OID {
			return errBranchesMoved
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

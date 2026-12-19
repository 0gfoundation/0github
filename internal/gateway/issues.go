package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Issues, on the web:
//
//	GET  /{ns}/{name}/-/issues[?state=closed&q=…]   the list
//	GET  /{ns}/{name}/-/issues/new                  the form
//	GET  /{ns}/{name}/-/issues/{n}[?edit=issue|<seq>]
//	POST /{ns}/{name}/-/issues                      open one
//	POST /{ns}/{name}/-/issues/{n}/{comment|close|reopen|edit|lock|unlock}
//	POST /{ns}/{name}/-/issues/{n}/c/{seq}/{edit|remove}
//
// Who may do what: anyone who can read the repository and is signed in
// opens issues and comments (in a private repository, its organization's
// members); the author or anyone who can push closes and reopens; the
// author or an admin edits an issue; the author edits a comment, and the
// author or an admin removes it; admins lock an issue, after which only
// those who can push comment. Every check runs in the transaction that
// writes, against the repository's permissions and the organization's
// members as of that transaction. People without a role in the repository
// may post issuePosts an hour to it, which bounds what strangers can add
// to its owner's storage bill.

const (
	issuePosts   = 20
	issueFormMax = 256 << 10 // the form around a body of up to repo.MaxIssueBody
)

// errIssuesOff refuses writes to a repository whose issues are off.
var errIssuesOff = errors.New("issues are turned off for this repository")

// ---- Markdown, with #<n> linking to issue n ----

var issueBaseKey = parser.NewContextKey()

var issueMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithASTTransformers(util.Prioritized(issueRefs{}, 900))),
) // raw HTML and javascript: links are dropped (no WithUnsafe)

// issueRefs makes #12 a link to issue 12 in text (not in code or in a
// link), when it stands alone: not in a word ("a#12"), an entity ("&#12;")
// or a longer token ("#12a"), and not #0….
type issueRefs struct{}

func (issueRefs) Transform(doc *ast.Document, reader text.Reader, pc parser.Context) {
	base, _ := pc.Get(issueBaseKey).(string)
	if base == "" {
		return
	}
	src := reader.Source()
	var texts []*ast.Text
	ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n.Kind() {
		case ast.KindLink, ast.KindAutoLink, ast.KindImage, ast.KindCodeSpan, ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindHTMLBlock, ast.KindRawHTML:
			return ast.WalkSkipChildren, nil
		}
		if t, ok := n.(*ast.Text); ok && !t.IsRaw() {
			texts = append(texts, t)
		}
		return ast.WalkContinue, nil
	})
	for _, t := range texts {
		linkRefs(t, src, base)
	}
}

// linkRefs splits t around the issue references in it.
func linkRefs(t *ast.Text, src []byte, base string) {
	seg := t.Segment
	parent := t.Parent()
	at := seg.Start // the start of the text not yet placed
	for i := seg.Start; i < seg.Stop; i++ {
		if src[i] != '#' {
			continue
		}
		if i > 0 {
			p, _ := utf8.DecodeLastRune(src[:i])
			if unicode.IsLetter(p) || unicode.IsDigit(p) || p == '_' || p == '&' || p == '/' {
				continue
			}
		}
		j := i + 1
		for j < seg.Stop && src[j] >= '0' && src[j] <= '9' {
			j++
		}
		if j == i+1 || j-i > 10 || src[i+1] == '0' {
			continue
		}
		if j < len(src) {
			if n, _ := utf8.DecodeRune(src[j:]); unicode.IsLetter(n) || unicode.IsDigit(n) || n == '_' {
				continue
			}
		}
		if at < i {
			parent.InsertBefore(parent, t, ast.NewTextSegment(text.NewSegment(at, i)))
		}
		link := ast.NewLink()
		link.Destination = []byte(base + string(src[i+1:j]))
		link.AppendChild(link, ast.NewTextSegment(text.NewSegment(i, j)))
		parent.InsertBefore(parent, t, link)
		at = j
		i = j - 1
	}
	if at == seg.Start {
		return
	}
	t.Segment = text.NewSegment(at, seg.Stop) // keeps its line break
}

// issueHTML renders an issue's or a comment's Markdown; base is the issues'
// path ("/ns/name/-/issues/").
func issueHTML(base, src string) template.HTML {
	ctx := parser.NewContext()
	ctx.Set(issueBaseKey, base)
	var buf bytes.Buffer
	if err := issueMarkdown.Convert([]byte(src), &buf, parser.WithContext(ctx)); err != nil {
		return template.HTML("<pre>" + template.HTMLEscapeString(src) + "</pre>")
	}
	return template.HTML(buf.String()) // goldmark escapes text and drops raw HTML
}

// ---- pages ----

type issuesData struct {
	State        string // open | closed
	Q            string
	Issues       []repo.Issue
	Open, Closed int
}

type issueData struct {
	Issue      *repo.Issue
	Noun       string    // "issue" or "pull request"
	Pull       *pullView // set on a pull request
	Body       template.HTML
	Events     []eventView
	Base       string
	Editing    string      // "issue", a comment's seq, or ""
	Draft      *issueDraft // an edit refused for a conflict, shown for review
	CanComment bool
	CanClose   bool
	CanEdit    bool // the issue
	CanLock    bool
	Locked     string // why the signed-in person cannot comment, if so
}

type eventView struct {
	repo.IssueEvent
	HTML      template.HTML
	CanEdit   bool
	CanRemove bool
}

func (s *Server) uiIssuesGet(w http.ResponseWriter, r *http.Request, rest []string) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Repo: b.rv, Tab: "issues", Title: "Issues · " + b.rp.Name}
	if !b.rv.IssuesOn {
		s.notFound(w, r, pg, "This repository has no issues.")
		return
	}
	switch {
	case len(rest) == 0 || (len(rest) == 1 && rest[0] == ""):
		s.uiIssueList(w, r, b, pg)
	case len(rest) == 1 && rest[0] == "new":
		pg.Title = "New issue · " + b.rp.Name
		s.render(w, r, http.StatusOK, "issuenew.html", pg)
	case len(rest) == 1:
		n, err := strconv.Atoi(rest[0])
		if err != nil || n <= 0 || rest[0][0] == '0' {
			s.notFound(w, r, pg, "No such issue.")
			return
		}
		s.uiIssue(w, r, b, pg, n)
	default:
		s.notFound(w, r, pg, "No such page.")
	}
}

func (s *Server) uiIssueList(w http.ResponseWriter, r *http.Request, b *browse, pg page) {
	all, err := b.rp.Issues(r.Context())
	if err != nil {
		s.uiError(w, err)
		return
	}
	d := issuesData{State: repo.IssueOpen, Q: strings.TrimSpace(r.URL.Query().Get("q"))}
	if r.URL.Query().Get("state") == repo.IssueClosed {
		d.State = repo.IssueClosed
	}
	q := strings.ToLower(d.Q)
	for _, is := range all {
		if is.IsPull() {
			continue // under Pull requests
		}
		if q != "" && !strings.Contains(strings.ToLower(is.Title), q) && "#"+strconv.Itoa(is.N) != q {
			continue
		}
		if is.IsOpen() {
			d.Open++
		} else {
			d.Closed++
		}
		if is.State == d.State {
			d.Issues = append(d.Issues, is)
		}
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "issues.html", pg)
}

func (s *Server) uiIssue(w http.ResponseWriter, r *http.Request, b *browse, pg page, n int) {
	s.uiIssueWith(w, r, b, pg, n, nil, http.StatusOK, "conversation")
}

// uiIssueWith shows issue n; with draft, its editor open on the draft: the
// fields the person changed as they submitted them, the others as they
// are now, and the form's baseline the current version. An issue too busy
// to read consistently still answers with the draft: alone, read-only.
//
// A pull request is shown the same way, under /-/pulls/ (pg.Tab "pulls"),
// with its branches, and tab its conversation, commits or files; a number
// asked for under the other path is sent to its own.
func (s *Server) uiIssueWith(w http.ResponseWriter, r *http.Request, b *browse, pg page, n int, draft *issueDraft, status int, tab string) {
	pulls := pg.Tab == "pulls"
	noun := "issue"
	if pulls {
		noun = "pull request"
	}
	is, evs, err := b.rp.Issue(r.Context(), n)
	if errors.Is(err, repo.ErrNoIssue) {
		s.notFound(w, r, pg, fmt.Sprintf("No %s #%d in %s.", noun, n, b.rp.Name))
		return
	}
	if err == nil && is.IsPull() != pulls && draft == nil {
		kind := "issues"
		if is.IsPull() {
			kind = "pulls"
		}
		http.Redirect(w, r, fmt.Sprintf("/%s/-/%s/%d", b.rp.Name, kind, n), http.StatusSeeOther)
		return
	}
	if err == nil && is.IsPull() && is.IsOpen() {
		if _, changed := s.syncPull(r.Context(), b, is); changed {
			if is2, evs2, err2 := b.rp.Issue(r.Context(), n); err2 == nil {
				is, evs = is2, evs2
			}
		}
	}
	if errors.Is(err, repo.ErrIssueBusy) && draft != nil {
		// The timeline kept changing, so there is no consistent version
		// to show the draft beside, nor one to base a new form on: the
		// answer is the refused text alone, to copy, with no form (#102).
		pg.Title = "Edit not saved · #" + strconv.Itoa(n) + " · " + b.rp.Name
		pg.Data = issueDraftData{N: n, Base: "/" + b.rp.Name + "/-/" + pg.Tab + "/", Draft: draft}
		s.render(w, r, status, "issuedraft.html", pg)
		return
	}
	if errors.Is(err, repo.ErrIssueBusy) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "This "+noun+" is changing right now: reload in a moment.", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		s.uiError(w, err)
		return
	}
	user, _ := s.sessionUser(r)
	me := repo.UserID(user)
	role := effective(b.st.ACL, b.rv.OrgRole, user)
	base := "/" + b.rp.Name + "/-/issues/" // where #12 links go: an issue or a pull request
	d := issueData{
		Issue:    is,
		Body:     issueHTML(base, is.Body),
		Base:     "/" + b.rp.Name + "/-/" + pg.Tab + "/",
		Noun:     noun,
		Editing:  r.URL.Query().Get("edit"),
		Draft:    draft,
		CanClose: me != "" && (me == is.Author || role >= repo.RoleWriter),
		CanEdit:  me != "" && (me == is.Author || role >= repo.RoleAdmin),
		CanLock:  role >= repo.RoleAdmin,
	}
	switch {
	case me == "":
	case is.Locked && role < repo.RoleWriter:
		d.Locked = "This " + noun + " is locked: only people who can push here comment on it."
	default:
		d.CanComment = true
	}
	for _, e := range evs {
		ev := eventView{IssueEvent: e}
		if e.Kind == repo.EventComment && !e.Removed {
			ev.HTML = issueHTML(base, e.Body)
			ev.CanEdit = me != "" && me == e.Author
			ev.CanRemove = me != "" && (me == e.Author || role >= repo.RoleAdmin)
		}
		d.Events = append(d.Events, ev)
	}
	if draft != nil {
		d.Editing = "issue"
		if !draft.TitleMine {
			draft.Title = is.Title
		}
		if !draft.BodyMine {
			draft.Body = is.Body
		}
	}
	if is.IsPull() {
		d.Pull = s.pullFor(r.Context(), b, is, tab, user)
		d.CanClose = d.CanClose && !is.IsMerged() && (is.IsOpen() || !d.Pull.HeadGone)
	}
	label := "Issue"
	if pulls {
		label = "Pull request"
	}
	pg.Title = is.Title + " · " + label + " #" + strconv.Itoa(n) + " · " + b.rp.Name
	pg.Data = d
	s.render(w, r, status, "issue.html", pg)
}

// ---- writes ----

// issueGuard reads, in tx, the repository's permissions and user's role in
// it; it refuses when issues are off.
func issueGuard(r *http.Request, t *target, tx store.Tx, user string) (repo.Role, error) {
	acl, err := t.rp.ReadACL(r.Context(), tx)
	if err != nil {
		return 0, err
	}
	if acl == nil {
		return 0, repo.ErrNoRepo
	}
	if acl.NoIssues {
		return 0, errIssuesOff
	}
	orgRole, err := memberRoleIn(r.Context(), tx, user)
	if err != nil {
		return 0, err
	}
	if t.private() && orgRole == "" {
		// Removed from the organization since the repository was read:
		// whatever their issues or repository role, they write no more.
		return 0, fmt.Errorf("%w: %s", repo.ErrNoRepo, t.name)
	}
	return effective(acl, orgRole, user), nil
}

// issuePost counts a post by someone without a role in the repository:
// false once they reached issuePosts this hour. refund takes it back, for
// a post that was not stored.
func (s *Server) issuePost(t *target, user string) (ok bool, refund func()) {
	s.issueOnce.Do(func() { s.issueLimit.n, s.issueLimit.window = issuePosts, time.Hour })
	who, now := repo.UserID(user)+" "+t.org.Name+"/"+t.rr.ID, s.now()
	if !s.issueLimit.allow(who, now) {
		return false, nil
	}
	return true, func() { s.issueLimit.refund(who, now) }
}

var errTooMany = fmt.Errorf("you posted %d issues and comments here in the last hour: wait a while, or ask to be added to the repository", issuePosts)

// uiIssuesPost writes to an issue, or to a pull request when kind is
// "pulls" (the same actions; opening one is uiPullOpen's).
func (s *Server) uiIssuesPost(w http.ResponseWriter, r *http.Request, rest []string, kind string) {
	user, ok := s.formUserMax(w, r, issueFormMax)
	if !ok {
		return
	}
	ctx := r.Context()
	t, err := s.writable(ctx, caller{Signer: user, User: user}, r.PathValue("ns"), r.PathValue("name"))
	if err != nil {
		if errors.Is(err, repo.ErrNoRepo) {
			http.NotFound(w, r)
		} else if statusOf(err) == http.StatusServiceUnavailable {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		} else {
			s.uiError(w, err)
		}
		return
	}
	me := repo.UserID(user)
	base := "/" + t.name + "/-/" + kind
	// refund, once a post is counted, makes the limit count it once
	// though its transaction may run again on a conflict, and takes it
	// back if the post is not stored after all.
	var refund func()
	defer func() {
		if refund != nil && err != nil {
			refund()
		}
	}()
	limit := func(role repo.Role) error {
		if role >= repo.RoleWriter || refund != nil {
			return nil
		}
		ok, back := s.issuePost(t, user)
		if !ok {
			return errTooMany
		}
		refund = back
		return nil
	}

	if (len(rest) == 0 || (len(rest) == 1 && rest[0] == "")) && kind == "issues" {
		var n int
		n, err = t.rp.OpenIssue(ctx, me, r.PostFormValue("title"), normalizeText(r.PostFormValue("body")), func(tx store.Tx) error {
			role, err := issueGuard(r, t, tx, user)
			if err != nil {
				return err
			}
			return limit(role)
		})
		if err != nil {
			flash(w, "err", userMessage(err))
			http.Redirect(w, r, base+"/new", http.StatusSeeOther)
			return
		}
		s.logf("issue %s#%d opened by %s", t.name, n, me)
		http.Redirect(w, r, fmt.Sprintf("%s/%d", base, n), http.StatusSeeOther)
		return
	}

	n, err := strconv.Atoi(rest[0])
	if err != nil || n <= 0 || len(rest) < 2 {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("%s/%d", base, n)
	anchor := ""
	var msg string
	var draft *issueDraft // an edit refused for a conflict
	// A pull request's branches: read again in the transaction, which
	// first brings it up to date with them (so a close that races a
	// merging push leaves it merged), and checks them to reopen it.
	var pv *pullPost
	if len(rest) == 2 {
		if pv, err = s.pullPostFor(ctx, t, n); err != nil {
			if errors.Is(err, repo.ErrNoIssue) {
				http.NotFound(w, r)
			} else {
				s.uiError(w, err)
			}
			return
		}
	}
	preN := 0 // timeline entries the update adds before this post's own
	switch {
	case len(rest) == 2:
		action := rest[1]
		change := func(tx store.Tx, is *repo.Issue) ([]repo.IssueEvent, error) {
			role, err := issueGuard(r, t, tx, user)
			if err != nil {
				return nil, err
			}
			author := me == is.Author
			canClose := author || role >= repo.RoleWriter
			if is.IsPull() && !is.IsOpen() && (r.PostFormValue("reopen") == "1" || action == "reopen") {
				if err := pv.reopen(is); err != nil {
					return nil, err
				}
			}
			if is.IsPull() && is.IsOpen() && (r.PostFormValue("close") == "1" || action == "close") {
				pv.snapshot(is)
			}
			switch action {
			case "comment":
				body := normalizeText(r.PostFormValue("body"))
				var evs []repo.IssueEvent
				if strings.TrimSpace(body) != "" {
					if err := repo.CheckIssueText(body, false); err != nil {
						return nil, err // before it counts as a post
					}
					if is.Locked && role < repo.RoleWriter {
						return nil, errors.New("this issue is locked: only people who can push here comment on it")
					}
					if err := limit(role); err != nil {
						return nil, err
					}
					evs = append(evs, repo.IssueEvent{Kind: repo.EventComment, Author: me, Body: body})
				}
				// Closing an issue already closed (a page opened before
				// someone else closed it) is no change, and keeps the
				// comment; so does reopening one already open (#62).
				closing, reopening := r.PostFormValue("close") == "1", r.PostFormValue("reopen") == "1"
				switch {
				case (closing || reopening) && !canClose:
					return nil, errors.New("only its author and people who can push here close or reopen an issue")
				case closing && is.IsOpen():
					is.State, is.Closed, is.ClosedBy = repo.IssueClosed, s.now().Unix(), me
					evs = append(evs, repo.IssueEvent{Kind: repo.EventClosed, Author: me})
				case reopening && !is.IsOpen():
					is.State, is.Closed, is.ClosedBy = repo.IssueOpen, 0, ""
					evs = append(evs, repo.IssueEvent{Kind: repo.EventReopened, Author: me})
				}
				if len(evs) == 0 {
					if closing || reopening {
						return nil, nil // already so
					}
					return nil, errors.New("write a comment first")
				}
				anchor = fmt.Sprintf("#e%d", is.Seq+preN+1)
				return evs, nil
			case "close", "reopen":
				if !canClose {
					return nil, errors.New("only its author and people who can push here close or reopen an issue")
				}
				if (action == "close") != is.IsOpen() {
					return nil, nil // already so
				}
				if action == "close" {
					is.State, is.Closed, is.ClosedBy = repo.IssueClosed, s.now().Unix(), me
					return []repo.IssueEvent{{Kind: repo.EventClosed, Author: me}}, nil
				}
				is.State, is.Closed, is.ClosedBy = repo.IssueOpen, 0, ""
				return []repo.IssueEvent{{Kind: repo.EventReopened, Author: me}}, nil
			case "edit":
				if !author && role < repo.RoleAdmin {
					return nil, errors.New("only its author and admins edit an issue")
				}
				// The form carries what it showed (was_title, was_body: a
				// hash). Only the fields this person changed are written,
				// and one someone else changed meanwhile is refused, not
				// silently reverted (#60). A form without them (an older
				// page) writes both, as before.
				title := strings.TrimSpace(r.PostFormValue("title"))
				body := normalizeText(r.PostFormValue("body"))
				wasTitle, wasBody := r.PostFormValue("was_title"), r.PostFormValue("was_body")
				setTitle, setBody := title != is.Title, body != is.Body
				conflict := setTitle || setBody // a form without what it showed (an older page): reviewed first
				if r.PostForm.Has("was_title") {
					setTitle = title != wasTitle
					setBody = textHash(body) != wasBody
					conflict = (setTitle && is.Title != wasTitle) || (setBody && textHash(is.Body) != wasBody)
				}
				if conflict {
					draft = &issueDraft{Title: title, Body: body, TitleMine: setTitle, BodyMine: setBody}
					return nil, errEditConflict
				}
				var evs []repo.IssueEvent
				if setTitle && title != is.Title {
					evs = append(evs, repo.IssueEvent{Kind: repo.EventRetitled, Author: me, Body: is.Title})
					is.Title = title
				}
				if setBody && body != is.Body {
					is.Body, is.Edited = body, s.now().Unix()
				}
				return evs, nil
			case "lock", "unlock":
				if role < repo.RoleAdmin {
					return nil, errors.New("only admins lock and unlock issues")
				}
				if (action == "lock") == is.Locked {
					return nil, nil
				}
				is.Locked = action == "lock"
				kind := repo.EventLocked
				msg = "Locked: only people who can push here comment now."
				if !is.Locked {
					kind, msg = repo.EventUnlocked, "Unlocked."
				}
				return []repo.IssueEvent{{Kind: kind, Author: me}}, nil
			}
			return nil, errNoAction
		}
		// A pull request's branches may have moved, by another gateway,
		// to commits this one's mirror lacks: it catches up and tries
		// again rather than judge them without their commits.
		for try := 0; ; try++ {
			err = t.rp.UpdateIssue(ctx, n, pv.wrap(ctx, t, s.now().Unix(), &preN, change))
			if !errors.Is(err, errMirrorBehind) || try == 2 {
				break
			}
			if pv, err = s.pullPostFor(ctx, t, n); err != nil {
				break
			}
		}
	case len(rest) == 4 && rest[1] == "c":
		seq, perr := strconv.Atoi(rest[2])
		if perr != nil {
			http.NotFound(w, r)
			return
		}
		action := rest[3]
		anchor = fmt.Sprintf("#e%d", seq)
		err = t.rp.UpdateEvent(ctx, n, seq, func(tx store.Tx, is *repo.Issue, e *repo.IssueEvent) error {
			role, err := issueGuard(r, t, tx, user)
			if err != nil {
				return err
			}
			if e.Removed {
				return errors.New("that comment was removed")
			}
			switch action {
			case "edit":
				if me != e.Author {
					return errors.New("only its author edits a comment")
				}
				body := normalizeText(r.PostFormValue("body"))
				if strings.TrimSpace(body) == "" {
					return errors.New("a comment cannot be empty: remove it instead")
				}
				if body != e.Body {
					e.Body, e.Edited = body, s.now().Unix()
				}
				return nil
			case "remove":
				if me != e.Author && role < repo.RoleAdmin {
					return errors.New("only its author and admins remove a comment")
				}
				e.Body, e.Removed, e.RemovedBy = "", true, me
				msg = "Comment removed."
				return nil
			}
			return errNoAction
		})
	default:
		http.NotFound(w, r)
		return
	}
	switch {
	case errors.Is(err, errNoAction):
		http.NotFound(w, r)
		return
	case errors.Is(err, errEditConflict) && draft != nil:
		// The edit is refused, not lost: the answer is the editor, on
		// the current version with this person's changes (#60). Nothing
		// is kept on this gateway for a later request to find.
		if b, ok := s.open(w, r); ok {
			s.uiIssueWith(w, r, b, page{Repo: b.rv, Tab: kind}, n, draft, http.StatusConflict, "conversation")
		}
		return
	case err != nil:
		flash(w, "err", userMessage(err))
	default:
		s.logf("issue %s#%d %s by %s", t.name, n, strings.Join(rest[1:], "/"), me)
		if msg != "" {
			flash(w, "ok", msg)
		}
	}
	http.Redirect(w, r, back+anchor, http.StatusSeeOther)
}

var errNoAction = errors.New("no such action")

// errEditConflict refuses an edit of fields someone changed since the
// form was opened.
var errEditConflict = errors.New("this issue was edited since you opened it: review your changes beside the current version, and save again to apply them")

// issueDraft is an edit refused for a conflict: its title and body, and
// which of them the person changed (the others are shown as they are now).
type issueDraft struct {
	Title, Body         string
	TitleMine, BodyMine bool
}

func (d issueDraft) Notice() string { return userMessage(errEditConflict) }

// issueDraftData is a refused edit shown alone, when the issue it was
// refused for could not be read consistently (#102).
type issueDraftData struct {
	N     int
	Base  string
	Draft *issueDraft
}

// textHash identifies a text an edit form showed, without sending it
// back in full.
func textHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

// normalizeText makes a textarea's CRLF line ends LF.
func normalizeText(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

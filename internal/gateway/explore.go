package gateway

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/0gfoundation/0github/internal/gitx"
)

// This file holds the browser's heavier views: comparing two revisions,
// blame, searching a tree and downloading it as an archive. They read
// only the mirror, as the other pages do, through open's access check.
// Each runs git for longer than a page usually does, so they take a slot
// of a small pool and have a deadline: a burst of them answers 503 rather
// than starve the pushes and pages the gateway also serves. Archives,
// which a slow client can hold for minutes, have a pool of their own.

const (
	heavyTimeout   = 20 * time.Second
	archiveTimeout = 5 * time.Minute
	maxArchive     = 512 << 20
	maxBlame       = 16 << 20 // porcelain output of one file
	maxSearchHits  = 200
	maxQuery       = 256
	compareCommits = 250
)

var (
	heavySlots   = make(chan struct{}, 4)
	archiveSlots = make(chan struct{}, 4)
)

// heavy takes a slot of the pool, or answers 503 and reports false.
func heavy(w http.ResponseWriter) (release func(), ok bool) {
	return take(w, heavySlots)
}

func take(w http.ResponseWriter, pool chan struct{}) (release func(), ok bool) {
	select {
	case pool <- struct{}{}:
		return func() { <-pool }, true
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "busy: try again in a few seconds", http.StatusServiceUnavailable)
		return nil, false
	}
}

type compareData struct {
	Base, Head         string // as linked
	BaseOID, HeadOID   string // the commits shown, which a pull request opened here must still be at
	BaseLabel, HeadLbl string
	Branches           []refLink
	Picker             bool // no revisions given: just the form
	Unrelated          bool
	Same               bool
	Commits            []gitx.Commit
	Count              int
	Stat               string
	Files              []diffFile
	Truncated          bool
	// A pull request may be opened for two branches with something to
	// merge; OpenPull is the one already open for them.
	CanPull  bool
	OpenPull int
}

// uiCompare shows what head has that base does not: the commits, and
// the diff from their merge base, as a pull request would.
// /<repo>/-/compare/<base>...<head>, each a branch, tag or commit id.
func (s *Server) uiCompare(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Title: "Compare · " + b.rp.Name, Repo: b.rv, Tab: "refs"}
	if b.rv.Empty {
		s.notFound(w, r, pg, "This repository is empty.")
		return
	}
	rest := strings.Trim(r.PathValue("rest"), "/")
	q := r.URL.Query()
	if rest == "" && q.Get("base") != "" && q.Get("head") != "" {
		http.Redirect(w, r, "/"+b.rp.Name+"/-/compare/"+pathEscape(q.Get("base"))+"..."+pathEscape(q.Get("head")), http.StatusSeeOther)
		return
	}
	d := compareData{Branches: b.rv.Branches, Base: b.rv.Head, BaseLabel: shortName(fullRef(b.rv.Head))}
	if rest == "" {
		d.Picker = true
		for _, br := range d.Branches {
			if br.Link != d.Base {
				d.Head, d.HeadLbl = br.Link, br.Label
				break
			}
		}
		pg.Data = d
		s.render(w, r, http.StatusOK, "compare.html", pg)
		return
	}
	baseRev, headRev, ok := strings.Cut(rest, "...")
	if !ok || strings.Contains(headRev, "...") {
		s.notFound(w, r, pg, "Compare two revisions as base...head.")
		return
	}
	bref, bc, bp, ok1 := b.resolve(baseRev)
	href, hc, hp, ok2 := b.resolve(headRev)
	if !ok1 || !ok2 || bp != "" || hp != "" {
		s.notFound(w, r, pg, "No such branch, tag or commit.")
		return
	}
	d.Base, d.Head = bref, href
	d.BaseOID, d.HeadOID = bc, hc
	d.BaseLabel, d.HeadLbl = label(bref), label(href)
	pg.Title = d.BaseLabel + "..." + d.HeadLbl + " · " + b.rp.Name
	release, ok := heavy(w)
	if !ok {
		return
	}
	defer release()
	mb, err := b.g.MergeBase(bc, hc)
	if err != nil {
		s.uiError(w, err)
		return
	}
	switch {
	case mb == "":
		d.Unrelated = true
	case hc == mb:
		d.Same = true // head is in base already
	default:
		if d.Commits, err = b.g.LogRange(bc, hc, compareCommits); err != nil {
			s.uiError(w, err)
			return
		}
		d.Count = b.g.CountRange(bc, hc)
		raw, truncated, err := b.g.Diff(hc, mb, maxDiff)
		if err != nil {
			s.uiError(w, err)
			return
		}
		changes, err := b.g.Changes(hc, mb)
		if err != nil {
			s.uiError(w, err)
			return
		}
		d.Truncated = truncated
		d.Stat, d.Files = parseDiff(string(raw), changes, hc, mb)
		bf, hf := fullRef(bref), fullRef(href)
		if _, ok := b.st.Refs[bf]; ok && b.rv.IssuesOn && strings.HasPrefix(bf, "refs/heads/") && strings.HasPrefix(hf, "refs/heads/") {
			if _, ok := b.st.Refs[hf]; ok {
				d.CanPull = true
				if rec, err := b.rp.OpenPullsByHead(r.Context()); err == nil {
					for _, e := range rec[hf] {
						if e.Base == bf {
							d.OpenPull = e.N
						}
					}
				}
			}
		}
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "compare.html", pg)
}

// label is how a revision as linked is shown: a branch or tag by its
// short name, a commit by its short id.
func label(ref string) string {
	if gitx.SHARE.MatchString(ref) {
		return shorten(ref, 7)
	}
	return shortName(fullRef(ref))
}

type blameRun struct {
	OID, Author, Subject string
	Time                 time.Time
	Start                int // the first line's number
	Lines                []string
}

type blameData struct {
	Path     string
	Runs     []blameRun
	Lines    int
	TooLarge bool
	Binary   bool
}

// uiBlame shows each line of a file with the commit that last changed it.
func (s *Server) uiBlame(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	ref, commit, p, ok := b.resolve(r.PathValue("rest"))
	pg := page{Repo: b.rv, Tab: "code"}
	if !ok || p == "" || b.g.ObjectType(commit+":"+p) != "blob" {
		s.notFound(w, r, pg, "No such file.")
		return
	}
	b.rv.Ref = ref
	pg.Title = "Blame " + p + " · " + b.rp.Name
	d := blameData{Path: p}
	data, size, err := b.g.ReadBlob(commit, p, maxBlobView)
	if err != nil {
		s.uiError(w, err)
		return
	}
	switch {
	case size > maxBlobView:
		d.TooLarge = true
	case isBinary(data):
		d.Binary = true
	default:
		release, ok := heavy(w)
		if !ok {
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.Context(), heavyTimeout)
		defer cancel()
		lines, err := b.g.Blame(ctx, commit, p, maxBlame)
		switch {
		case errors.Is(err, gitx.ErrTooLarge) || ctx.Err() != nil:
			d.TooLarge = true
		case err != nil:
			s.uiError(w, err)
			return
		}
		d.Lines = len(lines)
		for i, l := range lines {
			if l.First || len(d.Runs) == 0 {
				d.Runs = append(d.Runs, blameRun{OID: l.OID, Author: l.Author, Subject: l.Subject, Time: l.Time, Start: i + 1})
			}
			run := &d.Runs[len(d.Runs)-1]
			run.Lines = append(run.Lines, l.Text)
		}
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "blame.html", pg)
}

type searchData struct {
	Q        string
	Matches  []searchFile
	Hits     int
	More     bool
	TimedOut bool
	Short    bool   // the query is too short
	Bad      string // why the query is refused
}

type searchFile struct {
	Path  string
	Lines []gitx.GrepMatch
}

// uiSearch searches the text of the files at a revision (the default
// branch unless one is named): /<repo>/-/search[/<rev>]?q=<text>. The
// text is literal and its case ignored.
func (s *Server) uiSearch(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Title: "Search · " + b.rp.Name, Repo: b.rv, Tab: "code"}
	if b.rv.Empty || b.rv.Head == "" {
		s.notFound(w, r, pg, "There is nothing to search yet.")
		return
	}
	rev := strings.Trim(r.PathValue("rest"), "/")
	if rev == "" {
		rev = b.rv.Head
	}
	ref, commit, p, ok := b.resolve(rev)
	if !ok || p != "" {
		s.notFound(w, r, pg, "No such branch, tag or commit.")
		return
	}
	b.rv.Ref = ref
	// The text is searched as given, spaces and all; one too long is
	// refused, not cut (which would find more than was asked for).
	d := searchData{Q: r.URL.Query().Get("q")}
	switch n := utf8.RuneCountInString(d.Q); {
	case strings.TrimSpace(d.Q) == "":
		d.Q = ""
	case !utf8.ValidString(d.Q) || strings.ContainsAny(d.Q, "\x00\n\r"):
		d.Bad = "The search text cannot hold line breaks."
	case n > maxQuery:
		d.Bad = fmt.Sprintf("Search for at most %d characters.", maxQuery)
	case n < 2:
		d.Short = true
	default:
		release, ok := heavy(w)
		if !ok {
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.Context(), heavyTimeout)
		defer cancel()
		ms, more, err := b.g.Grep(ctx, commit, d.Q, maxSearchHits)
		switch {
		case ctx.Err() != nil:
			d.TimedOut = true
		case err != nil:
			s.uiError(w, err)
			return
		}
		d.More, d.Hits = more, len(ms)
		for _, m := range ms {
			if n := len(d.Matches); n == 0 || d.Matches[n-1].Path != m.Path {
				d.Matches = append(d.Matches, searchFile{Path: m.Path})
			}
			f := &d.Matches[len(d.Matches)-1]
			f.Lines = append(f.Lines, m)
		}
		pg.Title = d.Q + " · Search · " + b.rp.Name
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "search.html", pg)
}

// unsafeName matches what an archive's file name leaves out.
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// uiArchive serves a revision's files as one archive:
// /<repo>/-/archive/<rev>.zip or .tar.gz. Its files sit under
// <repo>-<rev>/, as GitHub names them.
func (s *Server) uiArchive(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	rest := strings.Trim(r.PathValue("rest"), "/")
	format := ""
	for _, f := range []string{"zip", "tar.gz"} {
		if s, ok := strings.CutSuffix(rest, "."+f); ok {
			rest, format = s, f
			break
		}
	}
	_, commit, p, ok := b.resolve(rest)
	if format == "" || !ok || p != "" {
		http.NotFound(w, r)
		return
	}
	release, ok := take(w, archiveSlots)
	if !ok {
		return
	}
	defer release()
	name := unsafeName.ReplaceAllString(b.rv.Short+"-"+label(rest), "-")
	name = strings.Trim(name, "-.")
	if name == "" {
		name = "archive"
	}
	ct := "application/zip"
	if format == "tar.gz" {
		ct = "application/gzip"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s", name+"."+format, url.PathEscape(name+"."+format)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ctx, cancel := context.WithTimeout(r.Context(), archiveTimeout)
	defer cancel()
	cw := &countingWriter{w: w}
	if err := b.g.Archive(ctx, cw, commit, format, name+"/", maxArchive); err != nil {
		s.logf("ui: archive %s %s: %v", b.rp.Name, commit, err)
		if cw.n == 0 {
			w.Header().Del("Content-Disposition")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// The status is sent already: cut the response short, so the
		// download fails rather than ends as a broken archive.
		panic(http.ErrAbortHandler)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// markMatches is text, escaped, with each occurrence of q (ASCII case
// folded, as the search matched) in <mark>.
func markMatches(text, q string) template.HTML {
	fold := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if 'A' <= c && c <= 'Z' {
				b[i] = c + 'a' - 'A'
			}
		}
		return string(b)
	}
	lt, lq := fold(text), fold(q)
	var out strings.Builder
	for q != "" {
		i := strings.Index(lt, lq)
		if i < 0 {
			break
		}
		out.WriteString(template.HTMLEscapeString(text[:i]))
		out.WriteString("<mark>" + template.HTMLEscapeString(text[i:i+len(q)]) + "</mark>")
		text, lt = text[i+len(q):], lt[i+len(q):]
	}
	out.WriteString(template.HTMLEscapeString(text))
	return template.HTML(out.String())
}

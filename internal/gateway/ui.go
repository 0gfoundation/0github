package gateway

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
)

// The web UI: a repository browser over the gateway's mirrors, and the
// repositories' issues. Pages are rendered on the server with
// html/template, which escapes every value. Code is written with git and
// 0git.
//
//	GET /                                  organizations and their repositories
//	GET /{org}                             an organization: repositories, members
//	GET /{ns}/{name}                       the default branch's tree and README
//	GET /{ns}/{name}/-/tree/{ref}/{path}   a directory
//	GET /{ns}/{name}/-/blob/{ref}/{path}   a file
//	GET /{ns}/{name}/-/raw/{ref}/{path}    a file's bytes, sandboxed
//	GET /{ns}/{name}/-/commits/{ref}[/{path}]
//	GET /{ns}/{name}/-/commit/{sha}        a commit and its diff
//	GET /{ns}/{name}/-/refs                branches and tags, with who signed each
//	GET /{ns}/{name}/-/issues[/new|/{n}]   issues (issues.go)
//
// A ref may contain slashes: the longest branch or tag name that prefixes
// the rest of the path is the ref.

//go:embed templates
var templateFS embed.FS

const (
	maxBlobView = 1 << 20  // larger files show a raw link only
	maxRawBytes = 64 << 20 // the raw endpoint's ceiling
	maxDiff     = 2 << 20
	commitsPage = 50
)

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM)) // raw HTML is dropped (no WithUnsafe)

var pages = map[string]*template.Template{}

func init() {
	funcs := template.FuncMap{
		"short":     func(s string) string { return shorten(s, 7) },
		"short_ref": shortName,
		"rangeOld":  func(r string) string { o, _, _ := strings.Cut(r, ".."); return o },
		"rangeNew":  func(r string) string { _, n, _ := strings.Cut(r, ".."); return n },
		"shortAddr": shortAddr,
		"ago":       ago,
		"size":      humanSize,
		"join":      func(a, b string) string { return strings.TrimPrefix(a+"/"+b, "/") },
		"pe":        pathEscape,
		"full":      fullRef,
		"nsURL":     nsURL,
		"textHash":  textHash,
		"hasPrefix": strings.HasPrefix,
		"crumbs":    crumbs,
		"inc":       func(i int) int { return i + 1 },
		"dec":       func(i int) int { return i - 1 },
		"date":      func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
		"unix":      func(n int64) time.Time { return time.Unix(n, 0) },
		"usd":       usd,
		"hue":       hue,
		"glyph":     func(oid string) template.HTML { return glyph(oid, 1, 8, 3, 10, 1, false) },
		"glyphLg":   func(oid string) template.HTML { return glyph(oid, 2, 12, 8, 8, 2, true) },
		"ftype":     fileType,
		"expiresIn": expiresIn,
		"roleName":  roleName,
		"list":      func(v ...string) []string { return v },
		"initial":   initial,
		"runway":    runway,
		"base":      path.Base,
		"parent": func(p string) string {
			if d := path.Dir(p); d != "." {
				return d
			}
			return ""
		},
		"add":  func(a, b int) int { return a + b },
		"sub":  func(a, b int) int { return a - b },
		"mark": markMatches,
		"branchIn": func(bs []refLink, link string) bool {
			for _, b := range bs {
				if b.Link == link {
					return true
				}
			}
			return false
		},
		"inBranches": func(rv *repoView) bool {
			for _, b := range rv.Branches {
				if b.Link == rv.Ref {
					return true
				}
			}
			return false
		},
	}
	entries, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		name := path.Base(e)
		if name == "layout.html" {
			continue
		}
		pages[name] = template.Must(template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", e))
	}
}

// registerUI mounts the UI as the mux's catch-all: the API's /v1/...
// patterns are more specific and win, and the UI dispatches the rest itself
// (patterns for both would overlap ambiguously, e.g. /v1/repos/-/refs).
func (s *Server) registerUI(mux *http.ServeMux) {
	mux.HandleFunc("GET /", s.uiDispatch)
	mux.HandleFunc("POST /", s.uiPost)
}

// uiPost dispatches the UI's forms and sign-in calls.
func (s *Server) uiPost(w http.ResponseWriter, r *http.Request) {
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/-/auth/challenge":
		s.authChallenge(w, r)
	case r.URL.Path == "/-/auth/login":
		s.authLogin(w, r)
	case r.URL.Path == "/-/auth/logout":
		s.authLogout(w, r)
	case r.URL.Path == "/-/auth/email/start" && s.Accounts != nil:
		s.zgEmailStart(w, r)
	case r.URL.Path == "/-/auth/email/verify" && s.Accounts != nil:
		s.zgEmailVerify(w, r)
	case r.URL.Path == "/-/account/topup" && s.Accounts != nil:
		s.zgTopup(w, r)
	case r.URL.Path == "/-/new":
		s.uiNewRepo(w, r)
	case r.URL.Path == "/-/welcome" && s.Accounts != nil:
		s.uiWelcomePost(w, r)
	case r.URL.Path == "/-/orgs/new" && s.Accounts != nil:
		s.uiNewOrg(w, r)
	case r.URL.Path == "/-/login" && s.Accounts != nil:
		s.uiLoginPost(w, r)
	case r.URL.Path == "/-/keys/revoke" && s.Accounts != nil:
		s.uiRevokeKey(w, r)
	case r.URL.Path == "/-/invitations" && s.Accounts != nil:
		s.uiInvitationsPost(w, r)
	case len(segs) == 3 && segs[1] == "-" && segs[2] == "invite" && s.Accounts != nil:
		s.uiInvite(w, r, segs[0])
	case len(segs) == 4 && segs[1] == "-" && segs[2] == "invite" && segs[3] == "withdraw" && s.Accounts != nil:
		s.uiWithdraw(w, r, segs[0])
	case len(segs) == 3 && segs[1] == "-" && segs[2] == "setup" && s.Accounts != nil:
		s.uiSetUp(w, r, segs[0])
	case len(segs) == 3 && segs[1] == "-" && segs[2] == "members":
		s.uiOrgMembers(w, r, segs[0])
	case len(segs) >= 4 && segs[2] == "-" && segs[3] == "issues":
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		s.uiIssuesPost(w, r, segs[4:], "issues")
	case len(segs) == 4 && segs[2] == "-" && segs[3] == "pulls":
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		s.uiPullOpen(w, r)
	case len(segs) > 4 && segs[2] == "-" && segs[3] == "pulls":
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		s.uiIssuesPost(w, r, segs[4:], "pulls")
	case len(segs) == 5 && segs[2] == "-" && segs[3] == "settings":
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		s.uiSettingsPost(w, r, segs[4])
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) uiDispatch(w http.ResponseWriter, r *http.Request) {
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/install.sh":
		s.installScript(w, r)
		return
	case r.URL.Path == "/":
		s.uiHome(w, r)
		return
	case r.URL.Path == "/-/new":
		s.uiNewForm(w, r)
		return
	case r.URL.Path == "/-/signin":
		s.uiSignin(w, r)
		return
	case r.URL.Path == "/-/account" && s.Accounts != nil:
		s.uiAccount(w, r)
		return
	case r.URL.Path == "/-/welcome" && s.Accounts != nil:
		s.uiWelcome(w, r)
		return
	case r.URL.Path == "/-/orgs/new" && s.Accounts != nil:
		s.uiNewOrgForm(w, r)
		return
	case r.URL.Path == "/-/login" && s.Accounts != nil:
		s.uiLogin(w, r)
		return
	case r.URL.Path == "/-/keys" && s.Accounts != nil:
		s.uiKeys(w, r)
		return
	case r.URL.Path == "/-/invitations" && s.Accounts != nil:
		s.uiInvitations(w, r)
		return
	case len(segs) == 1 && segs[0] != "-":
		s.uiOrg(w, r, segs[0])
		return
	case len(segs) == 2:
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		s.uiRepo(w, r)
		return
	case len(segs) >= 4 && segs[2] == "-":
		r.SetPathValue("ns", segs[0])
		r.SetPathValue("name", segs[1])
		rest := strings.Join(segs[4:], "/")
		r.SetPathValue("rest", rest)
		r.SetPathValue("sha", rest)
		switch segs[3] {
		case "tree":
			s.uiTree(w, r)
			return
		case "blob":
			s.uiBlob(w, r)
			return
		case "raw":
			s.uiRaw(w, r)
			return
		case "commits":
			s.uiCommits(w, r)
			return
		case "commit":
			s.uiCommit(w, r)
			return
		case "issues":
			s.uiIssuesGet(w, r, segs[4:])
			return
		case "pulls":
			s.uiPullsGet(w, r, segs[4:])
			return
		case "compare":
			s.uiCompare(w, r)
			return
		case "blame":
			s.uiBlame(w, r)
			return
		case "search":
			s.uiSearch(w, r)
			return
		case "archive":
			s.uiArchive(w, r)
			return
		case "refs", "settings":
			if rest == "" && segs[3] == "refs" {
				s.uiRefs(w, r)
				return
			}
			if rest == "" {
				s.uiSettings(w, r)
				return
			}
		}
	}
	s.notFound(w, r, page{}, "No such page.")
}

// page is what every page's layout reads.
type page struct {
	Title string
	Repo  *repoView // nil outside a repository
	Tab   string    // code | commits | refs | settings
	Data  any

	// Set by render from the request.
	User     string    // the signed-in person (repo.UserID), "" if none
	Name     string    // how they show: their username, email or address
	Username string    // their personal namespace, "" if none (yet)
	ZG       bool      // signed in with a 0G account
	Email    bool      // a 0G account service is on: 0G sign-in, accounts, money
	CSRF     string    // the token forms carry
	Role     repo.Role // User's role in Repo
	Flash    *flashMsg
	Site     string // the https://host people reach this site at

	who func(string) string
}

// Who is how the person id shows: their username, else a short id.
func (p page) Who(id string) string {
	if p.who == nil {
		return shortAddr(id)
	}
	return p.who(id)
}

// fileType is a short name for a file's kind, from its name, which the
// tree view colors its icon by: "" for kinds it has no color for.
func fileType(name string) string {
	lower := strings.ToLower(name)
	switch lower {
	case "makefile", "dockerfile", "license", "copying":
		return lower
	case "go.mod", "go.sum", "package.json", "cargo.toml":
		return "deps"
	}
	if strings.HasPrefix(lower, ".git") {
		return "git"
	}
	ext := lower[strings.LastIndexByte(lower, '.')+1:]
	if ext == lower {
		return ""
	}
	switch ext {
	case "go", "md", "js", "mjs", "ts", "tsx", "jsx", "css", "html", "json", "py", "rs", "sh", "c", "h", "cpp", "java", "rb", "sol", "toml", "lock":
		return ext
	case "yml", "yaml":
		return "yml"
	case "png", "jpg", "jpeg", "gif", "svg", "webp", "ico":
		return "img"
	case "txt", "rst":
		return "txt"
	}
	return ""
}

// IsAdmin and IsOwner say what the signed-in user may manage here.
func (p page) IsAdmin() bool { return p.Role >= repo.RoleAdmin }
func (p page) IsOwner() bool { return p.Role == repo.RoleOwner }

func (s *Server) withUser(w http.ResponseWriter, r *http.Request, p *page) {
	user, cookie := s.sessionUser(r)
	p.User, p.CSRF, p.Email = user, s.csrfToken(cookie), s.Accounts != nil
	scheme, host := s.origin(r)
	p.Site = scheme + "://" + host
	p.Name = shortAddr(user)
	if z, _ := s.zgSessionOf(r); z != nil {
		p.ZG = true
		p.Name = or(z.Email, "0G user")
		if p.Username, _ = s.registry().Personal(r.Context(), user); p.Username != "" {
			p.Name = p.Username
		}
	}
	names := map[string]string{}
	p.who = func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		names[id] = s.displayName(r.Context(), id)
		return names[id]
	}
	if p.Repo != nil {
		p.Role = effective(p.Repo.ACL, p.Repo.OrgRole, user)
	}
	p.Flash = takeFlash(w, r)
}

type repoView struct {
	Name, NS, Short string
	Private         bool
	OrgRole         org.Role // the signed-in user's, in the repository's organization
	Ref             string   // the ref being browsed, "" if none
	Head            string   // the revision the repository opens on, as linked (linkRef)
	HeadOID         string   // the commit Head names, for the header's glyph; "" if unknown
	Branches        []refLink
	ACL             *repo.ACL
	Empty           bool
	IssuesOn        bool // the repository has issues (made through a gateway, not turned off)
	OpenIssues      int
	OpenPulls       int
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	s.withUser(w, r, &p)
	var buf bytes.Buffer
	if err := pages[name].Execute(&buf, p); err != nil {
		s.logf("render %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' https: data:; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request, p page, what string) {
	p.Title = "Not found"
	p.Data = what
	s.render(w, r, http.StatusNotFound, "notfound.html", p)
}

// browse is an opened repository: its state, and a mirror holding it.
type browse struct {
	rp *repo.Repo
	t  *target
	st *repo.State
	g  *gitx.Git
	rv *repoView
}

// refLink is a branch as listed: Link names it in URLs, Label as shown.
type refLink struct{ Link, Label string }

// shortName is the name a branch or tag is shown by.
func shortName(full string) string {
	if s, ok := strings.CutPrefix(full, "refs/heads/"); ok {
		return s
	}
	return strings.TrimPrefix(full, "refs/tags/")
}

// shadowed reports whether full is a tag whose short name a branch has:
// the short name opens the branch.
func (b *browse) shadowed(full string) bool {
	short, ok := strings.CutPrefix(full, "refs/tags/")
	if !ok {
		return false
	}
	_, isBranch := b.st.Refs["refs/heads/"+short]
	return isBranch
}

// linkRef is how the pages link to a branch or tag (full is its full
// name) when no path follows: a branch by its short name, which no ref
// added later can take over (a branch wins over a tag of its name, and a
// longer name never matches it exactly), unless the short name starts
// like a full name (#68) or a commit id (#67); a tag always by its full
// name, since a branch of its name made later would take the short one
// (#101). Before a path, pages name the revision in full (fullRef).
func (b *browse) linkRef(full string) string {
	short, ok := strings.CutPrefix(full, "refs/heads/")
	if !ok {
		return full
	}
	first, _, _ := strings.Cut(short, "/")
	if strings.HasPrefix(short, "refs/") || gitx.SHARE.MatchString(first) {
		return full
	}
	return short
}

// fullRef is the revision ref (as linkRef gives it, or a commit id)
// names, as the pages put it before a path: a full ref name or a commit
// id, never a short name. A short name could lose the boundary between
// ref and path to a ref made later (tag main/docs over branch main's
// docs/notes.txt, #101); a full name cannot, as no ref sits beside one
// it would be a parent of (repo.refConflict), and a full name is matched
// among full names only (resolve).
func fullRef(ref string) string {
	if ref == "" || strings.HasPrefix(ref, "refs/") || gitx.SHARE.MatchString(ref) {
		return ref
	}
	return "refs/heads/" + ref
}

// open resolves the page's repository for the signed-in user: a private
// one is "not found" to anyone but its organization's members.
func (s *Server) open(w http.ResponseWriter, r *http.Request) (*browse, bool) {
	user, _ := s.sessionUser(r)
	t, err := s.readable(r.Context(), caller{Signer: user, User: user}, r.PathValue("ns"), r.PathValue("name"))
	if err != nil {
		switch statusOf(err) {
		case http.StatusInternalServerError:
			s.uiError(w, err)
		case http.StatusServiceUnavailable:
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		default:
			s.notFound(w, r, page{}, "No repository named "+r.PathValue("ns")+"/"+r.PathValue("name")+".")
		}
		return nil, false
	}
	st, err := t.rp.Load(r.Context())
	if err != nil {
		s.uiError(w, err)
		return nil, false
	}
	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	g, st, err := s.mirror(r.Context(), t, st)
	unlock()
	if err != nil {
		s.uiError(w, err)
		return nil, false
	}
	orgRole, err := s.orgRole(r.Context(), t.org, user)
	if err != nil {
		s.uiError(w, err)
		return nil, false
	}
	rp := t.rp
	ns, short, _ := strings.Cut(rp.Name, "/")
	rv := &repoView{Name: rp.Name, NS: ns, Short: short, Private: t.private(), OrgRole: orgRole, ACL: st.ACL, Empty: len(st.Refs) == 0}
	b := &browse{rp: rp, t: t, st: st, g: g, rv: rv}
	for name := range st.Refs {
		if s, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			rv.Branches = append(rv.Branches, refLink{Link: b.linkRef(name), Label: s})
		}
	}
	sort.Slice(rv.Branches, func(i, j int) bool { return rv.Branches[i].Label < rv.Branches[j].Label })
	if st.ACL != nil && !st.ACL.NoIssues {
		rv.IssuesOn = true
		if ix, err := rp.IssueCounts(r.Context()); err == nil {
			rv.OpenIssues = ix.Open
			rv.OpenPulls = ix.OpenPulls
		}
	}
	// The default branch is linked by a name that opens it, not an
	// equal-named tag (#68).
	if e, ok := st.Refs[st.Head]; ok && strings.HasPrefix(st.Head, "refs/heads/") {
		rv.Head, rv.HeadOID = b.linkRef(st.Head), e.OID
	} else {
		if len(rv.Branches) > 0 {
			rv.Head, rv.HeadOID = rv.Branches[0].Link, st.Refs["refs/heads/"+rv.Branches[0].Label].OID
		} else {
			// No branch: a repository of tags only opens on its last
			// tag by name that is a commit (a tag may name a file),
			// rather than show as empty (#69).
			var tags []string
			for name := range st.Refs {
				if t, ok := strings.CutPrefix(name, "refs/tags/"); ok {
					tags = append(tags, t)
				}
			}
			sort.Sort(sort.Reverse(sort.StringSlice(tags)))
			for _, tag := range tags {
				if c, err := g.Peel(st.Refs["refs/tags/"+tag].OID); err == nil {
					rv.Head, rv.HeadOID = b.linkRef("refs/tags/"+tag), c
					break
				}
			}
		}
	}
	return b, true
}

func (s *Server) uiError(w http.ResponseWriter, err error) {
	s.logf("ui: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// resolve splits rest into a ref (branch, tag or full commit id), the commit
// it names, and a path within it. ref is returned as the pages link it
// (linkRef), so links from the page keep to the same revision.
//
// A full commit id first is that commit, though a branch be named so
// (refs/heads/<id> reaches the branch) (#67). A full ref name first is
// matched among full names only, so no short name reaches into it. Else
// the longest branch or tag name, short or full, that rest starts with.
func (b *browse) resolve(rest string) (ref, commit, p string, ok bool) {
	rest = strings.Trim(rest, "/")
	first, _, _ := strings.Cut(rest, "/")
	if gitx.SHARE.MatchString(first) {
		if c, err := b.g.Peel(first); err == nil {
			return finish(first, first, c, rest)
		}
	}
	var matched, full string
	match := func(name, refName string) {
		if name == "" || (rest != name && !strings.HasPrefix(rest, name+"/")) {
			return
		}
		// A full name wins over a short one of the same length (a branch
		// named refs/tags/v1), whatever order the refs come in.
		if len(name) > len(matched) || (len(name) == len(matched) && name == refName) {
			matched, full = name, refName
		}
	}
	for name := range b.st.Refs {
		if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") {
			match(name, name)
		}
	}
	if matched == "" || !strings.HasPrefix(rest, "refs/") {
		for name := range b.st.Refs {
			if (strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/")) && !b.shadowed(name) {
				match(shortName(name), name) // a branch wins over a tag of the same name
			}
		}
	}
	if matched == "" {
		return "", "", "", false
	}
	c, err := b.g.Peel(b.st.Refs[full].OID)
	if err != nil {
		return "", "", "", false
	}
	return finish(b.linkRef(full), matched, c, rest)
}

// finish is resolve's answer: the path is what follows the matched name.
func finish(ref, matched, commit, rest string) (string, string, string, bool) {
	p := strings.Trim(strings.TrimPrefix(rest, matched), "/")
	if !validPath(p) {
		return "", "", "", false
	}
	return ref, commit, p, true
}

// pathEscape escapes each segment of a ref or path for a URL's path: a
// file named v#2.md or a%20b.txt is linked as itself, not cut at # or ?
// nor decoded (#63). The handlers read the decoded path.
func pathEscape(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func validPath(p string) bool {
	if p == "" {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// ---- pages ----

type homeOrg struct {
	Org   org.Record
	Role  org.Role
	Repos []homeRow
}

type homeData struct {
	Orgs    []homeOrg
	Invites []myInvite // open invitations to the signed-in person
}

type homeRow struct {
	Name, Head  string
	Private     bool
	Unavailable bool
	Refs        int
	Pushed      time.Time
}

// uiHome lists every organization and the repositories the signed-in user
// may see in it, the user's own organizations first.
func (s *Server) uiHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, _ := s.sessionUser(r)
	recs, err := s.registry().Orgs(ctx)
	if err != nil {
		s.uiError(w, err)
		return
	}
	var orgs []homeOrg
	for _, rec := range recs {
		v, err := s.orgView(ctx, caller{Signer: user, User: user}, rec.Name)
		if err != nil {
			s.uiError(w, err)
			return
		}
		ho := homeOrg{Org: rec, Role: v.Role}
		for _, rs := range v.Repos {
			row := homeRow{Name: rec.Name + "/" + rs.Name, Private: rs.Visibility == org.Private}
			t, err := s.resolve(ctx, rec.Name, rs.Name)
			var st *repo.State
			if err == nil {
				st, err = t.rp.Load(ctx)
			}
			if err != nil {
				row.Unavailable = true
				s.logf("home %s: %v", row.Name, err)
			} else {
				row.Refs, row.Head = len(st.Refs), strings.TrimPrefix(st.Head, "refs/heads/")
				for _, e := range st.Refs {
					if e.Update != nil && time.Unix(e.Update.Time, 0).After(row.Pushed) {
						row.Pushed = time.Unix(e.Update.Time, 0)
					}
				}
			}
			ho.Repos = append(ho.Repos, row)
		}
		sort.SliceStable(ho.Repos, func(i, j int) bool { return ho.Repos[i].Pushed.After(ho.Repos[j].Pushed) })
		orgs = append(orgs, ho)
	}
	sort.SliceStable(orgs, func(i, j int) bool { return orgs[i].Role.Rank() > orgs[j].Role.Rank() })
	d := homeData{Orgs: orgs}
	if s.Accounts != nil {
		if z, _ := s.zgSessionOf(r); z != nil {
			if invs, err := s.myInvites(ctx, z); err == nil {
				d.Invites = invs
			}
		}
	}
	s.render(w, r, http.StatusOK, "home.html", page{Title: "Repositories", Data: d})
}

// uiOrg shows an organization: its repositories, and to members its members.
func (s *Server) uiOrg(w http.ResponseWriter, r *http.Request, name string) {
	user, _ := s.sessionUser(r)
	v, err := s.orgView(r.Context(), caller{Signer: user, User: user}, name)
	if err != nil {
		if statusOf(err) == http.StatusInternalServerError {
			s.uiError(w, err)
		} else {
			s.notFound(w, r, page{}, "No organization named "+name+".")
		}
		return
	}
	ctx := r.Context()
	if s.Accounts != nil && v.Role == "" && v.Org.Kind == org.KindOrg {
		// A member of the 0G account who is not recorded here yet (they
		// joined elsewhere, or a recording failed): record them now.
		if z, _ := s.zgSessionOf(r); z != nil {
			if role, err := s.syncMember(ctx, z, v.Org.Account); err == nil && role != "" && role != "billing" {
				if v2, err := s.orgView(ctx, caller{Signer: user, User: user}, name); err == nil {
					v = v2
				}
			}
		}
	}
	d := orgPage{OrgResponse: v}
	if s.Accounts != nil {
		d.Billing = s.orgBilling(ctx, r, v.Org)
		d.Invites = s.openInvites(ctx, r, v.Org, v.Role)
		d.Idem = account.NewIdempotencyKey()
	}
	s.render(w, r, http.StatusOK, "org.html", page{Title: name, Data: d})
}

// orgPage is the organization page: the organization, and its money for
// an owner or billing manager of its 0G account signed in with it.
type orgPage struct {
	*OrgResponse
	Billing *orgBilling
	Invites []inviteView // open invitations, for owners and admins
	Idem    string       // the invite form's idempotency key
}

// uiOrgMembers applies the organization page's member form; the rules are
// the organization's (org.Registry.SetMember), not the page's.
func (s *Server) uiOrgMembers(w http.ResponseWriter, r *http.Request, name string) {
	user, ok := s.formUser(w, r)
	if !ok {
		return
	}
	addr := s.resolveUser(r.Context(), r.PostFormValue("address"))
	role := r.PostFormValue("role")
	var err error
	if addr == "" {
		err = fmt.Errorf("%q is no one here: give a username or a wallet address", r.PostFormValue("address"))
	} else {
		err = s.atZGFirst(r, name, addr, role)
	}
	if err == nil {
		err = s.setOrgMember(r.Context(), caller{Signer: user, User: user}, name, addr, role)
	}
	if err != nil {
		flash(w, "err", userMessage(err))
	} else {
		s.logf("org %s: %s → %s by %s (web)", name, addr, role, user)
		who := s.displayName(r.Context(), addr)
		msg := who + " is now " + roleName(role) + "."
		if role == "none" {
			msg = who + " is no longer a member. New pushes to private repositories are sealed from them."
		}
		flash(w, "ok", msg)
	}
	http.Redirect(w, r, nsURL(name), http.StatusSeeOther)
}

type treeData struct {
	Path    string
	Entries []gitx.TreeEntry
	Last    *gitx.Commit
	Count   int
	Readme  *fileView
}

func (s *Server) uiRepo(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	if !b.rv.Empty && b.rv.Head == "" {
		// Refs, but none to open (tags of files only): list them.
		http.Redirect(w, r, "/"+b.rp.Name+"/-/refs", http.StatusSeeOther)
		return
	}
	if b.rv.Empty || b.rv.Head == "" {
		scheme, host := s.origin(r)
		s.render(w, r, http.StatusOK, "empty.html", page{Title: b.rp.Name, Repo: b.rv, Tab: "code", Data: scheme + "://" + host})
		return
	}
	ref, commit, _, ok := b.resolve(b.rv.Head)
	if !ok {
		s.notFound(w, r, page{Repo: b.rv, Tab: "code"}, "No such branch or tag.")
		return
	}
	s.tree(w, r, b, ref, commit, "")
}

func (s *Server) uiTree(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	ref, commit, p, ok := b.resolve(r.PathValue("rest"))
	if !ok {
		s.notFound(w, r, page{Repo: b.rv, Tab: "code"}, "No such branch, tag or path.")
		return
	}
	s.tree(w, r, b, ref, commit, p)
}

func (s *Server) tree(w http.ResponseWriter, r *http.Request, b *browse, ref, commit, p string) {
	b.rv.Ref = ref
	pg := page{Title: b.rp.Name, Repo: b.rv, Tab: "code"}
	if t := b.g.ObjectType(commit + ":" + p); t != "tree" {
		s.notFound(w, r, pg, "No directory "+p+" at "+ref+".")
		return
	}
	entries, err := b.g.LsTree(commit, p)
	if err != nil {
		s.uiError(w, err)
		return
	}
	d := treeData{Path: p, Entries: entries}
	if cs, err := b.g.Log(commit, p, 1, 0); err == nil && len(cs) == 1 {
		d.Last = &cs[0]
	}
	if p == "" {
		d.Count = b.g.CommitCount(commit)
	}
	for _, e := range entries {
		if e.Type == "blob" && strings.HasPrefix(strings.ToLower(e.Name), "readme") {
			if fv, err := s.fileView(b, commit, path.Join(p, e.Name), false); err == nil {
				d.Readme = fv
			}
			break
		}
	}
	if p != "" {
		pg.Title = p + " · " + b.rp.Name
	}
	pg.Data = d
	s.render(w, r, http.StatusOK, "tree.html", pg)
}

type fileView struct {
	Path     string
	Size     int64
	Binary   bool
	TooLarge bool
	Lines    []string
	Markdown template.HTML // set when rendered
	Last     *gitx.Commit
}

func (s *Server) fileView(b *browse, commit, p string, plain bool) (*fileView, error) {
	data, size, err := b.g.ReadBlob(commit, p, maxBlobView)
	if err != nil {
		return nil, err
	}
	fv := &fileView{Path: p, Size: size}
	switch {
	case size > maxBlobView:
		fv.TooLarge = true
	case isBinary(data):
		fv.Binary = true
	case !plain && strings.EqualFold(path.Ext(p), ".md"):
		var buf bytes.Buffer
		if err := markdown.Convert(data, &buf); err != nil {
			return nil, err
		}
		fv.Markdown = template.HTML(buf.String()) // goldmark escapes text and drops raw HTML
	default:
		text := strings.TrimSuffix(string(data), "\n")
		fv.Lines = strings.Split(text, "\n")
	}
	return fv, nil
}

func isBinary(b []byte) bool {
	head := b
	if len(head) > 8000 {
		head = head[:8000]
	}
	return bytes.IndexByte(head, 0) >= 0 || !utf8.Valid(head[:utf8ValidPrefix(head)])
}

// utf8ValidPrefix trims a rune cut off at the end of a prefix.
func utf8ValidPrefix(b []byte) int {
	n := len(b)
	for i := 0; i < 3 && n > 0 && !utf8.Valid(b[:n]); i++ {
		n--
	}
	return n
}

func (s *Server) uiBlob(w http.ResponseWriter, r *http.Request) {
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
	fv, err := s.fileView(b, commit, p, r.URL.Query().Get("plain") == "1")
	if err != nil {
		s.uiError(w, err)
		return
	}
	if cs, err := b.g.Log(commit, p, 1, 0); err == nil && len(cs) == 1 {
		fv.Last = &cs[0]
	}
	pg.Title = p + " · " + b.rp.Name
	pg.Data = fv
	s.render(w, r, http.StatusOK, "blob.html", pg)
}

// uiRaw serves a file's bytes as an attachment-safe download: never as HTML
// on the gateway's origin.
func (s *Server) uiRaw(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	_, commit, p, ok := b.resolve(r.PathValue("rest"))
	if !ok || p == "" || b.g.ObjectType(commit+":"+p) != "blob" {
		http.NotFound(w, r)
		return
	}
	data, size, err := b.g.ReadBlob(commit, p, maxRawBytes)
	if err != nil {
		s.uiError(w, err)
		return
	}
	if size > maxRawBytes {
		http.Error(w, "file too large for the browser: clone the repository", http.StatusRequestEntityTooLarge)
		return
	}
	ct := "text/plain; charset=utf-8"
	if isBinary(data) {
		ct = "application/octet-stream"
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(p)))
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Write(data)
}

type commitsData struct {
	Path    string
	Commits []gitx.Commit
	Page    int
	More    bool
}

func (s *Server) uiCommits(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Repo: b.rv, Tab: "commits"}
	ref, commit, p, ok := b.resolve(r.PathValue("rest"))
	if !ok {
		s.notFound(w, r, pg, "No such branch, tag or path.")
		return
	}
	b.rv.Ref = ref
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	n = max(n, 1)
	cs, err := b.g.Log(commit, p, commitsPage+1, (n-1)*commitsPage)
	if err != nil {
		s.uiError(w, err)
		return
	}
	d := commitsData{Path: p, Page: n, More: len(cs) > commitsPage}
	if d.More {
		cs = cs[:commitsPage]
	}
	d.Commits = cs
	pg.Title = "Commits · " + b.rp.Name
	pg.Data = d
	s.render(w, r, http.StatusOK, "commits.html", pg)
}

type diffFile struct {
	Name   string // as shown: the path, or old → new for a rename
	Status string // A, M, D, R... ("" when unknown)
	// LinkRev and LinkPath are where "view file" goes: the commit and the
	// new path, or for a deleted file the parent and the old path (#67).
	LinkRev, LinkPath string
	Lines             []diffLine
}

type diffLine struct {
	Kind string // add | del | hunk | meta | ctx
	Text string
}

type commitData struct {
	Commit    gitx.Commit
	Stat      string
	Files     []diffFile
	Truncated bool
}

func (s *Server) uiCommit(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Repo: b.rv, Tab: "commits"}
	sha := r.PathValue("sha")
	if !gitx.SHARE.MatchString(sha) || b.g.ObjectType(sha) != "commit" {
		s.notFound(w, r, pg, "No such commit.")
		return
	}
	c, err := b.g.CommitInfo(sha)
	if err != nil {
		s.uiError(w, err)
		return
	}
	parent := ""
	if len(c.Parents) > 0 {
		parent = c.Parents[0]
	}
	raw, truncated, err := b.g.Diff(sha, parent, maxDiff)
	if err != nil {
		s.uiError(w, err)
		return
	}
	changes, err := b.g.Changes(sha, parent)
	if err != nil {
		s.uiError(w, err)
		return
	}
	d := commitData{Commit: c, Truncated: truncated}
	d.Stat, d.Files = parseDiff(string(raw), changes, sha, parent)
	pg.Title = c.Subject + " · " + b.rp.Name
	pg.Data = d
	s.render(w, r, http.StatusOK, "commit.html", pg)
}

// gitHeader is the line diff-tree starts change c's patch with, its
// paths quoted as git quotes them (#66).
func gitHeader(c gitx.Change) string {
	old, new := c.Old, c.New
	if old == "" {
		old = new
	}
	if new == "" {
		new = old
	}
	return "diff --git " + gitQuote("a/"+old) + " " + gitQuote("b/"+new)
}

// gitQuote is git's C-style quoting of a path (quote_c_style, with
// core.quotePath off): left as is unless it holds a control character, a
// double quote or a backslash; then in double quotes, those escaped.
func gitQuote(p string) string {
	if !strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == '"' || r == '\\' || r == 0x7f }) {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// fileOf is the shown file for change c of commit oid, whose first parent
// is parent.
func fileOf(c gitx.Change, oid, parent string) diffFile {
	f := diffFile{Name: c.New, Status: c.Status, LinkRev: oid, LinkPath: c.New}
	switch {
	case c.Status == "D":
		f.Name, f.LinkRev, f.LinkPath = c.Old, parent, c.Old
	case c.Old != "" && c.Old != c.New:
		f.Name = c.Old + " → " + c.New
	}
	return f
}

// parseDiff splits diff-tree --stat -p output into its stat and per-file
// line lists. Each file's name and status come from changes (Changes'
// exact names, in the same order), not from parsing its header line,
// which a name with " b/" or quoted characters would mislead (#66).
func parseDiff(raw string, changes []gitx.Change, oid, parent string) (string, []diffFile) {
	var stat strings.Builder
	var files []diffFile
	next := 0
	for _, l := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		if strings.HasPrefix(l, "diff --git ") {
			switch {
			case next < len(changes) && l == gitHeader(changes[next]):
				files = append(files, fileOf(changes[next], oid, parent))
				next++
			case next > 0 && changes[next-1].Status == "T" && l == gitHeader(changes[next-1]):
				// A type change is shown as a deletion and an addition.
				files = append(files, fileOf(changes[next-1], oid, parent))
			case next < len(changes):
				files = append(files, fileOf(changes[next], oid, parent))
				next++
			default:
				name := l[len("diff --git "):]
				if i := strings.Index(name, " b/"); i >= 0 {
					name = name[i+3:]
				}
				files = append(files, diffFile{Name: name, LinkRev: oid, LinkPath: name})
			}
			continue
		}
		if len(files) == 0 {
			stat.WriteString(l + "\n")
			continue
		}
		f := &files[len(files)-1]
		kind := "ctx"
		switch {
		case strings.HasPrefix(l, "@@"):
			kind = "hunk"
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"),
			strings.HasPrefix(l, "index "), strings.HasPrefix(l, "new file"),
			strings.HasPrefix(l, "deleted file"), strings.HasPrefix(l, "similarity"),
			strings.HasPrefix(l, "rename "), strings.HasPrefix(l, "Binary files"):
			kind = "meta"
		case strings.HasPrefix(l, "+"):
			kind = "add"
		case strings.HasPrefix(l, "-"):
			kind = "del"
		}
		f.Lines = append(f.Lines, diffLine{Kind: kind, Text: l})
	}
	return strings.TrimSpace(stat.String()), files
}

type refRow struct {
	Name, Kind, OID string
	Link            string // the revision as linked, "" if it names no commit (#69)
	Type            string // what it names, if not a commit
	Commit          *gitx.Commit
	Signer          string
	Signed          time.Time
	Verified        bool
	HasStatement    bool
	Protected       bool
	Default         bool
	Pulls           []int // the open pull requests from this branch
}

func (s *Server) uiRefs(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	var rows []refRow
	var pulls repo.OpenPulls
	if b.rv.IssuesOn {
		pulls, _ = b.rp.OpenPullsByHead(r.Context()) // the links are a convenience
	}
	for full, e := range b.st.Refs {
		row := refRow{OID: e.OID, Protected: b.st.ACL.IsProtected(full), Default: full == b.st.Head}
		for _, p := range pulls[full] {
			row.Pulls = append(row.Pulls, p.N)
		}
		slices.Sort(row.Pulls)
		switch {
		case strings.HasPrefix(full, "refs/heads/"):
			row.Name, row.Kind = strings.TrimPrefix(full, "refs/heads/"), "branch"
		case strings.HasPrefix(full, "refs/tags/"):
			row.Name, row.Kind = strings.TrimPrefix(full, "refs/tags/"), "tag"
		default:
			row.Name, row.Kind = full, "other"
		}
		if c, err := b.g.Peel(e.OID); err == nil {
			if row.Kind != "other" {
				row.Link = b.linkRef(full)
			}
			if ci, err := b.g.CommitInfo(c); err == nil {
				row.Commit = &ci
			}
		} else {
			// A tag of a file or tree: listed as what it is, with
			// nothing to browse (#69).
			row.Type = b.g.ObjectType(e.OID + "^{}")
		}
		if e.Update != nil {
			row.HasStatement = true
			row.Signer = e.Update.Signer
			row.Signed = time.Unix(e.Update.Time, 0)
			row.Verified = e.Update.Verify(b.rp.Name, full, e.OID) == nil
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		if rows[i].Default != rows[j].Default {
			return rows[i].Default
		}
		return rows[i].Name < rows[j].Name
	})
	s.render(w, r, http.StatusOK, "refs.html", page{Title: "Branches and tags · " + b.rp.Name, Repo: b.rv, Tab: "refs", Data: rows})
}

// ---- signed-in actions ----

// uiNewForm offers the namespaces the user may create repositories in:
// their own, then their organizations.
func (s *Server) uiNewForm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, _ := s.sessionUser(r)
	d := newData{Selected: r.URL.Query().Get("ns")}
	if user != "" {
		mine, err := s.registry().UserOrgs(ctx, user)
		if err != nil {
			s.uiError(w, err)
			return
		}
		for name := range mine {
			if rec, err := s.registry().Lookup(ctx, name); err == nil {
				d.Namespaces = append(d.Namespaces, *rec)
			}
		}
		sort.Slice(d.Namespaces, func(i, j int) bool {
			a, b := d.Namespaces[i], d.Namespaces[j]
			if (a.Kind == org.KindPersonal) != (b.Kind == org.KindPersonal) {
				return a.Kind == org.KindPersonal
			}
			return a.Name < b.Name
		})
	}
	s.render(w, r, http.StatusOK, "new.html", page{Title: "New repository", Data: d})
}

type newData struct {
	Namespaces []org.Record
	Selected   string
}

func (s *Server) uiNewRepo(w http.ResponseWriter, r *http.Request) {
	user, ok := s.formUser(w, r)
	if !ok {
		return
	}
	orgName := r.PostFormValue("org")
	name := strings.TrimSpace(r.PostFormValue("name"))
	visibility := r.PostFormValue("visibility")
	// A reserved namespace's owner sets its storage up with its first
	// repository.
	if z, _ := s.zgSessionOf(r); z != nil {
		if rec, err := s.registry().Lookup(r.Context(), orgName); err == nil && rec.Pending() && rec.Owner == user {
			if err := s.setUpStorage(r.Context(), z, orgName); err != nil {
				s.logf("set up %s: %v", orgName, err)
				flash(w, "err", orgName+"'s storage is not set up yet: "+setUpRefused(err))
				http.Redirect(w, r, "/-/new", http.StatusSeeOther)
				return
			}
		}
	}
	err := s.doCreateRepo(r.Context(), caller{Signer: user, User: user}, orgName, name, visibility)
	if err != nil {
		flash(w, "err", userMessage(err))
		http.Redirect(w, r, "/-/new", http.StatusSeeOther)
		return
	}
	full := orgName + "/" + name
	s.logf("create %s (%s) by %s (web)", full, visibility, user)
	flash(w, "ok", "Created "+full+". Push to it with git.")
	http.Redirect(w, r, "/"+full, http.StatusSeeOther)
}

func (s *Server) uiSettings(w http.ResponseWriter, r *http.Request) {
	b, ok := s.open(w, r)
	if !ok {
		return
	}
	pg := page{Title: "Settings · " + b.rp.Name, Repo: b.rv, Tab: "settings"}
	if b.st.ACL == nil {
		s.notFound(w, r, pg, "This repository was pushed directly to the store, not created through a gateway: it has no permissions to manage.")
		return
	}
	s.render(w, r, http.StatusOK, "settings.html", pg)
}

// uiSettingsPost applies a settings form: what is allowed is the
// repository's rule (repo.SetRole, repo.Protect), not the page's.
func (s *Server) uiSettingsPost(w http.ResponseWriter, r *http.Request, action string) {
	user, ok := s.formUser(w, r)
	if !ok {
		return
	}
	c := caller{Signer: user, User: user}
	t, err := s.writable(r.Context(), c, r.PathValue("ns"), r.PathValue("name"))
	if err != nil {
		// A server-side failure (a busy store, a gateway missing its
		// content key) is not "not found"; only refusals are hidden.
		if code := statusOf(err); code >= 500 {
			http.Error(w, err.Error(), code)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	rp := t.rp
	back := "/" + rp.Name + "/-/settings"
	var msg string
	switch action {
	case "members":
		role, perr := repo.ParseRole(r.PostFormValue("role"))
		addr := s.resolveUser(r.Context(), r.PostFormValue("address"))
		switch {
		case perr != nil:
			err = perr
		case addr == "":
			err = fmt.Errorf("%q is no one here: give a username or a wallet address", r.PostFormValue("address"))
		default:
			err = s.editRepoACL(r.Context(), t, c, func(acl *repo.ACL, by repo.Role) error { return setRole(acl, by, addr, role) })
		}
		who := s.displayName(r.Context(), addr)
		msg = who + " is now " + role.String() + "."
		if role == repo.RoleNone {
			msg = who + " no longer has a role."
		}
	case "protect":
		ref := strings.TrimSpace(r.PostFormValue("ref"))
		on := r.PostFormValue("on") == "1"
		err = s.editRepoACL(r.Context(), t, c, func(acl *repo.ACL, _ repo.Role) error { return protectRef(acl, ref, on) })
		msg = ref + " is now protected."
		if !on {
			msg = ref + " is no longer protected."
		}
	case "issues":
		on := r.PostFormValue("on") == "1"
		err = s.editRepoACL(r.Context(), t, c, func(acl *repo.ACL, _ repo.Role) error { acl.NoIssues = !on; return nil })
		msg = "Issues are on."
		if !on {
			msg = "Issues are off. Existing issues are kept, hidden, until they are turned back on."
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		flash(w, "err", userMessage(err))
	} else {
		s.logf("settings %s %s by %s (web)", rp.Name, action, user)
		flash(w, "ok", msg)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// userMessage is an error as a person reads it.
func userMessage(err error) string {
	m := err.Error()
	m = strings.TrimPrefix(m, "repo: ")
	if m == "" {
		return "Something went wrong."
	}
	return strings.ToUpper(m[:1]) + m[1:] + "."
}

// ---- helpers ----

func shorten(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func shortAddr(a string) string {
	if len(a) < 12 {
		return a
	}
	return a[:6] + "…" + a[len(a)-4:]
}

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "day") + " ago"
	}
	return "on " + t.UTC().Format("Jan 2, 2006")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

func humanSize(n int64) string {
	switch {
	case n < 0:
		return ""
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
}

type crumb struct{ Name, Path string }

// crumbs splits a path into its breadcrumbs.
func crumbs(p string) []crumb {
	if p == "" {
		return nil
	}
	var out []crumb
	segs := strings.Split(p, "/")
	for i, s := range segs {
		out = append(out, crumb{Name: s, Path: strings.Join(segs[:i+1], "/")})
	}
	return out
}

// hue is a stable color for a name's avatar, 0 to 359.
// glyph draws a commit id as rows×cols cells of w×h pixels, gap apart:
// cell i shows hex digit i of the id at one of four strengths, so the
// same commit always draws the same glyph, and the first cells are the
// short id the page prints beside it. A numbered glyph's cells carry
// their index, for the header's one-time settle.
func glyph(oid string, rows, cols, w, h, gap int, numbered bool) template.HTML {
	n := rows * cols
	if len(oid) < n {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="glyph" viewBox="0 0 %d %d" width="%d" height="%d" aria-hidden="true">`,
		cols*(w+gap)-gap, rows*(h+gap)-gap, cols*(w+gap)-gap, rows*(h+gap)-gap)
	for i := 0; i < n; i++ {
		v, err := strconv.ParseUint(oid[i:i+1], 16, 8)
		if err != nil {
			return ""
		}
		fmt.Fprintf(&b, `<rect class="g%d" x="%d" y="%d" width="%d" height="%d"`, v>>2, i%cols*(w+gap), i/cols*(h+gap), w, h)
		if numbered {
			fmt.Fprintf(&b, ` style="--i:%d"`, i)
		}
		b.WriteString("/>")
	}
	b.WriteString("</svg>")
	return template.HTML(b.String())
}

func hue(name string) int {
	h := uint32(2166136261)
	for i := 0; i < len(name); i++ {
		h = (h ^ uint32(name[i])) * 16777619
	}
	return int(h % 360)
}

// initial is a name's first letter or digit, for its avatar.
func initial(name string) string {
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return strings.ToUpper(string(r))
		}
	}
	return "?"
}

// installScript installs 0git and git-remote-0g from the latest GitHub
// release (the repository's install.sh), naming this site, and whether it
// pairs computers with 0git login, in the steps it prints:
//
//	curl -fsSL https://<site>/install.sh | sh
func (s *Server) installScript(w http.ResponseWriter, r *http.Request) {
	scheme, host := s.origin(r)
	site := scheme + "://" + host
	// Only an account service pairs (#105): without one, POST /v1/login
	// is 501 and the steps configure a wallet instead.
	login := "no"
	if s.Accounts != nil {
		login = "yes"
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	// The installer is downloaded whole before it runs: piped into sh, a
	// failed download would run nothing and still exit 0. The function
	// keeps a truncated copy of this script from running at all.
	fmt.Fprintf(w, `#!/bin/sh
# Installs 0git and git-remote-0g, 0github's command-line tools, for %s.
# The installer itself: https://github.com/0gfoundation/0github/blob/main/install.sh
set -eu
install_0git() {
	ZEROGIT_GATEWAY='%s'
	ZEROGIT_LOGIN=%s
	export ZEROGIT_GATEWAY ZEROGIT_LOGIN
	script=$(mktemp "${TMPDIR:-/tmp}/0git-install.XXXXXX")
	trap 'rm -f "$script"' EXIT
	if ! curl -fsSL %s -o "$script"; then
		echo "0git: could not download the installer from %s" >&2
		exit 1
	fi
	sh "$script"
}
install_0git
`, safeSite(site), safeSite(site), login, installerURL, installerURL)
}

// installerURL is the repository's install.sh, which installScript runs.
const installerURL = "https://raw.githubusercontent.com/0gfoundation/0github/main/install.sh"

// safeSite keeps a site URL to the characters a URL of it needs, so the
// request's Host cannot write shell into the script.
func safeSite(u string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(":/.-_[]", r) {
			return r
		}
		return -1
	}, u)
}

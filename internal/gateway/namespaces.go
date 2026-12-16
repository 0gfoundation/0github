package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Namespaces from the web (design §12.5): a username, which names the
// person's personal namespace, backed by their personal 0G account; new
// organizations, each with a 0G org account of its own; and setting up a
// namespace's storage, which its account pays for.
//
//	GET  /-/welcome        choose a username (once)
//	POST /-/welcome
//	GET  /-/orgs/new       a new organization
//	POST /-/orgs/new
//	POST /{ns}/-/setup     set up a reserved namespace's storage (its owner)

// reserved are names the site's own paths use: /install.sh is the
// installer, which a namespace of that name would never reach (#70).
var reserved = map[string]bool{"v1": true, "api": true, "new": true, "settings": true, "account": true,
	"signin": true, "login": true, "keys": true, "logout": true, "admin": true, "orgs": true, "welcome": true, "static": true,
	"install.sh": true}

func checkName(name string) error {
	if !org.ValidName(name) {
		return errors.New("a name is letters, digits, '.', '-' and '_', at most 63 of them, starting with a letter or a digit")
	}
	if reserved[strings.ToLower(name)] {
		return fmt.Errorf("%q is reserved", name)
	}
	return nil
}

var notName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// suggestName makes a username from an email's local part.
func suggestName(email string) string {
	local, _, _ := strings.Cut(email, "@")
	n := strings.Trim(notName.ReplaceAllString(local, "-"), "-._")
	if len(n) > 39 {
		n = n[:39]
	}
	if checkName(n) != nil {
		return ""
	}
	return n
}

// zgPage is a page for a 0G-signed-in person: their session, or, if they
// have none, a redirect to sign in that brings them back.
func (s *Server) zgPage(w http.ResponseWriter, r *http.Request) (*zgSession, bool) {
	z, _ := s.zgSessionOf(r)
	if z == nil {
		http.Redirect(w, r, "/-/signin?return="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return nil, false
	}
	return z, true
}

type welcomeData struct {
	Suggest, Return string
}

func (s *Server) uiWelcome(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zgPage(w, r)
	if !ok {
		return
	}
	name, err := s.registry().Personal(r.Context(), z.UserID)
	if err != nil {
		s.uiError(w, err)
		return
	}
	if name != "" {
		http.Redirect(w, r, "/"+name, http.StatusSeeOther)
		return
	}
	d := welcomeData{Suggest: suggestName(z.Email), Return: safeReturn(r.URL.Query().Get("return"))}
	s.render(w, r, http.StatusOK, "welcome.html", page{Title: "Choose a username", Data: d})
}

// uiWelcomePost takes a username: it reserves the name for the person's
// personal namespace, backed by their personal 0G account, and tries to
// set up its storage.
func (s *Server) uiWelcomePost(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	name := strings.TrimSpace(r.PostFormValue("name"))
	ret := safeReturn(r.PostFormValue("return"))
	back := "/-/welcome?return=" + url.QueryEscape(ret)
	err := checkName(name)
	var personal *account.Account
	if err == nil {
		personal, err = s.accountOf(ctx, z, func(a account.Account) bool { return a.Kind == "personal" })
	}
	if err == nil {
		now := s.now().Unix()
		err = s.registry().Create(ctx, org.Record{Name: name, Account: personal.ID, Kind: org.KindPersonal, Created: now},
			org.MemberRec{User: z.UserID, Added: now, By: z.UserID})
	}
	if err != nil {
		s.logf("username %q for %s: %v", name, z.UserID, err)
		flash(w, "err", namespaceRefused(err))
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	s.logf("username %s for %s (account %s)", name, z.UserID, personal.ID)
	s.flashSetUp(ctx, w, z, name, "Your username is "+name+".")
	if ret == "" {
		ret = "/" + name
	}
	http.Redirect(w, r, ret, http.StatusSeeOther)
}

type newOrgData struct {
	Idem string
}

func (s *Server) uiNewOrgForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.zgPage(w, r); !ok {
		return
	}
	s.render(w, r, http.StatusOK, "neworg.html", page{Title: "New organization", Data: newOrgData{Idem: account.NewIdempotencyKey()}})
}

// uiNewOrg makes an organization: a 0G org account the person owns, and
// the namespace it backs, with them as its owner.
func (s *Server) uiNewOrg(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	name := strings.TrimSpace(r.PostFormValue("name"))
	err := checkName(name)
	if err == nil {
		if _, lerr := s.registry().Lookup(ctx, name); lerr == nil {
			err = fmt.Errorf("%w: %s is taken", org.ErrTaken, name)
		} else if !errors.Is(lerr, org.ErrNoOrg) {
			err = lerr
		}
	}
	var a *account.Account
	if err == nil {
		a, err = s.Accounts.CreateOrg(ctx, z.Session, name, r.PostFormValue("idem"))
	}
	if err == nil {
		now := s.now().Unix()
		err = s.registry().Create(ctx, org.Record{Name: name, Account: a.ID, Kind: org.KindOrg, Created: now},
			org.MemberRec{User: z.UserID, Added: now, By: z.UserID})
	}
	if err != nil {
		s.logf("new org %q by %s: %v", name, z.UserID, err)
		flash(w, "err", namespaceRefused(err))
		http.Redirect(w, r, "/-/orgs/new", http.StatusSeeOther)
		return
	}
	s.logf("new org %s by %s: 0G account %s", name, z.UserID, a.ID)
	s.flashSetUp(ctx, w, z, name, "Created "+name+".")
	http.Redirect(w, r, "/"+name, http.StatusSeeOther)
}

// uiSetUp sets up a reserved namespace's storage, for its owner.
func (s *Server) uiSetUp(w http.ResponseWriter, r *http.Request, name string) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	s.flashSetUp(r.Context(), w, z, name, "")
	http.Redirect(w, r, "/"+name, http.StatusSeeOther)
}

// flashSetUp sets up a namespace's storage, and leaves what happened for
// the next page: done (after lead), or why not and what to do.
func (s *Server) flashSetUp(ctx context.Context, w http.ResponseWriter, z *zgSession, name, lead string) {
	err := s.setUpStorage(ctx, z, name)
	if lead != "" {
		lead += " "
	}
	switch {
	case err == nil:
		flash(w, "ok", lead+"All set: you can create repositories now.")
	default:
		s.logf("set up %s: %v", name, err)
		flash(w, "err", lead+"Storage is not set up yet: "+setUpRefused(err)+" Then finish setting up on this page.")
	}
}

// setUpStorage gives a reserved namespace its KV stream (design §12.5): a
// one-time storage key, registered in the namespace's account under the
// owner's principal with the owner's session, creates it, so the account
// owns it and the owner's principal administers it; the key makes the
// gateway's principal a writer, and is revoked.
func (s *Server) setUpStorage(ctx context.Context, z *zgSession, name string) error {
	// One set-up of a name at a time here: two at once would each make a
	// stream, and only one be recorded (#56).
	unlock := s.lock("setup/" + name)
	defer unlock()
	rec, err := s.registry().Lookup(ctx, name)
	if err != nil {
		return err
	}
	switch {
	case !rec.Pending():
		return nil
	case rec.Owner != z.UserID:
		return fmt.Errorf("%w: only %s's owner sets up its storage", repo.ErrForbidden, name)
	case s.As == nil:
		return fail(http.StatusNotImplemented, "this gateway cannot set up storage")
	}
	a, err := s.accountOf(ctx, z, func(a account.Account) bool { return a.ID == rec.Account })
	if err != nil {
		return err
	}
	k, err := crypto.GenerateKey()
	if err != nil {
		return err
	}
	nonce, err := s.Accounts.KeyNonce(ctx, z.Session)
	if err != nil {
		return err
	}
	addr := crypto.PubkeyToAddress(k.PublicKey).Hex()
	sig, err := repo.SignText(k, account.KeyMessage(a.ID, a.PrincipalID, nonce))
	if err != nil {
		return err
	}
	key, err := s.Accounts.RegisterKey(ctx, z.Session, a.ID, account.NewKey{Principal: a.PrincipalID,
		Name: "0github: set up " + name, Products: []string{"storage"}, Address: addr, Nonce: nonce, Signature: sig})
	if err != nil {
		return err
	}
	defer func() {
		if err := s.Accounts.RevokeKey(context.WithoutCancel(ctx), z.Session, key.ID); err != nil {
			s.logf("set up %s: revoke the one-time key %s: %v", name, addr, err)
		}
	}()
	agent, err := s.As(k)
	if err != nil {
		return err
	}
	defer closeAgent(agent)
	stream, err := s.madeStream(ctx, rec, agent, addr)
	if err != nil {
		return err
	}
	if s.Principal != "" {
		if err := agent.GrantWriter(ctx, stream, s.Principal); err != nil {
			return err
		}
	}
	if _, err := s.registry().SetUp(ctx, name, stream, s.now().Unix()); err != nil {
		return err
	}
	s.logf("set up %s: stream %s of account %s", name, stream, a.ID)
	return nil
}

// madeSetUpWait is how long a recorded stream that does not exist yet is
// taken for another set-up still creating it.
const madeSetUpWait = 10 * time.Minute

// madeStream is the stream the reserved namespace rec is set up with, made
// if need be by agent, the key at addr: the one an earlier set-up recorded
// (Made) when it exists; else one whose id, known from the key, is
// recorded (compare-and-set) before it is created, so nothing is ever
// created that the registry does not name, and two set-ups at once settle
// on one stream (#56).
func (s *Server) madeStream(ctx context.Context, rec *org.Record, agent Agent, addr string) (store.StreamID, error) {
	name := rec.Name
	if !rec.Made.IsZero() {
		_, err := s.Ledger.Stream(ctx, rec.Made)
		switch {
		case err == nil:
			s.logf("set up %s: finishing with stream %s, made by an earlier attempt", name, rec.Made)
			return rec.Made, nil
		case !errors.Is(err, store.ErrNotFound):
			return store.StreamID{}, err
		case s.now().Sub(time.Unix(rec.MadeAt, 0)) < madeSetUpWait:
			return store.StreamID{}, fmt.Errorf("%w: try again in a few minutes", org.ErrMadeChanged)
		}
		// Recorded long ago and never created: that set-up went away.
	}
	stream := store.StreamIDFor(addr, "0github/"+name)
	if err := s.registry().Made(ctx, name, stream, rec.Made, s.now().Unix()); err != nil {
		return store.StreamID{}, err
	}
	got, err := agent.CreateStream(ctx, "0github/"+name)
	if err != nil {
		// Not made (0G refused, say): the record goes, so a retry need
		// not wait. Made after all (the answer was lost): it stays.
		if _, serr := s.Ledger.Stream(context.WithoutCancel(ctx), stream); errors.Is(serr, store.ErrNotFound) {
			s.registry().Made(context.WithoutCancel(ctx), name, store.StreamID{}, stream, s.now().Unix())
		}
		return store.StreamID{}, err
	}
	if got != stream {
		return store.StreamID{}, fmt.Errorf("set up %s: the store made stream %s, not the expected %s", name, got, stream)
	}
	return stream, nil
}

// accountOf is the first of the person's 0G accounts that match.
func (s *Server) accountOf(ctx context.Context, z *zgSession, match func(account.Account) bool) (*account.Account, error) {
	accts, err := s.Accounts.Accounts(ctx, z.Session)
	if err != nil {
		return nil, err
	}
	for _, a := range accts {
		if match(a) {
			if a.Status != "active" {
				return nil, fmt.Errorf("%w: 0G account %s is %s", repo.ErrForbidden, a.ID, a.Status)
			}
			if a.Role == "billing" {
				return nil, fmt.Errorf("%w: billing managers hold no storage keys", repo.ErrForbidden)
			}
			return &a, nil
		}
	}
	return nil, fmt.Errorf("%w: you are not a member of that 0G account", repo.ErrForbidden)
}

// namespaceRefused is why a username or an organization was refused, as a
// person reads it.
func namespaceRefused(err error) string {
	switch {
	case account.Status(err) != 0:
		return zgRefused(err)
	case errors.Is(err, org.ErrTaken):
		return userMessage(err) + " Choose another."
	}
	return userMessage(err)
}

// setUpRefused is why storage could not be set up, as a person reads it.
func setUpRefused(err error) string {
	if account.Status(err) != 0 {
		return zgRefused(err)
	}
	m := err.Error()
	if l := strings.ToLower(m); strings.Contains(l, "balance") || strings.Contains(l, "fund") || strings.Contains(l, "insufficient") {
		return "0G says the account needs funds: top it up (Account & billing)."
	}
	return m + "."
}

// resolveUser reads a person named in a form: a username, a 0G user id or
// a wallet address; "" if it names no one.
func (s *Server) resolveUser(ctx context.Context, v string) string {
	v = strings.TrimSpace(v)
	if id := repo.UserID(v); id != "" {
		return id
	}
	if !org.LookupName(v) {
		return ""
	}
	rec, err := s.registry().Lookup(ctx, v)
	if err != nil || rec.Kind != org.KindPersonal {
		return ""
	}
	return rec.Owner
}

// displayName is how a person shows: their username, else a short form of
// their id.
func (s *Server) displayName(ctx context.Context, id string) string {
	if repo.Addr(id) == "" {
		if name, err := s.registry().Personal(ctx, id); err == nil && name != "" {
			return name
		}
	}
	return shortAddr(id)
}

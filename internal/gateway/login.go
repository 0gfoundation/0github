package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
)

// Push keys (design §12.6). `0git login` makes a key on the person's
// machine and pairs it with their web sign-in, as device sign-ins do:
//
//	POST /v1/login           0git: the key's public half → a code, a link
//	GET  /-/login?code=      the person, signed in: what asks, which namespace
//	POST /-/login            approve (the gateway gets a key nonce) or deny
//	GET  /v1/login/{id}      0git polls: pending, denied, or the nonce to sign
//	POST /v1/login/{id}      0git: the key's signature; the gateway registers
//	                         the key with the person's session and links it
//
// The id is a secret only 0git knows; the code is what the person types or
// follows. Between approval and registration the gateway holds the person's
// 0G session for that one registration, at most LoginTTL. The key never
// leaves the machine.
//
//	GET  /-/keys             the person's push keys
//	POST /-/keys/revoke      revoke one: at 0G, and unlinked here

// LoginTTL is how long a login waits for approval and its key.
const LoginTTL = 10 * time.Minute

// LoginStart is what `0git login` sends first.
type LoginStart struct {
	PubKey    string `json:"pubkey"`              // uncompressed, hex
	Host      string `json:"host,omitempty"`      // the machine's name, shown to the person
	Namespace string `json:"namespace,omitempty"` // the one to offer first
}

// LoginStarted is the gateway's answer: send the person to URL, where they
// confirm Code; poll ID every Interval seconds.
type LoginStarted struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	URL       string `json:"url"`
	Interval  int    `json:"interval"`
	ExpiresIn int    `json:"expires_in"`
}

// LoginState is a login as 0git sees it. Approved, it names the
// namespace, and the account, principal and nonce the key signs
// (account.KeyMessage) to be registered.
type LoginState struct {
	State     string `json:"state"` // pending, approved or denied
	Namespace string `json:"namespace,omitempty"`
	Account   string `json:"account,omitempty"`
	Principal string `json:"principal,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
}

// LoginFinish is the key's signature over the registration message. A 4xx
// answer to it means the key is not registered (or was revoked again), so
// the client may delete it; any other failure leaves that unknown.
type LoginFinish struct {
	Signature string `json:"signature"`
}

// LoginDone is a registered, linked key.
type LoginDone struct {
	Namespace string `json:"namespace"`
	Address   string `json:"address"`
}

type pendingLogin struct {
	id, code, pubkey, address, host, hint string
	expires                               time.Time
	state                                 string
	// Set on approval.
	ns, account, principal, nonce, user, session string
}

type loginBook struct {
	mu     sync.Mutex
	byID   map[string]*pendingLogin
	byCode map[string]*pendingLogin
}

const maxLogins = 1000

// get finds a live login by id or code, dropping expired ones.
func (b *loginBook) get(now time.Time, id, code string) *pendingLogin {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep(now)
	if id != "" {
		return b.byID[id]
	}
	return b.byCode[normCode(code)]
}

func (b *loginBook) sweep(now time.Time) {
	for id, l := range b.byID {
		if now.After(l.expires) {
			delete(b.byID, id)
			delete(b.byCode, l.code)
		}
	}
}

func (b *loginBook) drop(l *pendingLogin) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.byID, l.id)
	delete(b.byCode, l.code)
}

// codeAlphabet has no vowels (no words) and nothing that reads as another.
const codeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

func newCode() string {
	var b [8]byte
	rand.Read(b[:])
	c := make([]byte, 0, 9)
	for i, x := range b {
		if i == 4 {
			c = append(c, '-')
		}
		c = append(c, codeAlphabet[int(x)%len(codeAlphabet)])
	}
	return string(c)
}

func normCode(c string) string {
	c = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(c))
	if len(c) != 8 {
		return ""
	}
	return c[:4] + "-" + c[4:]
}

func (s *Server) loginStart(w http.ResponseWriter, r *http.Request) {
	if s.Accounts == nil {
		s.reply(w, nil, fail(http.StatusNotImplemented, "this gateway has no 0G account service: link keys with `0git org link`"))
		return
	}
	if !s.loginLimit.allow(clientIP(r), s.now()) {
		s.reply(w, nil, fail(http.StatusTooManyRequests, "too many logins from here: wait a few minutes"))
		return
	}
	var in LoginStart
	if err := readJSON(r, &in); err != nil {
		s.reply(w, nil, err)
		return
	}
	pb, err := hex.DecodeString(strings.TrimPrefix(in.PubKey, "0x"))
	pub, perr := crypto.UnmarshalPubkey(pb)
	if err != nil || perr != nil {
		s.reply(w, nil, fail(http.StatusBadRequest, "pubkey: want an uncompressed secp256k1 public key in hex"))
		return
	}
	host := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, in.Host)
	if len(host) > 64 {
		host = host[:64]
	}
	now := s.now()
	l := &pendingLogin{id: randomID(), pubkey: hex.EncodeToString(pb), address: crypto.PubkeyToAddress(*pub).Hex(),
		host: host, hint: in.Namespace, expires: now.Add(LoginTTL), state: "pending"}
	b := &s.logins
	b.mu.Lock()
	b.sweep(now)
	if b.byID == nil {
		b.byID, b.byCode = map[string]*pendingLogin{}, map[string]*pendingLogin{}
	}
	if len(b.byID) >= maxLogins {
		b.mu.Unlock()
		s.reply(w, nil, fail(http.StatusServiceUnavailable, "too many logins waiting: try again in a few minutes"))
		return
	}
	for l.code == "" || b.byCode[l.code] != nil {
		l.code = newCode()
	}
	b.byID[l.id], b.byCode[l.code] = l, l
	b.mu.Unlock()
	scheme, h := s.origin(r)
	s.reply(w, LoginStarted{ID: l.id, Code: l.code, URL: scheme + "://" + h + "/-/login?code=" + url.QueryEscape(l.code),
		Interval: 2, ExpiresIn: int(LoginTTL / time.Second)}, nil)
}

func (s *Server) loginPoll(w http.ResponseWriter, r *http.Request) {
	l := s.logins.get(s.now(), r.PathValue("id"), "")
	if l == nil {
		s.reply(w, nil, fail(http.StatusNotFound, "no such login, or it expired: run 0git login again"))
		return
	}
	s.logins.mu.Lock()
	st := LoginState{State: l.state}
	if l.state == "approved" {
		st.Namespace, st.Account, st.Principal, st.Nonce = l.ns, l.account, l.principal, l.nonce
	}
	s.logins.mu.Unlock()
	s.reply(w, st, nil)
}

func (s *Server) loginFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := s.logins.get(s.now(), r.PathValue("id"), "")
	if l == nil {
		s.reply(w, nil, fail(http.StatusNotFound, "no such login, or it expired: run 0git login again"))
		return
	}
	var in LoginFinish
	if err := readJSON(r, &in); err != nil {
		s.reply(w, nil, err)
		return
	}
	s.logins.mu.Lock()
	approved := l.state == "approved"
	s.logins.mu.Unlock()
	if !approved {
		s.reply(w, nil, fail(http.StatusConflict, "the login is not approved"))
		return
	}
	msg := account.KeyMessage(l.account, l.principal, l.nonce)
	if got, err := repo.RecoverText(msg, in.Signature); err != nil || got != l.address {
		s.reply(w, nil, fail(http.StatusBadRequest, "the signature is not the login key's"))
		return
	}
	// One attempt: the nonce is single-use, and so is the held session.
	s.logins.drop(l)
	name := "0github push key"
	if l.host != "" {
		name += ": " + l.host
	}
	k, err := s.Accounts.RegisterKey(ctx, l.session, l.account, account.NewKey{Principal: l.principal, Name: name,
		Products: []string{"storage"}, Address: l.address, Nonce: l.nonce, Signature: in.Signature})
	if err != nil {
		s.logf("login: register %s for %s in %s: %v", l.address, l.user, l.ns, err)
		s.reply(w, nil, fail(statusFor(err), "0G refused the key: %s", zgRefused(err)))
		return
	}
	err = s.linkPushKey(ctx, l, k, name)
	if err != nil {
		s.logf("login: link %s for %s in %s: %v", l.address, l.user, l.ns, err)
		// A 4xx answer tells 0git the key is not registered, so it deletes
		// it: give one only once the registration is undone.
		if rerr := s.Accounts.RevokeKey(context.WithoutCancel(ctx), l.session, k.ID); rerr != nil {
			s.logf("login: revoke %s after a failed link: %v", l.address, rerr)
			s.reply(w, nil, fail(http.StatusBadGateway, "the key was registered at 0G, but linking it here and revoking it both failed: %v", err))
			return
		}
		if statusOf(err) >= 500 {
			err = fail(http.StatusConflict, "the key could not be linked (it was revoked again): %v", err)
		}
		s.reply(w, nil, err)
		return
	}
	s.logf("login: push key %s (%s) for %s in %s", l.address, l.host, l.user, l.ns)
	s.reply(w, LoginDone{Namespace: l.ns, Address: l.address}, nil)
}

func (s *Server) linkPushKey(ctx context.Context, l *pendingLogin, k *account.Key, name string) error {
	rec, err := s.registry().Lookup(ctx, l.ns)
	if err != nil {
		return err
	}
	return s.linkWithWraps(ctx, rec, l.user, org.Key{Address: l.address, PubKey: l.pubkey, Principal: l.principal,
		Linked: s.now().Unix(), ID: k.ID, Name: name})
}

func statusFor(err error) int {
	if st := account.Status(err); st >= 400 && st < 500 {
		return st
	}
	return http.StatusBadGateway
}

// --- the web side ---

type loginData struct {
	Code       string
	Host       string
	Address    string
	Namespaces []org.Record
	Selected   string
	Found      bool
	Missing    bool // a code was given, but no login waits for it
}

func (s *Server) uiLogin(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zgPage(w, r)
	if !ok {
		return
	}
	code := r.URL.Query().Get("code")
	d := loginData{Code: normCode(code)}
	l := s.logins.get(s.now(), "", code)
	if l != nil {
		s.logins.mu.Lock()
		if l.state != "pending" {
			l = nil
		}
		s.logins.mu.Unlock()
	}
	if l != nil {
		d.Found, d.Host, d.Address, d.Selected = true, l.host, l.address, l.hint
		ns, err := s.myNamespaces(r.Context(), z.UserID)
		if err != nil {
			s.uiError(w, err)
			return
		}
		d.Namespaces = ns
		if d.Selected == "" && len(ns) > 0 {
			d.Selected = ns[0].Name
		}
	} else {
		d.Missing = code != ""
	}
	s.render(w, r, http.StatusOK, "login.html", page{Title: "Log in 0git", Data: d})
}

// myNamespaces are the namespaces user belongs to: their own first.
func (s *Server) myNamespaces(ctx context.Context, user string) ([]org.Record, error) {
	mine, err := s.registry().UserOrgs(ctx, user)
	if err != nil {
		return nil, err
	}
	var out []org.Record
	for name := range mine {
		if rec, err := s.registry().Lookup(ctx, name); err == nil {
			out = append(out, *rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Kind == org.KindPersonal) != (b.Kind == org.KindPersonal) {
			return a.Kind == org.KindPersonal
		}
		return a.Name < b.Name
	})
	return out, nil
}

// uiLoginPost approves or denies a login: approved, for a namespace the
// person belongs to, the gateway gets a key nonce with their session, so
// 0git can sign the key's registration.
func (s *Server) uiLoginPost(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	code := r.PostFormValue("code")
	back := "/-/login?code=" + url.QueryEscape(code)
	l := s.logins.get(s.now(), "", code)
	if l == nil {
		flash(w, "err", "No login is waiting for that code: it may have expired. Run 0git login again.")
		http.Redirect(w, r, "/-/login", http.StatusSeeOther)
		return
	}
	if r.PostFormValue("action") != "approve" {
		s.logins.mu.Lock()
		if l.state == "pending" {
			l.state = "denied"
		}
		s.logins.mu.Unlock()
		flash(w, "ok", "Denied: that computer gets no key.")
		http.Redirect(w, r, "/-/keys", http.StatusSeeOther)
		return
	}
	ns := r.PostFormValue("ns")
	a, err := s.approveFor(ctx, z, ns)
	var nonce string
	if err == nil {
		nonce, err = s.Accounts.KeyNonce(ctx, z.Session)
	}
	if err == nil {
		s.logins.mu.Lock()
		if l.state != "pending" {
			err = errors.New("that login was already answered")
		} else {
			l.state, l.ns, l.account, l.principal, l.nonce, l.user, l.session = "approved", ns, a.ID, a.PrincipalID, nonce, z.UserID, z.Session
		}
		s.logins.mu.Unlock()
	}
	if err != nil {
		s.logf("login %s by %s for %s: %v", l.address, z.UserID, ns, err)
		flash(w, "err", setUpRefused(err))
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	flash(w, "ok", fmt.Sprintf("Approved: %s can now push to %s.", or(l.host, "that computer"), ns))
	http.Redirect(w, r, "/-/keys", http.StatusSeeOther)
}

// approveFor checks the person may have a push key for ns, setting up its
// storage first if it is theirs and only reserved, and returns the 0G
// account the key goes in, with their principal there.
func (s *Server) approveFor(ctx context.Context, z *zgSession, ns string) (*account.Account, error) {
	rec, err := s.registry().Lookup(ctx, ns)
	if err != nil {
		return nil, err
	}
	role, err := s.orgRole(ctx, rec, z.UserID)
	if err != nil {
		return nil, err
	}
	if role == "" {
		return nil, fmt.Errorf("%w: you are not a member of %s", repo.ErrForbidden, ns)
	}
	if rec.Pending() {
		if err := s.setUpStorage(ctx, z, ns); err != nil {
			return nil, err
		}
	}
	return s.accountOf(ctx, z, func(a account.Account) bool { return a.ID == rec.Account })
}

// --- keys ---

type keyView struct {
	org.Key
	Namespace string
}

func (s *Server) uiKeys(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zgPage(w, r)
	if !ok {
		return
	}
	keys, err := s.myKeys(r.Context(), z.UserID)
	if err != nil {
		s.uiError(w, err)
		return
	}
	s.render(w, r, http.StatusOK, "keys.html", page{Title: "Push keys", Data: keys})
}

// myKeys are user's linked storage keys, by namespace, newest first.
func (s *Server) myKeys(ctx context.Context, user string) ([]keyView, error) {
	ns, err := s.myNamespaces(ctx, user)
	if err != nil {
		return nil, err
	}
	var out []keyView
	for _, rec := range ns {
		members, err := org.Members(ctx, s.Streams, rec)
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			if m.User != user {
				continue
			}
			for _, k := range m.Keys {
				out = append(out, keyView{Key: k, Namespace: rec.Name})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Linked > out[j].Linked })
	return out, nil
}

// uiRevokeKey revokes one of the person's push keys at 0G, so it can no
// longer upload or spend, and unlinks it here, so it can no longer push or
// read private repositories.
func (s *Server) uiRevokeKey(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	ns, addr := r.PostFormValue("ns"), repo.Addr(r.PostFormValue("address"))
	err := s.revokeKey(ctx, z, ns, addr)
	if err != nil {
		s.logf("revoke %s in %s for %s: %v", addr, ns, z.UserID, err)
		flash(w, "err", "Not revoked: "+setUpRefused(err))
	} else {
		s.logf("revoke %s in %s for %s", addr, ns, z.UserID)
		flash(w, "ok", "Revoked "+shortAddr(addr)+": it can no longer push to "+ns+" or spend its account.")
	}
	http.Redirect(w, r, "/-/keys", http.StatusSeeOther)
}

func (s *Server) revokeKey(ctx context.Context, z *zgSession, ns, addr string) error {
	if addr == "" {
		return errors.New("no key named")
	}
	rec, err := s.registry().Lookup(ctx, ns)
	if err != nil {
		return err
	}
	keys, err := s.myKeys(ctx, z.UserID)
	if err != nil {
		return err
	}
	var k *org.Key
	for _, kv := range keys {
		if kv.Namespace == ns && kv.Address == addr {
			k = &kv.Key
		}
	}
	if k == nil {
		return fmt.Errorf("%w: %s is not a key of yours in %s", repo.ErrForbidden, addr, ns)
	}
	// 0G first: a key unlinked here but live at 0G could still spend.
	if k.ID != "" {
		if err := s.Accounts.RevokeKey(ctx, z.Session, k.ID); err != nil && account.Code(err) != "no_such_key" {
			return err
		}
	}
	_, err = s.registry().UnlinkKey(ctx, *rec, z.UserID, addr, nil)
	return err
}

// readJSON decodes a small unsigned JSON body.
func readJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSON+1))
	if err != nil {
		return err
	}
	if len(body) > maxJSON {
		return fail(http.StatusRequestEntityTooLarge, "body too large")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fail(http.StatusBadRequest, "%v", err)
	}
	return nil
}

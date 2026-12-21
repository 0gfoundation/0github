package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
)

// Sign-in with a 0G account, and the account's money (design §12).
//
// The person signs in to 0G's account service through the gateway: by
// email (the gateway has the service mail a code, and signs in with the
// code the person types), or by wallet (session.go). The 0G session it
// gets is sealed (AES-GCM under a key derived from SessionKey) into an
// HttpOnly cookie, never shown to the page, and used only for the person's
// own requests: their user, their accounts, a new org account, setting up
// a namespace's storage, an account's balance, a card top-up through 0G
// Pay.
//
// The 0G user is the 0github user (design §12.4): members and roles name
// the 0G user id, whichever way they signed in.

const (
	zgCookie    = "0gh_0g"
	topupCookie = "0gh_topup"
)

// zgSession is what the 0G cookie holds.
type zgSession struct {
	Session string `json:"s"`
	Expires int64  `json:"e"`
	UserID  string `json:"u"`
	Email   string `json:"a"`
}

func (s *Server) zgKey() []byte { return s.mac("0g session cookie") }

func (s *Server) setZG(w http.ResponseWriter, r *http.Request, z zgSession) error {
	b, _ := json.Marshal(z)
	sealed, err := seal.Value(s.zgKey(), zgCookie, b)
	if err != nil {
		return err
	}
	scheme, _ := s.origin(r)
	age := int(time.Until(time.Unix(z.Expires, 0)).Seconds())
	if age <= 0 || age > int(sessionTTL.Seconds()) {
		age = int(sessionTTL.Seconds())
	}
	http.SetCookie(w, &http.Cookie{Name: zgCookie, Value: base64.RawURLEncoding.EncodeToString(sealed), Path: "/",
		MaxAge: age, HttpOnly: true, Secure: scheme == "https", SameSite: http.SameSiteLaxMode})
	return nil
}

// zgSessionOf is the request's 0G session, nil if none (or expired), and
// the cookie's value.
func (s *Server) zgSessionOf(r *http.Request) (*zgSession, string) {
	if s.Accounts == nil {
		return nil, ""
	}
	c, err := r.Cookie(zgCookie)
	if err != nil {
		return nil, ""
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil, ""
	}
	plain, err := seal.OpenValue(s.zgKey(), zgCookie, b)
	if err != nil {
		return nil, ""
	}
	var z zgSession
	if json.Unmarshal(plain, &z) != nil || z.Session == "" || s.now().Unix() >= z.Expires || repo.UserID(z.UserID) != z.UserID {
		return nil, ""
	}
	return &z, c.Value
}

func clearCookie(w http.ResponseWriter, r *http.Request, s *Server, name string) {
	scheme, _ := s.origin(r)
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: scheme == "https"})
}

// formZG authenticates a UI form POST of a 0G-signed-in person. On failure
// it has answered.
func (s *Server) formZG(w http.ResponseWriter, r *http.Request) (*zgSession, bool) {
	if _, ok := s.formUser(w, r); !ok {
		return nil, false
	}
	z, _ := s.zgSessionOf(r)
	if z == nil {
		http.Error(w, "sign in with your 0G account first", http.StatusUnauthorized)
		return nil, false
	}
	return z, true
}

// zgRefused is what the person reads for an account service refusal.
func zgRefused(err error) string {
	switch account.Code(err) {
	case "bad_code":
		return "That code is wrong or expired: send a new code and try again."
	case "invalid_session", "invalid_credential":
		return "Your 0G sign-in expired: sign in again."
	case "login_disabled":
		return "That way of signing in is turned off at this 0G deployment."
	case "signin_refused":
		return "0G's account service refused the wallet's sign-in (it may not take sign-ins for this site yet): sign in by email instead."
	case "orgs_disabled":
		return "Organizations are turned off at this 0G deployment."
	case "rate_limited":
		return "Too many tries: wait a minute and try again."
	}
	if account.Status(err) != 0 {
		return err.Error()
	}
	return "The 0G account service could not be reached: try again shortly."
}

// ---- pages ----

type signinData struct {
	Email  string // set once a code was mailed
	Return string
}

// uiSignin offers both ways in: an email code through 0G's account
// service, or a wallet.
func (s *Server) uiSignin(w http.ResponseWriter, r *http.Request) {
	d := signinData{Email: r.URL.Query().Get("email"), Return: safeReturn(r.URL.Query().Get("return"))}
	s.render(w, r, http.StatusOK, "signin.html", page{Title: "Sign in", Data: d})
}

// safeReturn keeps a return path on this site.
func safeReturn(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n") {
		return ""
	}
	return p
}

func (s *Server) zgEmailStart(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin form refused", http.StatusForbidden)
		return
	}
	ret := safeReturn(r.PostFormValue("return"))
	// A resend comes from the code page, and a refusal goes back there
	// rather than to an empty email form.
	resend := r.PostFormValue("resend") != ""
	back := "/-/signin?return=" + url.QueryEscape(ret)
	addr, err := mail.ParseAddress(strings.TrimSpace(r.PostFormValue("email")))
	if err == nil && resend {
		back = "/-/signin?email=" + url.QueryEscape(addr.Address) + "&return=" + url.QueryEscape(ret)
	}
	if !s.mailLimit.allow(clientIP(r), s.now()) {
		flash(w, "err", "Too many codes asked for from here: wait a few minutes.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if err == nil {
		err = s.Accounts.EmailStart(r.Context(), addr.Address)
	}
	if err != nil {
		msg := "That is not an email address."
		if addr != nil {
			msg = zgRefused(err)
			s.logf("0G sign-in start: %v", err)
		}
		flash(w, "err", msg)
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if resend {
		flash(w, "ok", "We sent a new code to "+addr.Address+". Codes sent before it no longer work.")
	}
	http.Redirect(w, r, "/-/signin?email="+url.QueryEscape(addr.Address)+"&return="+url.QueryEscape(ret), http.StatusSeeOther)
}

func (s *Server) zgEmailVerify(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin form refused", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	email := strings.TrimSpace(r.PostFormValue("email"))
	ret := safeReturn(r.PostFormValue("return"))
	in, err := s.Accounts.EmailVerify(ctx, email, strings.TrimSpace(r.PostFormValue("code")))
	if err == nil {
		err = s.setZG(w, r, zgSession{Session: in.Session, Expires: in.ExpiresAt, UserID: in.UserID, Email: email})
	}
	if err != nil {
		s.logf("0G sign-in verify: %v", err)
		flash(w, "err", zgRefused(err))
		http.Redirect(w, r, "/-/signin?email="+url.QueryEscape(email)+"&return="+url.QueryEscape(ret), http.StatusSeeOther)
		return
	}
	s.logf("0G sign-in: user %s by email (new %v)", in.UserID, in.Created)
	http.Redirect(w, r, s.afterSignIn(ctx, w, in, ret), http.StatusSeeOther)
}

// zgWalletLogin hands a wallet's Sign-In with Ethereum to the account
// service, and answers where the page goes next.
func (s *Server) zgWalletLogin(w http.ResponseWriter, r *http.Request, addr string, req loginRequest) {
	ctx := r.Context()
	_, host := s.origin(r)
	lines := strings.SplitN(req.Message, "\n", 3)
	if addr == "" || len(lines) < 2 || lines[0] != host+" wants you to sign in with your Ethereum account:" || repo.Addr(lines[1]) != addr {
		s.reply(w, nil, fail(http.StatusBadRequest, "not a sign-in to this site for %s", or(addr, "an address")))
		return
	}
	in, err := s.Accounts.WalletVerify(ctx, req.Message, req.Signature)
	var me *account.Me
	if err == nil {
		me, err = s.Accounts.Me(ctx, in.Session)
	}
	if err == nil {
		email := ""
		if e := me.LoginsOf("email"); len(e) > 0 {
			email = e[0]
		}
		err = s.setZG(w, r, zgSession{Session: in.Session, Expires: in.ExpiresAt, UserID: in.UserID, Email: email})
	}
	if err != nil {
		s.logf("0G wallet sign-in %s: %v", addr, err)
		s.reply(w, nil, fail(http.StatusUnauthorized, "%s", zgRefused(err)))
		return
	}
	s.logf("0G sign-in: user %s by wallet %s (new %v)", in.UserID, addr, in.Created)
	s.reply(w, map[string]string{"next": s.afterSignIn(ctx, w, in, safeReturn(req.Return))}, nil)
}

// afterSignIn is where a person goes once signed in: to choose a username
// if they have none, else back where they were.
func (s *Server) afterSignIn(ctx context.Context, w http.ResponseWriter, in *account.SignIn, ret string) string {
	if in.Created {
		flash(w, "ok", "Welcome: your 0G account was created.")
	}
	if name, err := s.registry().Personal(ctx, in.UserID); err == nil && name == "" {
		return "/-/welcome?return=" + url.QueryEscape(ret)
	}
	if ret == "" {
		ret = "/"
	}
	return ret
}

// limiter allows each client n events per window; the zero limiter, 5 per
// 10 minutes.
type limiter struct {
	n      int
	window time.Duration
	mu     sync.Mutex
	seen   map[string][]time.Time
}

func (l *limiter) allow(client string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	if l.n == 0 {
		l.n, l.window = 5, 10*time.Minute
	}
	for c, ts := range l.seen {
		for len(ts) > 0 && now.Sub(ts[0]) > l.window {
			ts = ts[1:]
		}
		if len(ts) == 0 {
			delete(l.seen, c)
		} else {
			l.seen[c] = ts
		}
	}
	if len(l.seen[client]) >= l.n {
		return false
	}
	l.seen[client] = append(l.seen[client], now)
	return true
}

// refund takes back an event allow counted at at: the action it allowed
// did not happen.
func (l *limiter) refund(client string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := l.seen[client]
	for i := len(ts) - 1; i >= 0; i-- {
		if ts[i].Equal(at) {
			l.seen[client] = append(ts[:i:i], ts[i+1:]...)
			return
		}
	}
}

// clientIP is the browser's address: the proxy's last X-Forwarded-For hop
// when the request came from a loopback proxy (Caddy), else the peer.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			hops := strings.Split(xff, ",")
			return strings.TrimSpace(hops[len(hops)-1])
		}
	}
	return host
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// acctView is one of the person's 0G accounts on the account page.
type acctView struct {
	account.Account
	Org      string           // the 0github namespace it backs, "" if none
	Pending  bool             // the namespace's storage is not set up yet
	Balance  *account.Balance // owners and billing managers only
	BalErr   string
	TopupKey string // an idempotency key for this rendering's top-up form
}

type accountData struct {
	Me       *account.Me
	Email    string
	Wallets  []string // the 0G user's wallet logins
	Username string   // their personal namespace, "" if none yet
	Accounts []acctView
	Topup    *topupView // the last top-up this browser opened
}

type topupView struct {
	Account, ID string
	Micros      int64
	Paid        bool
	Err         string
}

// uiAccount shows the signed-in person's 0G accounts: which 0github
// organization each backs, its money, and a top-up form.
func (s *Server) uiAccount(w http.ResponseWriter, r *http.Request) {
	z, _ := s.zgSessionOf(r)
	if z == nil {
		http.Redirect(w, r, "/-/signin?return=/-/account", http.StatusSeeOther)
		return
	}
	ctx := r.Context()
	me, err := s.Accounts.Me(ctx, z.Session)
	var accts []account.Account
	if err == nil {
		accts, err = s.Accounts.Accounts(ctx, z.Session)
	}
	if err != nil {
		if c := account.Code(err); c == "invalid_session" || c == "invalid_credential" {
			clearCookie(w, r, s, zgCookie)
			flash(w, "err", zgRefused(err))
			http.Redirect(w, r, "/-/signin?return=/-/account", http.StatusSeeOther)
			return
		}
		s.uiError(w, err)
		return
	}
	d := accountData{Me: me, Email: z.Email}
	for _, w := range me.LoginsOf("wallet") {
		if a := repo.Addr(w); a != "" {
			d.Wallets = append(d.Wallets, a)
		}
	}
	if d.Username, err = s.registry().Personal(ctx, z.UserID); err != nil {
		s.uiError(w, err)
		return
	}
	for _, a := range accts {
		v := acctView{Account: a, TopupKey: account.NewIdempotencyKey()}
		if name, err := s.registry().ByAccount(ctx, a.ID); err == nil {
			v.Org = name
			if rec, err := s.registry().Lookup(ctx, name); err == nil {
				v.Pending = rec.Pending()
			}
		}
		if a.SeesMoney() {
			v.Balance, v.BalErr = s.storageBalance(ctx, z.Session, a.ID)
		}
		d.Accounts = append(d.Accounts, v)
	}
	d.Topup = s.lastTopup(ctx, r, z)
	s.render(w, r, http.StatusOK, "account.html", page{Title: "Your 0G accounts", Data: d})
}

// storageBalance is the account's storage balance; an account storage did
// not bill yet has none, shown as nothing spent. Another product's balance
// is never shown in its place (#59).
func (s *Server) storageBalance(ctx context.Context, session, acct string) (*account.Balance, string) {
	bs, err := s.Accounts.Balances(ctx, session, acct)
	if err != nil {
		return nil, zgRefused(err)
	}
	for _, b := range bs {
		if b.Product == "storage" {
			return &b, ""
		}
	}
	return &account.Balance{Product: "storage"}, ""
}

// lastTopup reads the top-up this browser opened last, if any: whether 0G
// Pay was paid for it yet.
func (s *Server) lastTopup(ctx context.Context, r *http.Request, z *zgSession) *topupView {
	c, err := r.Cookie(topupCookie)
	if err != nil {
		return nil
	}
	f := strings.Split(c.Value, "|")
	if len(f) != 3 {
		return nil
	}
	m, _ := strconv.ParseInt(f[2], 10, 64)
	t := &topupView{Account: f[0], ID: f[1], Micros: m}
	st, err := s.Accounts.TopupStatus(ctx, z.Session, t.Account, t.ID)
	if err != nil {
		t.Err = zgRefused(err)
	} else {
		t.Paid = st.Paid
		if st.Paid && st.CreditedMicros > 0 {
			t.Micros = st.CreditedMicros
		}
	}
	return t
}

type topupGo struct {
	URL    string
	Micros int64
	Return string
}

// zgTopup opens a card top-up through 0G Pay and sends the person to its
// checkout page. The redirect is a page with a link (and a script that
// follows it), since a form's redirect to another site is refused by the
// pages' form-action policy.
func (s *Server) zgTopup(w http.ResponseWriter, r *http.Request) {
	z, ok := s.formZG(w, r)
	if !ok {
		return
	}
	ret := safeReturn(r.PostFormValue("return"))
	if ret == "" {
		ret = "/-/account"
	}
	acct := r.PostFormValue("account")
	micros, err := parseUSD(r.PostFormValue("amount"))
	var t *account.Topup
	if err == nil {
		t, err = s.Accounts.StartTopup(r.Context(), z.Session, acct, micros, r.PostFormValue("idem"))
	}
	if err != nil {
		msg := err.Error()
		switch {
		case account.Status(err) == http.StatusNotFound:
			msg = "Card top-ups are not turned on at this 0G deployment yet (or the account is not yours)."
		case account.Status(err) != 0:
			msg = zgRefused(err)
		}
		s.logf("top-up %s: %v", acct, err)
		flash(w, "err", msg)
		http.Redirect(w, r, ret, http.StatusSeeOther)
		return
	}
	s.logf("top-up %s: %s opened, %d micro-USD", acct, t.ID, micros)
	scheme, _ := s.origin(r)
	http.SetCookie(w, &http.Cookie{Name: topupCookie, Value: acct + "|" + t.ID + "|" + strconv.FormatInt(micros, 10), Path: "/",
		MaxAge: 7 * 24 * 3600, HttpOnly: true, Secure: scheme == "https", SameSite: http.SameSiteLaxMode})
	s.render(w, r, http.StatusOK, "topup.html", page{Title: "Top up", Data: topupGo{URL: t.URL, Micros: micros, Return: ret}})
}

// parseUSD reads dollars ("25", "25.5", "$25.50") as micro-USD in whole
// cents.
func parseUSD(s string) (int64, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "$")
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not an amount in dollars", s)
	}
	cents := math.Round(f * 100)
	if math.Abs(f*100-cents) > 1e-6 {
		return 0, fmt.Errorf("a top-up is in whole cents")
	}
	m := int64(cents) * 10_000
	if m < account.MinTopup || m > account.MaxTopup {
		return 0, fmt.Errorf("a top-up is $0.50 to $10,000")
	}
	return m, nil
}

// usd formats micro-USD as dollars, to the cent (or finer, below a cent).
func usd(m int64) string {
	neg := m < 0
	if neg {
		m = -m
	}
	var s string
	if m != 0 && m < 10_000 {
		s = "$" + strconv.FormatFloat(float64(m)/1e6, 'f', 4, 64)
	} else {
		s = fmt.Sprintf("$%d.%02d", m/1e6, (m%1e6)/1e4)
	}
	if neg {
		return "−" + s
	}
	return s
}

// runway formats seconds of runway.
func runway(secs int64) string {
	d := time.Duration(secs) * time.Second
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return "under an hour"
	}
}

// orgBilling is an organization's money, on its page, for a 0G-signed-in
// owner or billing manager of its account.
type orgBilling struct {
	Role     string
	Balance  *account.Balance
	Err      string
	TopupKey string
}

func (s *Server) orgBilling(ctx context.Context, r *http.Request, rec org.Record) *orgBilling {
	z, _ := s.zgSessionOf(r)
	if z == nil {
		return nil
	}
	accts, err := s.Accounts.Accounts(ctx, z.Session)
	if err != nil {
		return nil
	}
	for _, a := range accts {
		if a.ID != rec.Account || !a.SeesMoney() {
			continue
		}
		b := &orgBilling{Role: a.Role, TopupKey: account.NewIdempotencyKey()}
		b.Balance, b.Err = s.storageBalance(ctx, z.Session, a.ID)
		return b
	}
	return nil
}

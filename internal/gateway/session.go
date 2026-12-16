package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0github/internal/repo"
)

// Wallet sign-in for the web UI: Sign-In with Ethereum (EIP-4361).
//
//  1. The page asks the wallet for its address and POSTs it to
//     /-/auth/challenge, which answers the exact message to sign. The
//     message names this gateway's domain and URI (wallets warn when a page
//     asks for another domain's sign-in) and carries a nonce.
//  2. The wallet signs it with personal_sign; the page POSTs the address,
//     nonce, message and signature to /-/auth/login.
//  3. With a 0G account service, the nonce is the service's and the
//     gateway hands the message and signature to it: the service checks
//     them and answers a 0G session, the person's 0G user (zg.go). Without
//     one, the nonce binds the address, the domain and the time of issue
//     under the gateway's key (no server state is kept until it is used);
//     the gateway checks the nonce (its MAC, its age, not used before) and
//     that the signature recovers to the address, and the wallet is the
//     person.
//  4. The session is an HttpOnly cookie, Secure over https. Forms carry a
//     CSRF token derived from it, and every UI POST must come from the
//     gateway's own origin.
//
// Sessions and nonces are MACed with SessionKey; gateways sharing one key
// share sessions. A nonce's single use is remembered per gateway instance.

const (
	sessionCookie = "0gh_session"
	flashCookie   = "0gh_flash"
	sessionTTL    = 24 * time.Hour
	nonceTTL      = 5 * time.Minute
)

type sessions struct {
	once sync.Once
	key  []byte
	mu   sync.Mutex
	used map[string]time.Time // nonce → its expiry
}

func (s *Server) sessionKey() []byte {
	s.sess.once.Do(func() {
		s.sess.key = s.SessionKey
		if len(s.sess.key) == 0 {
			s.sess.key = make([]byte, 32)
			rand.Read(s.sess.key)
		}
		s.sess.used = map[string]time.Time{}
	})
	return s.sess.key
}

func (s *Server) mac(parts ...string) []byte {
	m := hmac.New(sha256.New, s.sessionKey())
	for _, p := range parts {
		fmt.Fprintf(m, "%d:%s|", len(p), p)
	}
	return m.Sum(nil)
}

// origin is the scheme and host browsers reach the gateway at: PublicURL,
// or the request's host over http.
func (s *Server) origin(r *http.Request) (scheme, host string) {
	if s.PublicURL != "" {
		if u, err := url.Parse(s.PublicURL); err == nil && u.Host != "" {
			return u.Scheme, u.Host
		}
	}
	return "http", r.Host
}

func (s *Server) chainID() uint64 {
	if s.ChainID == 0 {
		return 16602 // the 0G testnet
	}
	return s.ChainID
}

// newNonce is 16 hex digits of randomness, the issue time (10 digits) and
// 16 hex digits of MAC over them, the address and the host: alphanumeric,
// as EIP-4361 requires.
func (s *Server) newNonce(addr, host string, now time.Time) string {
	var rb [8]byte
	rand.Read(rb[:])
	r := hex.EncodeToString(rb[:])
	issued := fmt.Sprintf("%010d", now.Unix())
	return r + issued + hex.EncodeToString(s.mac("nonce", r, issued, addr, host)[:8])
}

// checkNonce verifies a nonce for addr and host and returns when it was
// issued.
func (s *Server) checkNonce(nonce, addr, host string, now time.Time) (time.Time, error) {
	if len(nonce) != 42 {
		return time.Time{}, fmt.Errorf("malformed nonce")
	}
	r, issued, m := nonce[:16], nonce[16:26], nonce[26:]
	want := hex.EncodeToString(s.mac("nonce", r, issued, addr, host)[:8])
	if !hmac.Equal([]byte(m), []byte(want)) {
		return time.Time{}, fmt.Errorf("this sign-in request was not issued here for this address")
	}
	unix, err := strconv.ParseInt(issued, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("malformed nonce")
	}
	at := time.Unix(unix, 0)
	if now.Sub(at) > nonceTTL || at.After(now.Add(time.Minute)) {
		return time.Time{}, fmt.Errorf("sign-in request expired: try again")
	}
	return at, nil
}

// useNonce marks a nonce used; false if it was already.
func (s *Server) useNonce(nonce string, now time.Time) bool {
	s.sessionKey()
	s.sess.mu.Lock()
	defer s.sess.mu.Unlock()
	for n, exp := range s.sess.used {
		if now.After(exp) {
			delete(s.sess.used, n)
		}
	}
	if _, seen := s.sess.used[nonce]; seen {
		return false
	}
	s.sess.used[nonce] = now.Add(nonceTTL + time.Minute)
	return true
}

// SIWEMessage is the EIP-4361 message for a sign-in.
func SIWEMessage(scheme, host, addr string, chainID uint64, nonce string, issued time.Time) string {
	return fmt.Sprintf(`%s wants you to sign in with your Ethereum account:
%s

Sign in to 0github. This proves you control this address. It costs nothing and sends no transaction.

URI: %s://%s/
Version: 1
Chain ID: %d
Nonce: %s
Issued At: %s
Expiration Time: %s`, host, addr, scheme, host, chainID, nonce,
		issued.UTC().Format(time.RFC3339), issued.Add(nonceTTL).UTC().Format(time.RFC3339))
}

// sameOrigin refuses a state-changing request from another site: its
// Origin, when sent, must be ours, and a browser always sends one on POST.
func (s *Server) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return r.Header.Get("Sec-Fetch-Site") == "" || r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	scheme, host := s.origin(r)
	return o == scheme+"://"+host
}

type challengeRequest struct {
	Address string `json:"address"`
}

type challengeResponse struct {
	Message string `json:"message"`
	Nonce   string `json:"nonce"`
}

type loginRequest struct {
	Address   string `json:"address"`
	Nonce     string `json:"nonce"`
	Message   string `json:"message"`
	Signature string `json:"signature"`
	// Return is where the sign-in page was asked to go back to (a device
	// pairing, an invitation): kept as the email sign-in keeps it (#72).
	Return string `json:"return,omitempty"`
}

func (s *Server) readAuthJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !s.sameOrigin(r) || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		s.reply(w, nil, fail(http.StatusForbidden, "cross-origin or non-JSON sign-in request"))
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		s.reply(w, nil, fail(http.StatusBadRequest, "%v", err))
		return false
	}
	return true
}

func (s *Server) authChallenge(w http.ResponseWriter, r *http.Request) {
	var req challengeRequest
	if !s.readAuthJSON(w, r, &req) {
		return
	}
	addr := repo.Addr(req.Address)
	if addr == "" {
		s.reply(w, nil, fail(http.StatusBadRequest, "not an address"))
		return
	}
	scheme, host := s.origin(r)
	now := s.now()
	var nonce string
	if s.Accounts != nil {
		n, err := s.Accounts.WalletNonce(r.Context())
		if err != nil {
			s.logf("0G wallet nonce: %v", err)
			s.reply(w, nil, fail(http.StatusBadGateway, "%s", zgRefused(err)))
			return
		}
		nonce = n
	} else {
		nonce = s.newNonce(addr, host, now)
	}
	s.reply(w, challengeResponse{Message: SIWEMessage(scheme, host, addr, s.chainID(), nonce, time.Unix(now.Unix(), 0)), Nonce: nonce}, nil)
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !s.readAuthJSON(w, r, &req) {
		return
	}
	addr := repo.Addr(req.Address)
	if s.Accounts != nil {
		s.zgWalletLogin(w, r, addr, req)
		return
	}
	scheme, host := s.origin(r)
	now := s.now()
	issued, err := s.checkNonce(req.Nonce, addr, host, now)
	if err == nil {
		var got string
		got, err = repo.RecoverText(SIWEMessage(scheme, host, addr, s.chainID(), req.Nonce, issued), req.Signature)
		if err == nil && got != addr {
			err = fmt.Errorf("the signature is not %s's", addr)
		}
	}
	if err == nil && !s.useNonce(req.Nonce, now) {
		err = fmt.Errorf("this sign-in request was already used: try again")
	}
	if addr == "" || err != nil {
		if err == nil {
			err = fmt.Errorf("not an address")
		}
		s.reply(w, nil, fail(http.StatusUnauthorized, "%v", err))
		return
	}
	s.setSession(w, r, addr, now)
	s.logf("sign-in %s", addr)
	resp := map[string]string{"address": addr}
	if ret := safeReturn(req.Return); ret != "" {
		resp["next"] = ret
	}
	s.reply(w, resp, nil)
}

// authLogout ends the session (a 0G session itself ends at its expiry).
func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.formUser(w, r); !ok {
		return
	}
	clearCookie(w, r, s, sessionCookie)
	clearCookie(w, r, s, zgCookie)
	clearCookie(w, r, s, topupCookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// A session cookie is address|expiry|MAC, base64url.
func (s *Server) setSession(w http.ResponseWriter, r *http.Request, addr string, now time.Time) {
	exp := strconv.FormatInt(now.Add(sessionTTL).Unix(), 10)
	v := addr + "|" + exp + "|" + hex.EncodeToString(s.mac("session", addr, exp))
	scheme, _ := s.origin(r)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString([]byte(v)), Path: "/",
		MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, Secure: scheme == "https", SameSite: http.SameSiteStrictMode,
	})
}

// sessionUser is the signed-in person, "" if none (or a bad or expired
// cookie), and the cookie's value: with a 0G account service, their 0G
// user id; without one, their wallet address.
func (s *Server) sessionUser(r *http.Request) (string, string) {
	if s.Accounts != nil {
		z, c := s.zgSessionOf(r)
		if z == nil {
			return "", ""
		}
		return z.UserID, c
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", ""
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return "", ""
	}
	f := strings.Split(string(b), "|")
	if len(f) != 3 || !hmac.Equal([]byte(f[2]), []byte(hex.EncodeToString(s.mac("session", f[0], f[1])))) {
		return "", ""
	}
	exp, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || s.now().Unix() > exp || repo.Addr(f[0]) != f[0] {
		return "", ""
	}
	return f[0], c.Value
}

// csrfToken binds forms to the session they were rendered for.
func (s *Server) csrfToken(cookie string) string {
	if cookie == "" {
		return ""
	}
	return hex.EncodeToString(s.mac("csrf", cookie)[:16])
}

// formUser authenticates a UI form POST: the session, its CSRF token and the
// origin. On failure it has answered.
func (s *Server) formUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	return s.formUserMax(w, r, 64<<10)
}

// formUserMax is formUser for a form of up to limit bytes.
func (s *Server) formUserMax(w http.ResponseWriter, r *http.Request, limit int64) (string, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	user, cookie := s.sessionUser(r)
	switch {
	case !s.sameOrigin(r):
		http.Error(w, "cross-origin form refused", http.StatusForbidden)
	case user == "":
		http.Error(w, "sign in first", http.StatusUnauthorized)
	case !hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(s.csrfToken(cookie))):
		http.Error(w, "stale or forged form: reload the page and try again", http.StatusForbidden)
	default:
		return user, true
	}
	return "", false
}

// flash leaves a one-line message for the next page this browser renders.
func flash(w http.ResponseWriter, kind, msg string) {
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(kind + "|" + msg), Path: "/", MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

type flashMsg struct{ Kind, Text string }

func takeFlash(w http.ResponseWriter, r *http.Request) *flashMsg {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1})
	v, err := url.QueryUnescape(c.Value)
	if err != nil {
		return nil
	}
	kind, text, ok := strings.Cut(v, "|")
	if !ok || (kind != "ok" && kind != "err") {
		return nil
	}
	return &flashMsg{Kind: kind, Text: text}
}

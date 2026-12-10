package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/repo"
)

// browser is a cookie-keeping HTTP client against one gateway.
type browser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newBrowser(t *testing.T, base string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, base: base, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(method, path, ctype string, body io.Reader, hdr map[string]string) (int, string, http.Header) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.base+path, body)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out), resp.Header
}

func (b *browser) get(path string) (int, string) {
	code, body, _ := b.do(http.MethodGet, path, "", nil, nil)
	return code, body
}

func (b *browser) postJSON(path string, v any, hdr map[string]string) (int, string) {
	js, _ := json.Marshal(v)
	code, body, _ := b.do(http.MethodPost, path, "application/json", bytes.NewReader(js), hdr)
	return code, body
}

func (b *browser) form(path string, vals url.Values) (int, string, http.Header) {
	return b.do(http.MethodPost, path, "application/x-www-form-urlencoded", strings.NewReader(vals.Encode()), nil)
}

var csrfRE = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func (b *browser) csrf(path string) string {
	b.t.Helper()
	_, body := b.get(path)
	m := csrfRE.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("no CSRF token on %s", path)
	}
	return m[1]
}

// signIn runs the wallet flow with key, as the page's script does.
func (b *browser) signIn(key *ecdsa.PrivateKey) (int, string) {
	b.t.Helper()
	addr := strings.ToLower(addrOf(key)) // wallets answer lowercase
	code, body := b.postJSON("/-/auth/challenge", challengeRequest{Address: addr}, nil)
	if code != http.StatusOK {
		b.t.Fatalf("challenge: %d %s", code, body)
	}
	var c challengeResponse
	json.Unmarshal([]byte(body), &c)
	sig, _ := repo.SignText(key, c.Message)
	return b.postJSON("/-/auth/login", loginRequest{Address: addr, Nonce: c.Nonce, Message: c.Message, Signature: sig}, nil)
}

type webRig struct {
	*rig
	gw *Server
}

func newWebRig(t *testing.T) *webRig {
	r := newRig(t)
	return &webRig{rig: r, gw: r.gw}
}

func (w *webRig) acl(name string) *repo.ACL {
	w.t.Helper()
	t, err := w.gw.resolve(context.Background(), "alice", name)
	if err != nil {
		w.t.Fatal(err)
	}
	st, err := t.rp.Load(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return st.ACL
}

func TestSignInAndManage(t *testing.T) {
	w := newWebRig(t)
	alice := newBrowser(t, w.srv.URL)

	// The challenge is an EIP-4361 message naming this host and address.
	_, body := alice.postJSON("/-/auth/challenge", challengeRequest{Address: addrOf(w.aliceK)}, nil)
	host := strings.TrimPrefix(w.srv.URL, "http://")
	for _, want := range []string{host + ` wants you to sign in with your Ethereum account:\n` + addrOf(w.aliceK), "URI: http://" + host + "/", "Chain ID: 16602", "Nonce: ", "Expiration Time: "} {
		if !strings.Contains(body, want) {
			t.Fatalf("challenge lacks %q:\n%s", want, body)
		}
	}

	if code, body := alice.signIn(w.aliceK); code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", code, body)
	}
	if _, home := alice.get("/"); !strings.Contains(home, shortAddr(addrOf(w.aliceK))) || !strings.Contains(home, "Sign out") {
		t.Fatal("home page does not show the signed-in address")
	}

	// Create a repository from the browser.
	tok := alice.csrf("/-/new")
	code, _, hdr := alice.form("/-/new", url.Values{"csrf": {tok}, "org": {"alice"}, "name": {"web"}})
	if code != http.StatusSeeOther || hdr.Get("Location") != "/alice/web" {
		t.Fatalf("create: %d %v", code, hdr)
	}
	if _, page := alice.get("/alice/web"); !strings.Contains(page, "Created alice/web") || !strings.Contains(page, "This repository is empty") {
		t.Fatalf("after create:\n%s", page)
	}
	// The flash shows once.
	if _, page := alice.get("/alice/web"); strings.Contains(page, "Created alice/web") {
		t.Fatal("flash shown twice")
	}

	// Manage people and protected refs.
	tok = alice.csrf("/alice/web/-/settings")
	alice.form("/alice/web/-/settings/members", url.Values{"csrf": {tok}, "address": {addrOf(w.bobK)}, "role": {"writer"}})
	alice.form("/alice/web/-/settings/protect", url.Values{"csrf": {tok}, "ref": {"refs/heads/main"}, "on": {"1"}})
	_, page := alice.get("/alice/web/-/settings")
	for _, want := range []string{addrOf(w.bobK), "refs/heads/main", "is now protected", "Make admin"} {
		if !strings.Contains(page, want) {
			t.Fatalf("settings lack %q", want)
		}
	}
	if acl := w.acl("web"); acl.Role(addrOf(w.bobK)) != repo.RoleWriter || !acl.IsProtected("refs/heads/main") {
		t.Fatalf("ACL after web edits: %+v", acl)
	}

	// Bob, signed in as a writer, sees the page but cannot change it: the
	// repository's rules apply whatever the form says.
	bob := newBrowser(t, w.srv.URL)
	bob.signIn(w.bobK)
	_, page = bob.get("/alice/web/-/settings")
	if !strings.Contains(page, "You are writer here") || strings.Contains(page, "Unprotect") {
		t.Fatal("writer sees management controls")
	}
	btok := bob.csrf("/alice/web/-/settings")
	bob.form("/alice/web/-/settings/members", url.Values{"csrf": {btok}, "address": {addrOf(w.bobK)}, "role": {"admin"}})
	if _, page = bob.get("/alice/web/-/settings"); !strings.Contains(page, "Permission denied") {
		t.Fatal("no refusal shown")
	}
	if w.acl("web").Role(addrOf(w.bobK)) != repo.RoleWriter {
		t.Fatal("bob promoted himself")
	}

	// Sign out ends the session.
	alice.form("/-/auth/logout", url.Values{"csrf": {tok}})
	if _, home := alice.get("/"); !strings.Contains(home, "Sign in with wallet") {
		t.Fatal("still signed in after sign-out")
	}
}

func TestSignInRefusals(t *testing.T) {
	w := newWebRig(t)
	b := newBrowser(t, w.srv.URL)
	now := time.Now()
	w.gw.Now = func() time.Time { return now }

	challenge := func(addr string) challengeResponse {
		_, body := b.postJSON("/-/auth/challenge", challengeRequest{Address: addr}, nil)
		var c challengeResponse
		json.Unmarshal([]byte(body), &c)
		return c
	}
	login := func(addr, nonce string, key *ecdsa.PrivateKey, msg string) int {
		sig, _ := repo.SignText(key, msg)
		code, _ := b.postJSON("/-/auth/login", loginRequest{Address: addr, Nonce: nonce, Signature: sig}, nil)
		return code
	}
	a := addrOf(w.aliceK)

	// Signed by another key.
	c := challenge(a)
	if code := login(a, c.Nonce, w.bobK, c.Message); code != http.StatusUnauthorized {
		t.Fatalf("other key: %d", code)
	}
	// A nonce issued for another address.
	cb := challenge(addrOf(w.bobK))
	if code := login(a, cb.Nonce, w.aliceK, strings.Replace(cb.Message, addrOf(w.bobK), a, 1)); code != http.StatusUnauthorized {
		t.Fatalf("borrowed nonce: %d", code)
	}
	// A signature over a different message (another domain, say).
	c = challenge(a)
	if code := login(a, c.Nonce, w.aliceK, strings.Replace(c.Message, "127.0.0.1", "evil.example", 1)); code != http.StatusUnauthorized {
		t.Fatalf("other domain's message: %d", code)
	}
	// Valid once, then refused.
	c = challenge(a)
	if code := login(a, c.Nonce, w.aliceK, c.Message); code != http.StatusOK {
		t.Fatalf("valid sign-in: %d", code)
	}
	if code := login(a, c.Nonce, w.aliceK, c.Message); code != http.StatusUnauthorized {
		t.Fatalf("replayed sign-in: %d", code)
	}
	// Expired.
	c = challenge(a)
	now = now.Add(nonceTTL + time.Second)
	if code := login(a, c.Nonce, w.aliceK, c.Message); code != http.StatusUnauthorized {
		t.Fatalf("expired sign-in: %d", code)
	}
	// Cross-origin sign-in, and a non-JSON one (a cross-site form).
	if code, _ := b.postJSON("/-/auth/challenge", challengeRequest{Address: a}, map[string]string{"Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin challenge: %d", code)
	}
	if code, _, _ := b.form("/-/auth/login", url.Values{"address": {a}}); code != http.StatusForbidden {
		t.Fatalf("form-encoded login: %d", code)
	}
}

func TestFormsNeedSessionCSRFAndOrigin(t *testing.T) {
	w := newWebRig(t)
	b := newBrowser(t, w.srv.URL)
	vals := url.Values{"org": {"alice"}, "name": {"x"}}
	if code, _, _ := b.form("/-/new", vals); code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", code)
	}
	b.signIn(w.aliceK)
	if code, _, _ := b.form("/-/new", vals); code != http.StatusForbidden {
		t.Fatalf("no CSRF token: %d", code)
	}
	vals.Set("csrf", b.csrf("/-/new"))
	code, _, _ := b.do(http.MethodPost, "/-/new", "application/x-www-form-urlencoded", strings.NewReader(vals.Encode()), map[string]string{"Origin": "https://evil.example"})
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin form: %d", code)
	}
	// A token from another session does not carry over.
	other := newBrowser(t, w.srv.URL)
	other.signIn(w.bobK)
	if code, _, _ := other.form("/-/new", vals); code != http.StatusForbidden {
		t.Fatalf("another session's token: %d", code)
	}
	// A tampered cookie is no session.
	u, _ := url.Parse(w.srv.URL)
	cs := b.c.Jar.Cookies(u)
	for _, c := range cs {
		if c.Name == sessionCookie {
			c.Value = strings.Replace(c.Value, c.Value[:4], "AAAA", 1)
		}
	}
	b.c.Jar.SetCookies(u, cs)
	if _, home := b.get("/"); !strings.Contains(home, "Sign in with wallet") {
		t.Fatal("tampered cookie accepted")
	}
	// The cookie is HttpOnly and SameSite=Strict.
	fresh := newBrowser(t, w.srv.URL)
	addr := strings.ToLower(addrOf(w.aliceK))
	_, body := fresh.postJSON("/-/auth/challenge", challengeRequest{Address: addr}, nil)
	var c challengeResponse
	json.Unmarshal([]byte(body), &c)
	sig, _ := repo.SignText(w.aliceK, c.Message)
	js, _ := json.Marshal(loginRequest{Address: addr, Nonce: c.Nonce, Signature: sig})
	_, _, hdr := fresh.do(http.MethodPost, "/-/auth/login", "application/json", bytes.NewReader(js), nil)
	sc := hdr.Get("Set-Cookie")
	if !strings.Contains(sc, "HttpOnly") || !strings.Contains(sc, "SameSite=Strict") {
		t.Fatalf("session cookie flags: %s", sc)
	}
	_ = crypto.S256
}

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/repo"
)

// A push key from 0git login: approved on the web for a namespace,
// registered in its 0G account, linked to the person; it pushes; revoked
// from the Keys page, it is revoked at 0G and pushes no more.
func TestLoginPushRevoke(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	cid := z.f.User("carol@example.com")
	if code, loc := choose(t, carol, "carol"); code != http.StatusSeeOther || loc != "/carol" {
		t.Fatalf("choose: %d %s", code, loc)
	}

	// Unknown logins.
	if code, _ := carol.get("/v1/login/0123"); code != http.StatusNotFound {
		t.Fatalf("unknown login: %d", code)
	}
	if _, body := carol.get("/-/login?code=BBBB-BBBB"); !strings.Contains(body, "No login is waiting") {
		t.Fatalf("unknown code:\n%s", body)
	}

	key, _ := crypto.GenerateKey()
	addr := addrOf(key)
	codes := make(chan string, 1)
	type result struct {
		done *LoginDone
		err  error
	}
	res := make(chan result, 1)
	go func() {
		d, err := Login(ctx, z.srv.URL, key, "laptop", "", func(st LoginStarted) { codes <- st.Code })
		res <- result{d, err}
	}()
	code := <-codes
	_, body := carol.get("/-/login?code=" + strings.ToLower(code))
	if !strings.Contains(body, "laptop") || !strings.Contains(body, code) || !strings.Contains(body, `<option value="carol" selected`) {
		t.Fatalf("approval page:\n%s", body)
	}
	// Someone else's namespace is refused.
	csrf := carol.csrf("/")
	if st, _, h := carol.form("/-/login", url.Values{"csrf": {csrf}, "code": {code}, "ns": {"nobody"}, "action": {"approve"}}); st != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/-/login") {
		t.Fatalf("approve for another namespace: %d %s", st, h.Get("Location"))
	}
	if st, _, h := carol.form("/-/login", url.Values{"csrf": {csrf}, "code": {code}, "ns": {"carol"}, "action": {"approve"}}); st != http.StatusSeeOther || h.Get("Location") != "/-/keys" {
		t.Fatalf("approve: %d %s", st, h.Get("Location"))
	}
	r := <-res
	if r.err != nil || r.done.Namespace != "carol" || r.done.Address != addr {
		t.Fatalf("login: %+v %v", r.done, r.err)
	}
	if ko, err := z.gw.registry().KeyOwner(ctx, addr); err != nil || ko == nil || ko.User != cid || ko.Org != "carol" {
		t.Fatalf("key owner: %+v %v", ko, err)
	}
	if revoked, ok := z.f.Keys()[strings.ToLower(addr)]; !ok || revoked {
		t.Fatalf("key at 0G: %v", z.f.Keys())
	}
	// The login is used up.
	if code, _ := carol.get("/-/login?code=" + code); code != http.StatusOK {
		t.Fatalf("used login page: %d", code)
	}

	// It pushes.
	if err := z.gw.doCreateRepo(ctx, caller{Signer: cid, User: cid}, "carol", "app", "public"); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(z.srv.URL, key, "carol/app", z.s.As(key))
	if err != nil {
		t.Fatal(err)
	}
	c1 := z.commit("f", "1\n")
	if got := z.push(c, z.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("push: %s", got)
	}

	// The Keys page lists it; revoking it there revokes it at 0G and
	// unlinks it.
	if _, body := carol.get("/-/keys"); !strings.Contains(body, addr) || !strings.Contains(body, "0github push key: laptop") {
		t.Fatalf("keys page:\n%s", body)
	}
	if st, _, h := carol.form("/-/keys/revoke", url.Values{"csrf": {carol.csrf("/-/keys")}, "ns": {"carol"}, "address": {addr}}); st != http.StatusSeeOther || h.Get("Location") != "/-/keys" {
		t.Fatalf("revoke: %d", st)
	}
	if fl := flashOf(t, carol, "/-/keys"); !strings.Contains(fl, "Revoked") {
		t.Fatalf("revoke flash: %s", fl)
	}
	if !z.f.Keys()[strings.ToLower(addr)] {
		t.Fatalf("not revoked at 0G")
	}
	if ko, _ := z.gw.registry().KeyOwner(ctx, addr); ko != nil {
		t.Fatalf("still linked: %+v", ko)
	}
	c2 := z.commit("f", "2\n")
	wantRefused(t, z.push(c, z.pack([]string{c2}, []string{c1}), repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}), "permission denied")
}

// A denied login gets no key.
func TestLoginDenied(t *testing.T) {
	z := newZGRig(t)
	dave := newBrowser(t, z.srv.URL)
	zgSignIn(t, dave, z.f, "dave@example.com")
	choose(t, dave, "dave")
	key, _ := crypto.GenerateKey()
	codes := make(chan string, 1)
	errs := make(chan error, 1)
	go func() {
		_, err := Login(context.Background(), z.srv.URL, key, "", "", func(st LoginStarted) { codes <- st.Code })
		errs <- err
	}()
	code := <-codes
	dave.form("/-/login", url.Values{"csrf": {dave.csrf("/")}, "code": {code}, "action": {"deny"}})
	if err := <-errs; err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied login: %v", err)
	}
	if len(z.f.Keys()) != 1 { // the one-time set-up key only
		t.Fatalf("keys: %v", z.f.Keys())
	}
}

// A login whose last answer is lost, or is a proxy's error, may have
// registered the key: Login says the outcome is unknown, so the key is
// kept. A refusal from the gateway is not unknown.
func TestLoginOutcomeUnknown(t *testing.T) {
	for _, tc := range []struct {
		finish  func(w http.ResponseWriter)
		unknown bool
	}{
		{func(w http.ResponseWriter) { // the connection drops
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
		}, true},
		{func(w http.ResponseWriter) { http.Error(w, "bad gateway", http.StatusBadGateway) }, true},
		{func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"the login is not approved"}`))
		}, false},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/login", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(LoginStarted{ID: "l1", Code: "AAAA-BBBB", ExpiresIn: 60, Interval: 1})
		})
		mux.HandleFunc("GET /v1/login/l1", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(LoginState{State: "approved", Namespace: "alice", Account: "acct", Principal: "p", Nonce: "n"})
		})
		mux.HandleFunc("POST /v1/login/l1", func(w http.ResponseWriter, r *http.Request) { tc.finish(w) })
		srv := httptest.NewServer(mux)
		k, _ := crypto.GenerateKey()
		_, err := Login(context.Background(), srv.URL, k, "host", "", func(LoginStarted) {})
		srv.Close()
		var u *LoginUnknown
		if err == nil || errors.As(err, &u) != tc.unknown || (tc.unknown && u.Namespace != "alice") {
			t.Fatalf("want unknown %v, got %v", tc.unknown, err)
		}
	}
}

// A key registered at 0G that the gateway could neither link nor revoke is
// not reported as refused (a 4xx), or 0git would delete it; once revoked,
// it is.
func TestLoginLinkFails(t *testing.T) {
	for _, revokeFails := range []bool{true, false} {
		z := newZGRig(t)
		carol := newBrowser(t, z.srv.URL)
		zgSignIn(t, carol, z.f, "carol@example.com")
		choose(t, carol, "carol")
		key, _ := crypto.GenerateKey()
		codes := make(chan string, 1)
		errs := make(chan error, 1)
		go func() {
			_, err := Login(context.Background(), z.srv.URL, key, "laptop", "", func(st LoginStarted) { codes <- st.Code })
			errs <- err
		}()
		code := <-codes
		z.f.RevokeFails = revokeFails
		z.gw.Streams = failingUpdates{z.s} // linking fails
		carol.form("/-/login", url.Values{"csrf": {carol.csrf("/")}, "code": {code}, "ns": {"carol"}, "action": {"approve"}})
		err := <-errs
		z.gw.Streams = z.s
		var u *LoginUnknown
		if err == nil || errors.As(err, &u) != revokeFails {
			t.Fatalf("revoke fails %v: %v", revokeFails, err)
		}
		if revoked := z.f.Keys()[strings.ToLower(addrOf(key))]; revoked == revokeFails {
			t.Fatalf("revoke fails %v: revoked at 0G %v", revokeFails, revoked)
		}
	}
}

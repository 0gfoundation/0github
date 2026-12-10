package gateway

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/account/accounttest"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// zgRig is a gateway with a 0G account service, whose keys the local
// store's layout learns of, as 0G's does; and which can make streams with
// them.
type zgRig struct {
	*rig
	f       *accounttest.Fake
	noSetUp atomic.Bool // the layout does not learn of new keys: set-ups fail
}

func newZGRig(t *testing.T) *zgRig {
	z := &zgRig{rig: newRig(t), f: accounttest.New()}
	t.Cleanup(z.f.Close)
	z.f.OnKey = func(addr, acct, principal string) {
		if !z.noSetUp.Load() {
			z.s.RegisterKey(addr, acct, principal)
		}
	}
	z.gw.Accounts = &account.Client{Base: z.f.URL}
	z.gw.As = func(k *ecdsa.PrivateKey) (Agent, error) {
		return struct {
			store.Blobs
			store.Admin
		}{z.s, z.s.As(k)}, nil
	}
	return z
}

// choose submits the username form.
func choose(t *testing.T, b *browser, name string) (int, string) {
	t.Helper()
	code, _, h := b.form("/-/welcome", url.Values{"csrf": {b.csrf("/")}, "name": {name}})
	return code, h.Get("Location")
}

func flashOf(t *testing.T, b *browser, path string) string {
	t.Helper()
	_, body := b.get(path)
	i := strings.Index(body, `<div class="flash`)
	if i < 0 {
		return ""
	}
	return body[i : i+strings.Index(body[i:], "</div>")]
}

func TestNamespaces(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	reg := z.gw.registry()
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol.smith@example.com")
	cid := z.f.User("carol.smith@example.com")

	// The welcome page suggests a username from the email.
	if _, body := carol.get("/-/welcome"); !strings.Contains(body, `value="carol.smith"`) {
		t.Fatalf("no suggestion:\n%s", body)
	}
	for _, bad := range []string{"v1", "-x", "a/b"} {
		if code, loc := choose(t, carol, bad); code != http.StatusSeeOther || !strings.HasPrefix(loc, "/-/welcome") {
			t.Fatalf("username %q: %d %s", bad, code, loc)
		}
	}

	// Choosing one reserves the personal namespace, backed by carol's
	// personal 0G account, and sets up its storage: a stream that account
	// owns, carol's principal created, and the gateway writes; the
	// one-time key is revoked.
	if code, loc := choose(t, carol, "carol"); code != http.StatusSeeOther || loc != "/carol" {
		t.Fatalf("choose: %d %s", code, loc)
	}
	if fl := flashOf(t, carol, "/carol"); !strings.Contains(fl, "All set") || strings.Contains(fl, "not set up") {
		t.Fatalf("flash: %s", fl)
	}
	rec, err := reg.Lookup(ctx, "carol")
	if err != nil || rec.Pending() || rec.Kind != org.KindPersonal || rec.Account != z.f.Personal(cid) || rec.Owner != cid {
		t.Fatalf("carol: %+v %v", rec, err)
	}
	info, err := z.s.Stream(ctx, rec.Stream)
	if err != nil || info.Owner != rec.Account || info.Creator != accounttest.Principal(rec.Account, cid) || !slices.Contains(info.Writers, "gw") {
		t.Fatalf("stream: %+v %v", info, err)
	}
	for addr, revoked := range z.f.Keys() {
		if !revoked {
			t.Fatalf("one-time key %s not revoked", addr)
		}
	}
	if name, _ := reg.Personal(ctx, cid); name != "carol" {
		t.Fatalf("personal: %q", name)
	}
	if _, body := carol.get("/"); !strings.Contains(body, `href="/carol"`) || strings.Contains(body, `href="/-/welcome"`) {
		t.Fatal("the header does not show carol's username")
	}
	if code, _ := carol.get("/-/welcome"); code != http.StatusSeeOther {
		t.Fatal("a second username is offered")
	}

	// Names are one set: another user cannot take carol, nor an org's.
	dave := newBrowser(t, z.srv.URL)
	zgSignIn(t, dave, z.f, "dave@example.com")
	if _, loc := choose(t, dave, "carol"); !strings.HasPrefix(loc, "/-/welcome") {
		t.Fatalf("a taken username: %s", loc)
	}
	if fl := flashOf(t, dave, "/-/welcome"); !strings.Contains(fl, "taken") {
		t.Fatalf("flash: %s", fl)
	}
	if _, loc := choose(t, dave, "alice"); !strings.HasPrefix(loc, "/-/welcome") {
		t.Fatal("an org's name taken as a username")
	}
	choose(t, dave, "dave")

	// A new organization makes a 0G org account carol owns, and its
	// namespace, set up.
	if _, body := carol.get("/-/orgs/new"); !strings.Contains(body, "its own balance") {
		t.Fatalf("new org form:\n%s", body)
	}
	newOrg := func(b *browser, name string) string {
		_, body := b.get("/-/orgs/new")
		idem := idemRE.FindStringSubmatch(body)[1]
		_, _, h := b.form("/-/orgs/new", url.Values{"csrf": {b.csrf("/")}, "name": {name}, "idem": {idem}})
		return h.Get("Location")
	}
	if loc := newOrg(carol, "acme"); loc != "/acme" {
		t.Fatalf("new org: %s", loc)
	}
	acme, err := reg.Lookup(ctx, "acme")
	if err != nil || acme.Pending() || acme.Kind != org.KindOrg || acme.Account == z.f.Personal(cid) {
		t.Fatalf("acme: %+v %v", acme, err)
	}
	if _, body := carol.get("/acme"); !strings.Contains(body, "carol") || !strings.Contains(body, "(you)") || !strings.Contains(body, "Top up by card") {
		t.Fatalf("acme's page:\n%s", body)
	}
	if loc := newOrg(carol, "dave"); loc != "/-/orgs/new" {
		t.Fatal("an org took a username")
	}

	// Repositories in either namespace, from the web.
	if _, body := carol.get("/-/new"); !strings.Contains(body, `<option value="carol">carol (you)`) || !strings.Contains(body, `<option value="acme">`) {
		t.Fatalf("new repository form:\n%s", body)
	}
	newRepo := func(b *browser, ns, name, vis string) string {
		_, _, h := b.form("/-/new", url.Values{"csrf": {b.csrf("/")}, "org": {ns}, "name": {name}, "visibility": {vis}})
		return h.Get("Location")
	}
	if loc := newRepo(carol, "carol", "notes", "private"); loc != "/carol/notes" {
		t.Fatalf("new repo: %s", loc)
	}
	if loc := newRepo(carol, "acme", "site", "public"); loc != "/acme/site" {
		t.Fatalf("new repo: %s", loc)
	}
	if code, _ := carol.get("/carol/notes"); code != http.StatusOK {
		t.Fatalf("carol/notes: %d", code)
	}
	if code, _ := dave.get("/carol/notes"); code != http.StatusNotFound {
		t.Fatal("dave sees carol's private repository")
	}

	// Members by username: carol adds dave to acme.
	if _, _, h := carol.form("/acme/-/members", url.Values{"csrf": {carol.csrf("/acme")}, "address": {"dave"}, "role": {"member"}}); h.Get("Location") != "/acme" {
		t.Fatal("add member")
	}
	if fl := flashOf(t, carol, "/acme"); !strings.Contains(fl, "dave is now member") {
		t.Fatalf("flash: %s", fl)
	}
	if _, body := dave.get("/-/new"); !strings.Contains(body, `<option value="acme">`) {
		t.Fatal("dave cannot create in acme")
	}

	// When 0G refuses the set-up, the name stays reserved; its page says
	// so and offers to set it up; the first repository sets it up.
	z.noSetUp.Store(true)
	if loc := newOrg(carol, "beta"); loc != "/beta" {
		t.Fatalf("new org: %s", loc)
	}
	_, body := carol.get("/beta")
	if !strings.Contains(body, "Finish setting up") || !strings.Contains(body, `action="/beta/-/setup"`) {
		t.Fatalf("beta's page:\n%s", body)
	}
	if beta, _ := reg.Lookup(ctx, "beta"); !beta.Pending() {
		t.Fatal("beta set up")
	}
	if loc := newRepo(carol, "beta", "x", "public"); loc != "/-/new" {
		t.Fatalf("a repository in a namespace 0G will not set up: %s", loc)
	}
	if _, body := dave.get("/beta"); strings.Contains(body, "Set up storage") {
		t.Fatal("a non-owner is offered to set up")
	}
	if code, _, _ := dave.form("/beta/-/setup", url.Values{"csrf": {dave.csrf("/")}}); code != http.StatusSeeOther {
		t.Fatal("dave's set-up")
	}
	if beta, _ := reg.Lookup(ctx, "beta"); !beta.Pending() {
		t.Fatal("dave set beta up")
	}
	z.noSetUp.Store(false)
	if loc := newRepo(carol, "beta", "x", "public"); loc != "/beta/x" {
		t.Fatalf("the first repository: %s", loc)
	}
	if beta, _ := reg.Lookup(ctx, "beta"); beta.Pending() {
		t.Fatal("beta not set up")
	}
	for addr, revoked := range z.f.Keys() {
		if !revoked {
			t.Fatalf("one-time key %s not revoked", addr)
		}
	}

	// Elsewhere (the API), a reserved namespace takes no repository yet.
	z.noSetUp.Store(true)
	newOrg(carol, "gamma")
	if err := z.gw.doCreateRepo(ctx, caller{Signer: cid, User: cid}, "gamma", "x", "public"); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "not set up") {
		t.Fatalf("create in a reserved namespace: %v", err)
	}
}

func TestZGWalletSignIn(t *testing.T) {
	z := newZGRig(t)
	u, _ := url.Parse(z.srv.URL)
	z.f.WalletHost = u.Host
	k, _ := crypto.GenerateKey()
	b := newBrowser(t, z.srv.URL)

	// A message naming another site is refused before 0G sees it.
	code, body := b.postJSON("/-/auth/challenge", challengeRequest{Address: addrOf(k)}, nil)
	var c challengeResponse
	if code != http.StatusOK || json.Unmarshal([]byte(body), &c) != nil {
		t.Fatalf("challenge: %d %s", code, body)
	}
	other := strings.Replace(c.Message, u.Host+" wants", "evil.example wants", 1)
	sig, _ := repo.SignText(k, other)
	if code, _ := b.postJSON("/-/auth/login", loginRequest{Address: addrOf(k), Nonce: c.Nonce, Message: other, Signature: sig}, nil); code != http.StatusBadRequest {
		t.Fatalf("another site's sign-in: %d", code)
	}

	// The wallet signs in to its 0G user, new here, so it is asked for a
	// username; its address is not its 0github identity.
	code, body = b.signIn(k)
	if code != http.StatusOK || !strings.Contains(body, `"next":"/-/welcome?return="`) {
		t.Fatalf("wallet sign-in: %d %s", code, body)
	}
	user, _ := z.gw.sessionUser(&http.Request{Header: http.Header{"Cookie": {cookieHeader(b, z.srv.URL)}}})
	if repo.UserID(user) != user || repo.Addr(user) != "" {
		t.Fatalf("signed in as %q", user)
	}
	if _, body := b.get("/-/account"); !strings.Contains(body, shortAddr(addrOf(k))) || !strings.Contains(body, "Add an email") {
		t.Fatalf("account page:\n%s", body)
	}

	// The same wallet again is the same 0G user.
	b2 := newBrowser(t, z.srv.URL)
	b2.signIn(k)
	user2, _ := z.gw.sessionUser(&http.Request{Header: http.Header{"Cookie": {cookieHeader(b2, z.srv.URL)}}})
	if user2 != user {
		t.Fatalf("the wallet is %s, then %s", user, user2)
	}

	// 0G refuses a sign-in for this site: the person reads why.
	z.f.WalletHost = "elsewhere.example"
	b3 := newBrowser(t, z.srv.URL)
	if code, body := b3.signIn(k); code != http.StatusUnauthorized || !strings.Contains(body, "sign in by email") {
		t.Fatalf("refused: %d %s", code, body)
	}
}

func cookieHeader(b *browser, base string) string {
	var parts []string
	for _, c := range b.c.Jar.Cookies(mustURL(base)) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

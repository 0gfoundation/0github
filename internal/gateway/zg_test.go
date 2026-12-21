package gateway

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/account/accounttest"
)

// zgSignIn signs a browser in with a 0G account by email, as the sign-in
// page's two forms do, and answers where it was sent next.
func zgSignIn(t *testing.T, b *browser, f *accounttest.Fake, email string) string {
	t.Helper()
	code, _, h := b.form("/-/auth/email/start", url.Values{"email": {email}})
	if code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/-/signin?email=") {
		t.Fatalf("start: %d %s", code, h.Get("Location"))
	}
	if _, body := b.get(h.Get("Location")); !strings.Contains(body, "We sent a code to <b>"+email) {
		t.Fatalf("no code form:\n%s", body)
	}
	code, _, h = b.form("/-/auth/email/verify", url.Values{"email": {email}, "code": {f.Code(email)}})
	if code != http.StatusSeeOther || h.Get("Location") == "" || strings.HasPrefix(h.Get("Location"), "/-/signin") {
		t.Fatalf("verify: %d %s", code, h.Get("Location"))
	}
	return h.Get("Location")
}

func signOut(t *testing.T, b *browser, csrfFrom string) {
	t.Helper()
	if code, _, _ := b.form("/-/auth/logout", url.Values{"csrf": {b.csrf(csrfFrom)}}); code != http.StatusSeeOther {
		t.Fatalf("sign out: %d", code)
	}
}

var idemRE = regexp.MustCompile(`name="idem" value="([0-9a-f]+)"`)

func TestZGSignInBalanceAndTopup(t *testing.T) {
	r := newRig(t)
	f := accounttest.New()
	defer f.Close()
	r.gw.Accounts = &account.Client{Base: f.URL}
	b := newBrowser(t, r.srv.URL)

	if _, body := b.get("/"); !strings.Contains(body, `href="/-/signin"`) {
		t.Fatal("no sign-in link")
	}

	// A wrong code is refused, and signs no one in.
	b.form("/-/auth/email/start", url.Values{"email": {"alice@example.com"}})
	code, _, h := b.form("/-/auth/email/verify", url.Values{"email": {"alice@example.com"}, "code": {"nope"}})
	if code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/-/signin?email=") {
		t.Fatalf("a wrong code: %d %s", code, h.Get("Location"))
	}
	if _, body := b.get(h.Get("Location")); !strings.Contains(body, "wrong or expired") {
		t.Fatalf("no refusal shown:\n%s", body)
	}
	if code, _ := b.get("/-/account"); code != http.StatusSeeOther {
		t.Fatalf("account page without a 0G session: %d", code)
	}

	// A new email makes a 0G user with a personal account, who is asked
	// for a username first.
	if next := zgSignIn(t, b, f, "alice@example.com"); next != "/-/welcome?return=" {
		t.Fatalf("a new user is sent to %s", next)
	}
	if _, body := b.get("/"); !strings.Contains(body, `href="/-/account"`) || !strings.Contains(body, "Billing</a>") ||
		!strings.Contains(body, `href="/-/welcome"`) {
		t.Fatalf("no way to the account page, or to a username, from the header:\n%s", body)
	}
	_, body := b.get("/-/account")
	for _, want := range []string{"alice@example.com", "personal", "$0.00", "Top up by card", "Choose a username", "New organization"} {
		if !strings.Contains(body, want) {
			t.Fatalf("account page lacks %q:\n%s", want, body)
		}
	}
	for _, c := range b.c.Jar.Cookies(mustURL(r.srv.URL)) {
		if strings.Contains(c.Value, "sess-") {
			t.Fatal("the 0G session is readable in a cookie")
		}
	}
	signOut(t, b, "/-/account")
	if code, _ := b.get("/-/account"); code != http.StatusSeeOther {
		t.Fatal("still signed in to 0G after signing out")
	}

	// Alice's 0G user owns the org's account: the org shows its balance to
	// her, whoever its 0github members are.
	uid := f.User("alice@example.com")
	f.AddOrg(orgAccount, "alice", map[string]string{uid: "owner"})
	f.SetMicros(orgAccount, 12_340_000)
	zgSignIn(t, b, f, "alice@example.com")
	_, body = b.get("/-/account")
	if !strings.Contains(body, `href="/alice"`) || !strings.Contains(body, "$12.34") {
		t.Fatalf("account page lacks the org or its balance:\n%s", body)
	}
	_, body = b.get("/alice")
	if !strings.Contains(body, "Balance") || !strings.Contains(body, "$12.34") {
		t.Fatalf("org page lacks the balance:\n%s", body)
	}

	// A top-up opens a checkout and sends the person there; the same form
	// sent again opens no second one.
	_, page := b.get("/alice")
	if !strings.Contains(page, `action="/-/account/topup" target="_blank" data-topup`) {
		t.Fatal("the top-up form does not open the checkout in a new tab")
	}
	csrf := csrfRE.FindStringSubmatch(page)[1]
	idem := idemRE.FindStringSubmatch(page)[1]
	vals := url.Values{"csrf": {csrf}, "account": {orgAccount}, "amount": {"25"}, "idem": {idem}, "return": {"/alice"}}
	for i := 0; i < 2; i++ {
		code, body, _ := b.form("/-/account/topup", vals)
		if code != http.StatusOK || !strings.Contains(body, "https://checkout.stripe.test/c/pay/cs_test_") {
			t.Fatalf("top-up: %d\n%s", code, body)
		}
	}
	tops := f.Topups()
	if len(tops) != 1 {
		t.Fatalf("%d checkouts opened", len(tops))
	}
	var tid string
	for id, m := range tops {
		if m != 25_000_000 {
			t.Fatalf("top-up of %d micro-USD", m)
		}
		tid = id
	}
	if _, body := b.get("/-/account"); !strings.Contains(body, "isn't paid yet") {
		t.Fatalf("no unpaid top-up shown:\n%s", body)
	}
	f.Pay(tid)
	if _, body := b.get("/-/account"); !strings.Contains(body, "is paid") || !strings.Contains(body, "$37.34") {
		t.Fatalf("no paid top-up shown:\n%s", body)
	}

	// Refusals: a bad amount, a stale form, another site, top-ups off.
	for _, tc := range []struct {
		vals   url.Values
		hdr    map[string]string
		status int
		flash  string
	}{
		{url.Values{"csrf": {csrf}, "account": {orgAccount}, "amount": {"0.10"}}, nil, http.StatusSeeOther, "$0.50 to $10,000"},
		{url.Values{"csrf": {csrf}, "account": {orgAccount}, "amount": {"abc"}}, nil, http.StatusSeeOther, "not an amount"},
		{url.Values{"csrf": {"bad"}, "account": {orgAccount}, "amount": {"5"}}, nil, http.StatusForbidden, ""},
		{url.Values{"csrf": {csrf}, "account": {orgAccount}, "amount": {"5"}}, map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden, ""},
	} {
		code, _, _ := b.do(http.MethodPost, "/-/account/topup", "application/x-www-form-urlencoded", strings.NewReader(tc.vals.Encode()), tc.hdr)
		if code != tc.status {
			t.Fatalf("%v: %d, want %d", tc.vals, code, tc.status)
		}
		if tc.flash != "" {
			if _, body := b.get("/-/account"); !strings.Contains(body, tc.flash) {
				t.Fatalf("no %q shown", tc.flash)
			}
		}
	}
	f.TopupsOff = true
	b.form("/-/account/topup", url.Values{"csrf": {csrf}, "account": {orgAccount}, "amount": {"5"}})
	if _, body := b.get("/-/account"); !strings.Contains(body, "not turned on") {
		t.Fatal("top-ups off: no message")
	}
	if len(f.Topups()) != 1 {
		t.Fatal("a refused top-up opened a checkout")
	}

	// An expired 0G session sends the person to sign in again.
	f.Expire()
	if code, _, h := b.do(http.MethodGet, "/-/account", "", nil, nil); code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/-/signin") {
		t.Fatalf("expired session: %d %s", code, h.Get("Location"))
	}
	if _, body := b.get("/alice"); strings.Contains(body, "Top up by card") {
		t.Fatal("an expired session still shows the org's balance")
	}

	// Someone else, signed in with 0G but not a money role of the org's
	// account, sees no balance on its page.
	c := newBrowser(t, r.srv.URL)
	zgSignIn(t, c, f, "carol@example.com")
	f.AddOrg("acct-other", "other", map[string]string{f.User("carol@example.com"): "member"})
	if _, body := c.get("/alice"); strings.Contains(body, "Top up by card") {
		t.Fatal("a non-owner sees the org's top-up")
	}
	if _, body := c.get("/-/account"); strings.Contains(body, "acct-other\"") || strings.Count(body, "Top up by card") != 1 {
		t.Fatalf("carol may top up only her personal account:\n%s", body)
	}
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }

func TestParseUSD(t *testing.T) {
	for in, want := range map[string]int64{"25": 25_000_000, "$0.50": 500_000, "10000": 10_000_000_000, " 1.99 ": 1_990_000} {
		if got, err := parseUSD(in); err != nil || got != want {
			t.Errorf("parseUSD(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"0.49", "10000.01", "1.001", "-5", "NaN", "Inf", "", "five"} {
		if _, err := parseUSD(in); err == nil {
			t.Errorf("parseUSD(%q) accepted", in)
		}
	}
	for m, want := range map[int64]string{0: "$0.00", 12_340_000: "$12.34", 5_000: "$0.0050", -1_500_000: "−$1.50"} {
		if got := usd(m); got != want {
			t.Errorf("usd(%d) = %q, want %q", m, got, want)
		}
	}
}

func TestMailLimit(t *testing.T) {
	r := newRig(t)
	f := accounttest.New()
	defer f.Close()
	r.gw.Accounts = &account.Client{Base: f.URL}
	b := newBrowser(t, r.srv.URL)
	for i := 0; i < 6; i++ {
		_, _, h := b.form("/-/auth/email/start", url.Values{"email": {"x@example.com"}})
		limited := !strings.Contains(h.Get("Location"), "email=")
		if limited != (i == 5) {
			t.Fatalf("request %d: limited %v", i, limited)
		}
	}
	var l limiter
	now := r.gw.now()
	for i := 0; i < 5; i++ {
		l.allow("a", now)
	}
	if l.allow("a", now) || !l.allow("b", now) || !l.allow("a", now.Add(11*time.Minute)) {
		t.Fatal("limiter")
	}
}

// A code that expired is replaced from the code page itself: the person
// asks for a new one without typing the address again, and a refusal
// (here, too many codes) keeps them on that page.
func TestZGResendCode(t *testing.T) {
	r := newRig(t)
	f := accounttest.New()
	defer f.Close()
	r.gw.Accounts = &account.Client{Base: f.URL}
	b := newBrowser(t, r.srv.URL)
	const email = "alice@example.com"
	b.form("/-/auth/email/start", url.Values{"email": {email}, "return": {"/alice"}})
	old := f.Code(email)
	_, body := b.get("/-/signin?email=" + url.QueryEscape(email) + "&return=%2Falice")
	for _, want := range []string{`name="resend" value="1"`, `<input type="hidden" name="email" value="` + email + `">`, "Send a new code"} {
		if !strings.Contains(body, want) {
			t.Fatalf("code page lacks %q:\n%s", want, body)
		}
	}
	code, _, h := b.form("/-/auth/email/start", url.Values{"email": {email}, "return": {"/alice"}, "resend": {"1"}})
	if code != http.StatusSeeOther || h.Get("Location") != "/-/signin?email=alice%40example.com&return=%2Falice" {
		t.Fatalf("resend: %d %s", code, h.Get("Location"))
	}
	if msg := flashOf(t, b, h.Get("Location")); !strings.Contains(msg, "We sent a new code to "+email) {
		t.Fatalf("resend flash: %q", msg)
	}
	if f.Code(email) == old {
		t.Fatal("no new code was sent")
	}
	if _, _, h := b.form("/-/auth/email/verify", url.Values{"email": {email}, "code": {old}}); !strings.HasPrefix(h.Get("Location"), "/-/signin?email=") {
		t.Fatalf("the replaced code still signs in: %s", h.Get("Location"))
	}
	for i := 0; i < 3; i++ { // 2 codes so far; the limit is 5
		b.form("/-/auth/email/start", url.Values{"email": {email}, "resend": {"1"}})
	}
	_, _, h = b.form("/-/auth/email/start", url.Values{"email": {email}, "resend": {"1"}})
	if h.Get("Location") != "/-/signin?email=alice%40example.com&return=" {
		t.Fatalf("a refused resend leaves the code page: %s", h.Get("Location"))
	}
	if msg := flashOf(t, b, h.Get("Location")); !strings.Contains(msg, "Too many codes") {
		t.Fatalf("refused resend flash: %q", msg)
	}
	if _, _, h := b.form("/-/auth/email/verify", url.Values{"email": {email}, "code": {f.Code(email)}, "return": {"/alice"}}); strings.HasPrefix(h.Get("Location"), "/-/signin") {
		t.Fatalf("the newest code does not sign in: %s", h.Get("Location"))
	}
}

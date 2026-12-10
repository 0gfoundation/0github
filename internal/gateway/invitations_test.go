package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
)

// invite submits the organization page's invite form.
func invite(t *testing.T, b *browser, ns, who, role string) string {
	t.Helper()
	_, body := b.get("/" + ns)
	idem := ""
	if m := idemRE.FindStringSubmatch(body); m != nil {
		idem = m[1]
	}
	code, _, h := b.form("/"+ns+"/-/invite", url.Values{"csrf": {b.csrf("/" + ns)}, "who": {who}, "role": {role}, "idem": {idem}})
	if code != http.StatusSeeOther || h.Get("Location") != "/"+ns {
		t.Fatalf("invite %s: %d %s", who, code, h.Get("Location"))
	}
	return flashOf(t, b, "/"+ns)
}

// inviteID is the id of the first open invitation on the page.
func inviteID(t *testing.T, b *browser, path string) string {
	t.Helper()
	_, body := b.get(path)
	i := strings.Index(body, `name="inv" value="`)
	if i < 0 {
		t.Fatalf("no invitation on %s:\n%s", path, body)
	}
	rest := body[i+len(`name="inv" value="`):]
	return rest[:strings.Index(rest, `"`)]
}

// An owner invites by username, email and wallet; invitees accept or
// decline on 0github; accepted, they are members here and in the 0G
// account, and can get a push key and push; removed, they are neither, and
// their keys are revoked.
func TestInvitations(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	reg := z.gw.registry()

	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	choose(t, carol, "carol")
	_, body := carol.get("/-/orgs/new")
	carol.form("/-/orgs/new", url.Values{"csrf": {carol.csrf("/")}, "name": {"acme"}, "idem": {idemRE.FindStringSubmatch(body)[1]}})
	acme, err := reg.Lookup(ctx, "acme")
	if err != nil || acme.Pending() {
		t.Fatalf("acme: %+v %v", acme, err)
	}

	dave := newBrowser(t, z.srv.URL)
	zgSignIn(t, dave, z.f, "dave@example.com")
	did := z.f.User("dave@example.com")
	choose(t, dave, "dave")

	// Refusals: a personal namespace, someone who is no one, and a second
	// invitation.
	if code, _, _ := carol.form("/carol/-/invite", url.Values{"csrf": {carol.csrf("/carol")}, "who": {"dave"}, "role": {"member"}}); code != http.StatusSeeOther {
		t.Fatal(code)
	}
	if fl := flashOf(t, carol, "/carol"); !strings.Contains(fl, "personal namespace") {
		t.Fatalf("personal: %s", fl)
	}
	if fl := invite(t, carol, "acme", "nobody-here", "member"); !strings.Contains(fl, "is no one here") {
		t.Fatalf("no one: %s", fl)
	}
	if fl := invite(t, carol, "acme", "dave", "member"); !strings.Contains(fl, "Invited dave as a member") || !strings.Contains(fl, "/-/invitations") {
		t.Fatalf("invite dave: %s", fl)
	}
	if fl := invite(t, carol, "acme", "dave", "admin"); !strings.Contains(fl, "already invited") {
		t.Fatalf("again: %s", fl)
	}
	invite(t, carol, "acme", "Erin@Example.com", "billing")
	invite(t, carol, "acme", "frank@example.com", "member")

	// The organization page lists them, and an invitation can be withdrawn.
	_, body = carol.get("/acme")
	for _, want := range []string{"invited as member", "erin@example.com", "invited as billing", "frank@example.com"} {
		if !strings.Contains(body, want) {
			t.Fatalf("org page lacks %q:\n%s", want, body)
		}
	}
	i := strings.Index(body, "frank@example.com")
	j := strings.Index(body[i:], `name="inv" value="`) + i + len(`name="inv" value="`)
	frank := body[j : j+strings.Index(body[j:], `"`)]
	carol.form("/acme/-/invite/withdraw", url.Values{"csrf": {carol.csrf("/acme")}, "inv": {frank}})
	if _, body = carol.get("/acme"); strings.Contains(body, "frank@example.com") {
		t.Fatal("frank's invitation not withdrawn")
	}

	// Dave sees it on his home page and accepts: a member here and at 0G.
	if _, body = dave.get("/"); !strings.Contains(body, "invited to join acme") {
		t.Fatalf("no callout:\n%s", body)
	}
	if code, _, h := dave.form("/-/invitations", url.Values{"csrf": {dave.csrf("/")}, "inv": {inviteID(t, dave, "/-/invitations")}, "action": {"accept"}}); code != http.StatusSeeOther || h.Get("Location") != "/acme" {
		t.Fatalf("accept: %d %s", code, h.Get("Location"))
	}
	if fl := flashOf(t, dave, "/acme"); !strings.Contains(fl, "Welcome to acme") {
		t.Fatalf("welcome: %s", fl)
	}
	if role, _ := z.gw.orgRole(ctx, acme, did); role != org.Member {
		t.Fatalf("dave's role here: %q", role)
	}
	if roles, _ := reg.UserOrgs(ctx, did); roles["acme"] != org.Member {
		t.Fatalf("dave's orgs: %v", roles)
	}

	// He gets a push key for acme and pushes to its repository.
	if err := z.gw.doCreateRepo(ctx, caller{Signer: z.f.User("carol@example.com"), User: z.f.User("carol@example.com")}, "acme", "app", "public"); err != nil {
		t.Fatal(err)
	}
	key, _ := crypto.GenerateKey()
	codes, res := make(chan string, 1), make(chan error, 1)
	go func() {
		_, err := Login(ctx, z.srv.URL, key, "dave-laptop", "acme", func(st LoginStarted) { codes <- st.Code })
		res <- err
	}()
	code := <-codes
	dave.form("/-/login", url.Values{"csrf": {dave.csrf("/")}, "code": {code}, "ns": {"acme"}, "action": {"approve"}})
	if err := <-res; err != nil {
		t.Fatalf("dave's login for acme: %v", err)
	}
	c, _ := NewClient(z.srv.URL, key, "acme/app", z.s.As(key))
	c1 := z.commit("f", "1\n")
	if got := z.push(c, z.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("dave's push: %s", got)
	}

	// Erin, invited by email before she had an account, signs in later and
	// joins as a billing manager: the account's, not a member here.
	erin := newBrowser(t, z.srv.URL)
	zgSignIn(t, erin, z.f, "erin@example.com")
	eid := z.f.User("erin@example.com")
	if code, _, h := erin.form("/-/invitations", url.Values{"csrf": {erin.csrf("/")}, "inv": {inviteID(t, erin, "/-/invitations")}, "action": {"accept"}}); code != http.StatusSeeOther || h.Get("Location") != "/-/account" {
		t.Fatalf("erin accept: %d %s", code, h.Get("Location"))
	}
	if role, _ := z.gw.orgRole(ctx, acme, eid); role != "" {
		t.Fatalf("billing manager is a member: %q", role)
	}
	if _, body = erin.get("/-/account"); !strings.Contains(body, "acme") || !strings.Contains(body, "Top up by card") {
		t.Fatalf("erin's billing:\n%s", body)
	}

	// Removing dave removes him at 0G too, revoking his key there.
	if code, _, _ := carol.form("/acme/-/members", url.Values{"csrf": {carol.csrf("/acme")}, "address": {did}, "role": {"none"}}); code != http.StatusSeeOther {
		t.Fatal(code)
	}
	if role, _ := z.gw.orgRole(ctx, acme, did); role != "" {
		t.Fatalf("dave still a member here: %q", role)
	}
	if !z.f.Keys()[strings.ToLower(addrOf(key))] {
		t.Fatal("dave's key not revoked at 0G")
	}
	// ... and visiting acme does not bring him back.
	dave.get("/acme")
	if role, _ := z.gw.orgRole(ctx, acme, did); role != "" {
		t.Fatalf("dave rejoined: %q", role)
	}
}

// Someone who joined the org account elsewhere is recorded when they open
// the organization's page.
func TestJoinedElsewhere(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	_, body := carol.get("/-/orgs/new")
	carol.form("/-/orgs/new", url.Values{"csrf": {carol.csrf("/")}, "name": {"acme"}, "idem": {idemRE.FindStringSubmatch(body)[1]}})
	acme, _ := z.gw.registry().Lookup(ctx, "acme")

	gus := newBrowser(t, z.srv.URL)
	zgSignIn(t, gus, z.f, "gus@example.com")
	gid := z.f.User("gus@example.com")
	invite(t, carol, "acme", "gus@example.com", "admin")
	// Gus accepts through another console: the account service directly.
	if code, _, _ := gus.form("/-/invitations", url.Values{"csrf": {gus.csrf("/")}, "inv": {inviteID(t, gus, "/-/invitations")}, "action": {"decline"}}); code != http.StatusSeeOther {
		t.Fatal(code)
	}
	if role, _ := z.gw.orgRole(ctx, acme, gid); role != "" {
		t.Fatalf("declined, yet %q", role)
	}
	invite(t, carol, "acme", "gus@example.com", "admin")
	z.f.AcceptAll(gid)
	if _, body := gus.get("/acme"); !strings.Contains(body, "You're an admin") {
		t.Fatalf("gus on acme:\n%s", body)
	}
	if role, _ := z.gw.orgRole(ctx, acme, gid); role != org.Admin {
		t.Fatalf("gus: %q", role)
	}
}

// Owners change members' roles: at the 0G account and here.
func TestMemberRoles(t *testing.T) {
	z := newZGRig(t)
	ctx := context.Background()
	carol := newBrowser(t, z.srv.URL)
	zgSignIn(t, carol, z.f, "carol@example.com")
	cid := z.f.User("carol@example.com")
	_, body := carol.get("/-/orgs/new")
	carol.form("/-/orgs/new", url.Values{"csrf": {carol.csrf("/")}, "name": {"acme"}, "idem": {idemRE.FindStringSubmatch(body)[1]}})
	acme, _ := z.gw.registry().Lookup(ctx, "acme")
	dave := newBrowser(t, z.srv.URL)
	zgSignIn(t, dave, z.f, "dave@example.com")
	did := z.f.User("dave@example.com")
	invite(t, carol, "acme", "dave@example.com", "member")
	dave.form("/-/invitations", url.Values{"csrf": {dave.csrf("/")}, "inv": {inviteID(t, dave, "/-/invitations")}, "action": {"accept"}})

	set := func(b *browser, user, role string) string {
		t.Helper()
		b.form("/acme/-/members", url.Values{"csrf": {b.csrf("/acme")}, "address": {user}, "role": {role}})
		return flashOf(t, b, "/acme")
	}
	if _, body := carol.get("/acme"); !strings.Contains(body, `data-autosubmit aria-label="Role of`) {
		t.Fatalf("no role picker:\n%s", body)
	}
	if fl := set(carol, did, "admin"); !strings.Contains(fl, "is now an admin") {
		t.Fatalf("promote: %s", fl)
	}
	if r, _ := z.gw.orgRole(ctx, acme, did); r != org.Admin || z.f.Role(acme.Account, did) != "admin" {
		t.Fatalf("dave: %q here, %q at 0G", r, z.f.Role(acme.Account, did))
	}
	// An admin may not make owners.
	if fl := set(dave, cid, "member"); !strings.Contains(fl, "role does not allow") && !strings.Contains(fl, "only an owner") {
		t.Fatalf("admin demotes owner: %s", fl)
	}
	set(carol, did, "owner")
	if r, _ := z.gw.orgRole(ctx, acme, did); r != org.Owner || z.f.Role(acme.Account, did) != "owner" {
		t.Fatalf("dave owner: %q, %q", r, z.f.Role(acme.Account, did))
	}
	set(dave, cid, "member")
	if r, _ := z.gw.orgRole(ctx, acme, cid); r != org.Member || z.f.Role(acme.Account, cid) != "member" {
		t.Fatalf("carol demoted: %q, %q", r, z.f.Role(acme.Account, cid))
	}
	// Someone who is not a member is invited, not added.
	erin := newBrowser(t, z.srv.URL)
	zgSignIn(t, erin, z.f, "erin@example.com")
	if fl := set(dave, z.f.User("erin@example.com"), "member"); !strings.Contains(fl, "invite them instead") {
		t.Fatalf("add without invitation: %s", fl)
	}
}

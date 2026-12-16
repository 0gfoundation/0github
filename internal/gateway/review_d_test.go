package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
)

// Review of #71: a site without the account service cannot pair 0git
// login (its /v1/login answers 501): its homepage shows the wallet and
// storage-key set-up instead; a site with it shows 0git login.
func TestHomeQuickStartFollowsAccountService(t *testing.T) {
	w := newWebRig(t)
	_, body := newBrowser(t, w.srv.URL).get("/")
	if strings.Contains(body, "0git login") {
		t.Fatalf("a wallet-only site advertises 0git login:\n%s", body)
	}
	wantIn(t, body, "zerog.gateway "+w.srv.URL, "zerog.walletKeyFile", "0git org create")
	z := newZGRig(t)
	_, body = newBrowser(t, z.srv.URL).get("/")
	wantIn(t, body, "0git login -gateway "+z.srv.URL)
}

// legacyNamespace registers alice's organization under name as well, as
// a namespace made before name was reserved.
func legacyNamespace(t *testing.T, r *rig, name string) {
	t.Helper()
	rec := *mustOrg(t, r, "alice")
	rec.Name = name
	b, _ := json.Marshal(rec)
	if err := r.s.Update(context.Background(), func(tx store.MultiTx) error {
		return tx.Put(r.gw.Registry, []byte("org/"+name), b)
	}); err != nil {
		t.Fatal(err)
	}
}

// Review of #70: links to a legacy namespace named install.sh (the home
// page's, a repository's breadcrumb) open the namespace at /install.sh/,
// not the installer at /install.sh, which stays the script.
func TestLegacyInstallShNamespaceLinks(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	legacyNamespace(t, r, "install.sh")
	b := newBrowser(t, r.srv.URL)
	b.signIn(r.aliceK)
	home := get(t, b, "/", 200)
	wantIn(t, home, `href="/install.sh/"`)
	if strings.Contains(home, `href="/install.sh"`) {
		t.Fatalf("a namespace link to the installer:\n%s", home)
	}
	repoPage := get(t, b, "/install.sh/app", 200)
	wantIn(t, repoPage, `<a href="/install.sh/">install.sh</a>`)
	if ns := get(t, b, "/install.sh/", 200); !strings.Contains(ns, "app") {
		t.Fatalf("the namespace page:\n%s", ns)
	}
	if script := get(t, b, "/install.sh", 200); !strings.HasPrefix(script, "#!") {
		t.Fatalf("/install.sh is not the installer: %.80q", script)
	}
}

// Review of #57: a repository under a namespace named before the stricter
// rule (pack) is reached by its 0g:// URL's name through the client.
func TestClientReachesLegacyNamespace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	tip := r.file("f", "x\n", "x")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	legacyNamespace(t, r, "pack")
	c, err := NewClient(r.srv.URL, r.aliceS, "pack/app", r.s.As(r.aliceS))
	if err != nil {
		t.Fatalf("a client of pack/app: %v", err)
	}
	st, err := c.Load(ctx)
	if err != nil || st.Refs["refs/heads/main"].OID != tip {
		t.Fatalf("pack/app: %+v %v", st, err)
	}
	if _, err := NewClient(r.srv.URL, r.aliceS, "alice/..", nil); err == nil {
		t.Fatal("a client of alice/..")
	}
}

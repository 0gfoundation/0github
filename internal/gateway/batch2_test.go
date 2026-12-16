package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/account/accounttest"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/ethereum/go-ethereum/crypto"
)

// Issue #50: a push's statements are timed against its arrival. Here the
// gateway's clock passes the window while the push is being checked (a
// slow mirror, a contended lock): it still lands.
func TestPushTimedByArrival(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	base := time.Now()
	var late atomic.Bool
	r.gw.Now = func() time.Time {
		if late.Load() {
			return base.Add(2 * r.gw.window())
		}
		return base
	}
	var once sync.Once
	r.gw.Ledger = &hookLedger{Ledger: r.s, fn: func(string) { once.Do(func() { late.Store(true) }) }}
	if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("a push checked past the window was refused: %s", got)
	}
}

// Issue #50: a push refused only for its time (a clock off by more than
// the window) uploaded its pack all the same. It is recorded as an orphan
// of the organization, for maintenance to delete; a stranger's is not.
func TestMistimedPushRecordsOrphan(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	st, err := r.alice.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.gw.Now = func() time.Time { return time.Now().Add(2 * r.gw.window()) }
	_, _, err = r.alice.Push(ctx, st.Gen, p, []repo.RefUpdate{{Name: "refs/heads/main", New: c1}})
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "away from the gateway's clock") {
		t.Fatalf("a mistimed push: %v", err)
	}
	r.gw.Now = nil
	id := mustID(t, r.s, p.Path)
	if o, _ := org.Orphans(ctx, r.s, *mustOrg(t, r, "alice")); o[id] == 0 {
		t.Fatalf("the mistimed push's pack is not an orphan: %v", o)
	}
	if st, _ := r.alice.Load(ctx); len(st.Refs) != 0 || len(st.Packs) != 0 {
		t.Fatalf("the refused push left %+v", st)
	}
}

// Issue #57: names the remote helper refuses in a 0g:// URL (key segments
// such as pack, ref and HEAD) are refused for repositories and
// namespaces too, so nothing is created that git cannot reach.
func TestNamesGitCanReach(t *testing.T) {
	for _, n := range []string{"pack", "ref", "HEAD", "retired", "gen", "pushes", "acl"} {
		if org.ValidName(n) {
			t.Errorf("%s accepted", n)
		}
		if checkName(n) == nil {
			t.Errorf("namespace %s accepted", n)
		}
	}
	for _, n := range []string{"packs", "head", "refs", "my.repo", "a-b_c"} {
		if !org.ValidName(n) {
			t.Errorf("%s refused", n)
		}
	}
	r := newRig(t)
	cid := addrOf(r.aliceK)
	if err := r.gw.doCreateRepo(context.Background(), caller{Signer: cid, User: cid}, "alice", "pack", "public"); err == nil {
		t.Fatal("created a repository named pack")
	}
}

// Issue #70: a namespace named install.sh would be shadowed by the
// installer at /install.sh: it is reserved.
func TestInstallShReserved(t *testing.T) {
	if err := checkName("install.sh"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("install.sh: %v", err)
	}
}

// Issue #59: an account Pay bills for another product but not yet for
// storage shows no storage money, not the other product's.
func TestBillingShowsOnlyStorage(t *testing.T) {
	r := newRig(t)
	f := accounttest.New()
	defer f.Close()
	r.gw.Accounts = &account.Client{Base: f.URL}
	b := newBrowser(t, r.srv.URL)
	zgSignIn(t, b, f, "alice@example.com")
	f.AddOrg(orgAccount, "alice", map[string]string{f.User("alice@example.com"): "owner"})
	f.SetMicros(orgAccount, 77_770_000)
	f.OnlyOther(orgAccount, "compute")
	_, body := b.get("/-/account")
	if strings.Contains(body, "$77.77") {
		t.Fatalf("another product's balance shown as storage:\n%s", body)
	}
	_, body = b.get("/alice")
	if strings.Contains(body, "$77.77") {
		t.Fatalf("org page shows another product's balance:\n%s", body)
	}
}

// walletSignIn runs the wallet flow as the sign-in page's script does,
// with the page's return path.
func walletSignIn(t *testing.T, b *browser, ret string) (int, map[string]string) {
	t.Helper()
	k, _ := crypto.GenerateKey()
	addr := strings.ToLower(addrOf(k))
	code, body := b.postJSON("/-/auth/challenge", challengeRequest{Address: addr}, nil)
	if code != http.StatusOK {
		t.Fatalf("challenge: %d %s", code, body)
	}
	var c challengeResponse
	json.Unmarshal([]byte(body), &c)
	sig, _ := repo.SignText(k, c.Message)
	code, body = b.postJSON("/-/auth/login", loginRequest{Address: addr, Nonce: c.Nonce, Message: c.Message, Signature: sig, Return: ret}, nil)
	var out map[string]string
	json.Unmarshal([]byte(body), &out)
	return code, out
}

// Issue #72: a wallet sign-in goes back where the sign-in page was asked
// to (a device pairing, an invitation), through the username form for a
// new user, as an email sign-in does; a return off the site is dropped.
func TestWalletSignInKeepsReturn(t *testing.T) {
	ret := "/-/login?code=ABCD-1234"
	t.Run("0G account", func(t *testing.T) {
		z := newZGRig(t)
		u, _ := url.Parse(z.srv.URL)
		z.f.WalletHost = u.Host
		code, out := walletSignIn(t, newBrowser(t, z.srv.URL), ret)
		if code != http.StatusOK || out["next"] != "/-/welcome?return="+url.QueryEscape(ret) {
			t.Fatalf("new user: %d %v", code, out)
		}
		if code, out := walletSignIn(t, newBrowser(t, z.srv.URL), "//evil.example/x"); code != http.StatusOK || out["next"] != "/-/welcome?return=" {
			t.Fatalf("off-site return: %d %v", code, out)
		}
	})
	t.Run("wallet only", func(t *testing.T) {
		w := newWebRig(t)
		code, out := walletSignIn(t, newBrowser(t, w.srv.URL), ret)
		if code != http.StatusOK || out["next"] != ret {
			t.Fatalf("wallet-only sign-in: %d %v", code, out)
		}
		if code, out := walletSignIn(t, newBrowser(t, w.srv.URL), "https://evil.example/"); code != http.StatusOK || out["next"] != "" {
			t.Fatalf("off-site return: %d %v", code, out)
		}
	})
	// The sign-in page hands its return path to the script.
	w := newWebRig(t)
	if _, body := newBrowser(t, w.srv.URL).get("/-/signin?return=" + url.QueryEscape(ret)); !strings.Contains(body, `data-return="/-/login?code=ABCD-1234"`) {
		t.Fatalf("no return path on the wallet button:\n%s", body)
	}
}

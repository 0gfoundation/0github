package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account/accounttest"
	"github.com/0gfoundation/0github/internal/config"
)

func TestOperator(t *testing.T) {
	f := accounttest.New()
	defer f.Close()
	var mu sync.Mutex
	heard := map[string]string{}  // key address → account
	heardP := map[string]string{} // key address → principal
	f.OnKey = func(address, accountID, principal string) {
		mu.Lock()
		defer mu.Unlock()
		heard[strings.ToLower(address)] = accountID
		heardP[strings.ToLower(address)] = principal
	}
	dir := t.TempDir()
	kv, gw := filepath.Join(dir, "kv.key"), filepath.Join(dir, "gateway.key")
	run := func(extra ...string) (int, string, string) {
		var out, errb bytes.Buffer
		args := append([]string{"-account-service", f.URL, "-email", "op@example.org", "-kv-key", kv, "-gateway-key", gw}, extra...)
		code := runOperator(args, &out, &errb)
		return code, out.String(), errb.String()
	}

	if code := runOperator([]string{"-email", "op@example.org"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
		t.Fatalf("no key paths: exit %d, want 2", code)
	}
	if code, out, errs := run(); code != 0 || !strings.Contains(out, "-code") {
		t.Fatalf("first run: %d %q %q", code, out, errs)
	}
	code, out, errs := run("-code", f.Code("op@example.org"))
	if code != 0 {
		t.Fatalf("second run: %d %q %q", code, out, errs)
	}
	uid := f.User("op@example.org")
	personal := f.Personal(uid)
	var orgID, svc string
	for _, p := range []string{kv, gw} {
		k, err := config.LoadKey(p)
		if err != nil {
			t.Fatal(err)
		}
		a := heard[strings.ToLower(crypto.PubkeyToAddress(k.PublicKey).Hex())]
		if a == "" || a == personal || (orgID != "" && a != orgID) {
			t.Fatalf("%s registered in %q (personal %s, org %s)", p, a, personal, orgID)
		}
		orgID = a
		pr := heardP[strings.ToLower(crypto.PubkeyToAddress(k.PublicKey).Hex())]
		if !strings.HasPrefix(pr, "svc-") || (svc != "" && pr != svc) {
			t.Fatalf("%s acts as %q, not the gateway service principal", p, pr)
		}
		svc = pr
	}
	if !strings.Contains(out, orgID) || !strings.Contains(out, "principal "+svc+": give it") || !strings.Contains(out, `service principal "gateway"`) {
		t.Fatalf("output names neither the account nor the principal:\n%s", out)
	}
	_ = uid

	// Again: the same account, the same keys.
	run()
	code, out, errs = run("-code", f.Code("op@example.org"))
	if code != 0 || !strings.Contains(out, orgID) || !strings.Contains(out, svc) || strings.Count(out, "already registered") != 2 {
		t.Fatalf("rerun: %d %q %q", code, out, errs)
	}

	// -service "" registers new keys under the owner's own principal.
	kv2, gw2 := filepath.Join(dir, "kv2.key"), filepath.Join(dir, "gateway2.key")
	var o2, e2 bytes.Buffer
	runOperator([]string{"-account-service", f.URL, "-email", "op@example.org", "-kv-key", kv2, "-gateway-key", gw2}, &o2, &e2)
	o2.Reset()
	if c := runOperator([]string{"-account-service", f.URL, "-email", "op@example.org", "-kv-key", kv2, "-gateway-key", gw2, "-service", "", "-code", f.Code("op@example.org")}, &o2, &e2); c != 0 {
		t.Fatalf("own principal: %d %s", c, e2.String())
	}
	if !strings.Contains(o2.String(), "principal "+accounttest.Principal(orgID, uid)+": give it") {
		t.Fatalf("own principal output:\n%s", o2.String())
	}
	if len(f.Keys()) != 4 { // two under the service principal, two under the owner
		t.Fatalf("keys: %v", f.Keys())
	}
}

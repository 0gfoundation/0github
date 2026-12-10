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
	heard := map[string]string{} // key address → account
	f.OnKey = func(address, accountID, _ string) {
		mu.Lock()
		defer mu.Unlock()
		heard[strings.ToLower(address)] = accountID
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
	var orgID string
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
	}
	if !strings.Contains(out, orgID) || !strings.Contains(out, "principal "+accounttest.Principal(orgID, uid)) {
		t.Fatalf("output names neither the account nor the principal:\n%s", out)
	}

	// Again: the same account, the same keys.
	run()
	code, out, errs = run("-code", f.Code("op@example.org"))
	if code != 0 || !strings.Contains(out, orgID) || strings.Count(out, "already registered") != 2 {
		t.Fatalf("rerun: %d %q %q", code, out, errs)
	}
	if len(f.Keys()) != 2 {
		t.Fatalf("keys: %v", f.Keys())
	}
}

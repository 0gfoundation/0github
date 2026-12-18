package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/ethereum/go-ethereum/crypto"
)

// #114 follow-up: the settings form reports a gateway missing its content
// key as the server error it is, not as "not found".
func TestSettingsPostWithoutGatewayWrap(t *testing.T) {
	w := newWebRig(t)
	ctx := context.Background()
	if err := w.alice.Create(ctx, org.Private); err != nil {
		t.Fatal(err)
	}
	alice := newBrowser(t, w.srv.URL)
	alice.signIn(w.aliceK)
	token := alice.csrf("/") // the home page lists repositories, which needs the key
	submit := func() int {
		t.Helper()
		code, page, _ := alice.form("/alice/app/-/settings/issues", url.Values{"on": {"1"}, "csrf": {token}})
		if code == http.StatusInternalServerError && !strings.Contains(page, "key provisioning") {
			t.Fatalf("server error without the reason:\n%s", page)
		}
		return code
	}
	if code := submit(); code != http.StatusSeeOther && code != http.StatusOK {
		t.Fatalf("provisioned: %d", code)
	}
	key := w.gw.Key
	w.gw.Key, _ = crypto.GenerateKey()
	code := submit()
	w.gw.Key = key
	if code != http.StatusInternalServerError {
		t.Fatalf("without the gateway's wrap: %d, want 500", code)
	}
	if code := submit(); code != http.StatusSeeOther && code != http.StatusOK {
		t.Fatalf("restored: %d", code)
	}
}

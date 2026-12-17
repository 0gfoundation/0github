package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/ethereum/go-ethereum/crypto"
)

// countKeyScans counts the reads of an organization's content keys: one per
// lookup attempt, and one per key-state check.
type countKeyScans struct {
	store.Streams
	n atomic.Int32
}

func (s *countKeyScans) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if string(prefix) == "crypt/" {
		s.n.Add(1)
	}
	return s.Streams.Scan(ctx, id, prefix)
}

// Issue #96: a gateway never given the organization's current content key
// says so at once, as a configuration error, rather than retrying and
// answering "try again"; for a private repository and for a name it cannot
// find alike, never a 404. Public lookups still work, and a correctly
// provisioned gateway still answers a genuine miss with 404.
func TestLookupWithoutGatewayWrap(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if err := r.alice.Create(ctx, org.Private); err != nil {
		t.Fatal(err)
	}
	owner := caller{User: addrOf(r.aliceK)}
	if err := r.gw.doCreateRepo(ctx, owner, "alice", "pub", org.Public); err != nil {
		t.Fatal(err)
	}

	stranger, _ := crypto.GenerateKey() // a gateway key no epoch was wrapped to
	streams := &countKeyScans{Streams: r.s}
	other := &Server{Streams: streams, Registry: r.gw.Registry, Key: stranger}
	srv := httptest.NewServer(other.Handler())
	defer srv.Close()

	for _, name := range []string{"alice/app", "alice/nosuch"} {
		streams.n.Store(0)
		c, err := NewClient(srv.URL, r.aliceS, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st, err := c.Load(cctx)
		cancel()
		var se *StatusError
		if st != nil || !errors.As(err, &se) || se.Status != http.StatusInternalServerError || !strings.Contains(se.Msg, "key provisioning") {
			t.Fatalf("%s: want a provisioning error, got state %+v, error %v", name, st, err)
		}
		if n := streams.n.Load(); n != 2 { // one keyring read, one key-state check: no retries
			t.Fatalf("%s: %d content key reads, want 2 (no retries)", name, n)
		}
	}

	// The web page says the same, not "not found".
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/alice/app", nil)
	w := httptest.NewRecorder()
	other.Handler().ServeHTTP(w, req)
	if w.Code == http.StatusNotFound || w.Code == http.StatusOK {
		t.Fatalf("browser lookup without a wrap: %d", w.Code)
	}

	// A public repository needs no content key.
	if _, err := other.resolve(ctx, "alice", "pub"); err != nil {
		t.Fatalf("public lookup: %v", err)
	}

	// The provisioned gateway: the private repository, and a genuine miss.
	if _, err := r.gw.resolve(ctx, "alice", "app"); err != nil {
		t.Fatalf("provisioned lookup: %v", err)
	}
	if _, err := r.gw.resolve(ctx, "alice", "nosuch"); !errors.Is(err, repo.ErrNoRepo) || statusOf(err) != http.StatusNotFound {
		t.Fatalf("provisioned miss: %v", err)
	}
}

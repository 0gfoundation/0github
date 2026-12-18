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

// hideWrap hides one content key wrap from the reads of the organization's
// keys, as on a gateway never given it.
type hideWrap struct {
	store.Streams
	key string
}

func (s *hideWrap) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	kvs, err := s.Streams.Scan(ctx, id, prefix)
	if err != nil || string(prefix) != "crypt/" {
		return kvs, err
	}
	out := kvs[:0:0]
	for _, kv := range kvs {
		if string(kv.Key) != s.key {
			out = append(out, kv)
		}
	}
	return out, nil
}

// A gateway holding the current content key but not an earlier one that a
// repository's name is still indexed under (its re-seal not yet done) must
// not answer "no such repository": the client would take the 404 for an
// empty repository, and a fetch --prune would delete its tracking refs.
func TestLookupWithoutEarlierWrap(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r) // values and name under epoch 1, current epoch 2
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	if tg.rr.Epoch != 1 || tg.epoch != 2 {
		t.Fatalf("record epoch %d, current %d: want 1 and 2", tg.rr.Epoch, tg.epoch)
	}

	hidden := &hideWrap{Streams: r.s, key: "crypt/1/" + repo.Addr(r.gw.address())}
	other := &Server{Streams: hidden, Registry: r.gw.Registry, Key: r.gw.Key, noBackground: true}
	for _, name := range []string{"app", "nosuch"} {
		_, err := other.resolve(ctx, "alice", name)
		if errors.Is(err, repo.ErrNoRepo) || statusOf(err) != http.StatusInternalServerError || !strings.Contains(err.Error(), "key provisioning") {
			t.Fatalf("%s without the epoch 1 wrap: want a provisioning error, got %v", name, err)
		}
	}

	// The client sees an error, not an empty repository.
	srv := httptest.NewServer(other.Handler())
	defer srv.Close()
	c, err := NewClient(srv.URL, r.aliceS, "alice/app", nil)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := c.Load(ctx); err == nil {
		t.Fatalf("load without the epoch 1 wrap: state %+v, no error", st)
	}

	// The provisioned gateway still reads it whole, and a genuine miss is
	// still a 404.
	whole(t, r, refs)
	if _, err := r.gw.resolve(ctx, "alice", "nosuch"); !errors.Is(err, repo.ErrNoRepo) || statusOf(err) != http.StatusNotFound {
		t.Fatalf("provisioned miss: %v", err)
	}
}

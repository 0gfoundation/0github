package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Review of #87: a re-seal asked for under a newer epoch while one is
// running here is not dropped: the running one runs again when done, and
// the repository ends under the newest epoch with no further write.
func TestRewriteAskedAgainWhileRunning(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	paused, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	capped := &capStreams{Streams: r.s}
	capped.after = func() {
		if once.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	}
	r.gw.Streams, r.gw.rewriteKeys, r.gw.noBackground = capped, 8, false
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	r.gw.rewriteLater(tg)
	<-paused // the first rewrite has committed one batch under epoch 2
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "member")
	r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none")
	tg3, _ := r.gw.resolve(ctx, "alice", "app")
	if tg3.epoch == tg.epoch {
		t.Fatal("no newer epoch")
	}
	r.gw.rewriteLater(tg3) // a write under the newer epoch asks again
	close(release)
	r.gw.WaitBackground()
	r.gw.Streams = r.s
	if got, _ := r.gw.resolve(ctx, "alice", "app"); got.rr.Epoch != tg3.epoch {
		t.Fatalf("record at epoch %d, organization at %d", got.rr.Epoch, tg3.epoch)
	}
	if e := epochs(t, r); len(e) != 1 || e[tg3.epoch] == 0 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// Review of #87: maintenance re-seals the private repositories of an
// organization that gave no maintenance key, too.
func TestMaintenanceReSealsWithoutKey(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	refs := removedFromBigRepo(t, r)
	if err := r.gw.Maintain(ctx, 2); err != nil {
		t.Fatal(err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if tg.rr.Epoch != tg.epoch {
		t.Fatalf("record at epoch %d, organization at %d", tg.rr.Epoch, tg.epoch)
	}
	if e := epochs(t, r); len(e) != 1 {
		t.Fatalf("values per epoch: %v", e)
	}
	whole(t, r, refs)
}

// resealOnLookup runs a re-seal once per keyring, just before reading
// either the first name candidate or the record found by the name index.
type resealOnLookup struct {
	store.Streams
	before    string
	reseal    func(context.Context) error
	attempted atomic.Bool
}

func (s *resealOnLookup) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if string(prefix) == "crypt/" {
		s.attempted.Store(false)
	}
	return s.Streams.Scan(ctx, id, prefix)
}

func (s *resealOnLookup) Read(ctx context.Context, id store.StreamID, key []byte) ([]byte, bool, error) {
	if string(key) == s.before && s.attempted.CompareAndSwap(false, true) {
		if err := s.reseal(ctx); err != nil {
			return nil, false, err
		}
	}
	return s.Streams.Read(ctx, id, key)
}

func TestPrivateLookupAcrossNewEpoch(t *testing.T) {
	r := newRig(t)
	if err := r.alice.Create(t.Context(), org.Private); err != nil {
		t.Fatal(err)
	}
	const ref = "refs/heads/main"
	tip := r.commit("f", "one\n")
	r.pushRefs(map[string]string{ref: tip})
	target, err := r.gw.resolve(t.Context(), "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	owner := caller{User: addrOf(r.aliceK)}
	reseal := func(ctx context.Context) error {
		bob := addrOf(r.bobK)
		if err := r.gw.setOrgMember(ctx, owner, "alice", bob, "member"); err != nil {
			return err
		}
		if err := r.gw.setOrgMember(ctx, owner, "alice", bob, "none"); err != nil {
			return err
		}
		tg, err := r.gw.resolve(ctx, "alice", "app")
		if err != nil {
			return err
		}
		return r.gw.rewrite(ctx, tg)
	}
	for _, tc := range []struct {
		name, before string
		churn        bool
	}{
		{name: "name miss", before: "name/app"},
		{name: "old name hit", before: "repo/" + target.rr.ID},
		{name: "continued rotations", before: "name/app", churn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			streams := &resealOnLookup{Streams: r.s, before: tc.before, reseal: func(ctx context.Context) error {
				if attempts.Add(1) > 1 && !tc.churn {
					return nil
				}
				return reseal(ctx)
			}}
			reader := &Server{Streams: streams, Registry: r.gw.Registry, Key: r.gw.Key}
			srv := httptest.NewServer(reader.Handler())
			defer srv.Close()
			c, err := NewClient(srv.URL, r.aliceS, "alice/app", nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			st, err := c.Load(ctx)
			if tc.churn {
				var se *StatusError
				if st != nil || !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable || !strings.Contains(se.Msg, "try again") {
					t.Fatalf("want a retryable failure, got state %+v, error %v", st, err)
				}
				if attempts.Load() < 2 {
					t.Fatal("lookup did not retry after the first rotation")
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/alice/app", nil)
				w := httptest.NewRecorder()
				reader.Handler().ServeHTTP(w, req)
				if w.Code != http.StatusServiceUnavailable {
					t.Fatalf("browser lookup: %d: %s", w.Code, w.Body)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Refs) != 1 || st.Refs[ref].OID != tip {
				t.Fatalf("client lost %s at %s: %+v", ref, tip, st.Refs)
			}
		})
	}
	t.Run("web routes", func(t *testing.T) {
		if err := r.gw.doCreateRepo(t.Context(), owner, "alice", "empty", org.Public); err != nil {
			t.Fatal(err)
		}
		var churn atomic.Bool
		streams := &resealOnLookup{Streams: r.s, before: "name/app", reseal: func(ctx context.Context) error {
			if churn.Load() {
				return reseal(ctx)
			}
			return nil
		}}
		reader := &Server{Streams: streams, Registry: r.gw.Registry, Key: r.gw.Key}
		srv := httptest.NewServer(reader.Handler())
		defer srv.Close()
		b := newBrowser(t, srv.URL)
		b.c.Timeout = 5 * time.Second
		if code, body := b.signIn(r.aliceK); code != http.StatusOK {
			t.Fatalf("sign-in: %d %s", code, body)
		}
		csrf := b.csrf("/-/new")
		wantCard := func(home, name, want string) {
			t.Helper()
			_, rest, found := strings.Cut(home, `<a class="card" href="/alice/`+name+`">`)
			card, _, closed := strings.Cut(rest, "</a>")
			if !found || !closed || !strings.Contains(card, want) || (want != "Empty" && strings.Contains(card, "Empty")) {
				t.Errorf("alice/%s card: want %q, got %q", name, want, card)
			}
		}
		wantCard(get(t, b, "/", http.StatusOK), "app", "Updated ")
		churn.Store(true)
		home := get(t, b, "/", http.StatusOK)
		wantCard(home, "app", "Temporarily unavailable")
		wantCard(home, "empty", "Empty")
		for action, fields := range map[string]url.Values{
			"settings/protect": {"csrf": {csrf}, "ref": {ref}, "on": {"1"}},
			"issues/new":       {"csrf": {csrf}, "title": {"New issue"}, "body": {"Details"}},
		} {
			code, body, _ := b.form("/alice/app/-/"+action, fields)
			if code != http.StatusServiceUnavailable || !strings.Contains(body, "try again") {
				t.Errorf("POST %s: want a retryable failure, got %d: %s", action, code, body)
			}
		}
		churn.Store(false)
		wantCard(get(t, b, "/", http.StatusOK), "app", "Updated ")
	})
}

// stuckScans blocks scans of the repository's values until ctx ends.
type stuckScans struct {
	store.Streams
	started chan struct{}
	once    atomic.Bool
}

func (s *stuckScans) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if string(prefix[:2]) == "r/" {
		if s.once.CompareAndSwap(false, true) {
			close(s.started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Streams.Scan(ctx, id, prefix)
}

// Review of #53: stopping ends the re-seals requests started and waits
// for them; none starts after.
func TestStopBackgroundEndsReSeals(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	removedFromBigRepo(t, r)
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	stuck := &stuckScans{Streams: r.s, started: make(chan struct{})}
	r.gw.Streams, r.gw.noBackground = stuck, false
	r.gw.rewriteLater(tg)
	<-stuck.started
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case <-r.gw.StopBackground():
	case <-sctx.Done():
		t.Fatalf("stop: %v", sctx.Err())
	}
	r.gw.Streams = r.s
	r.gw.rewriteLater(tg)
	done := make(chan struct{})
	go func() { r.gw.WaitBackground(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a re-seal started after the stop")
	}
	if e := epochs(t, r); e[1] == 0 {
		t.Fatalf("a re-seal ran after the stop: %v", e)
	}
}

// pausedDeletes holds each Delete, once started, until release closes:
// a delete in flight at the storage layer.
type pausedDeletes struct {
	store.Blobs
	started chan string
	release chan struct{}
}

func (p *pausedDeletes) Delete(ctx context.Context, id string) error {
	p.started <- id
	<-p.release
	return p.Blobs.Delete(ctx, id)
}

type pausedAgent struct {
	Agent
	p *pausedDeletes
}

func (a pausedAgent) Delete(ctx context.Context, id string) error { return a.p.Delete(ctx, id) }

// orphanPack stores a pack of a new commit with alice's key and records it
// as an orphan old enough to delete: its commit, pack and id.
func orphanPack(t *testing.T, r *rig) (string, *helper.PackFile, string) {
	t.Helper()
	ctx := context.Background()
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	id, _ := r.s.As(r.aliceS).Put(ctx, p.Path)
	rec := mustOrg(t, r, "alice")
	if err := r.s.Update(ctx, func(tx store.MultiTx) error { return org.Orphan(tx, *rec, id, 0) }); err != nil {
		t.Fatal(err)
	}
	return c1, p, id
}

// cleanupRival is a second admin on another gateway sharing the same KV.
// The returned function advances both clocks past the grace period.
func cleanupRival(t *testing.T, r *rig) (*Client, func()) {
	t.Helper()
	r.join("admin")
	now := time.Now().Truncate(time.Second)
	var aged atomic.Bool
	r.gw.Now = func() time.Time {
		if aged.Load() {
			return now.Add(15 * time.Second)
		}
		return now
	}
	r.gw.Grace = 10 * time.Second
	gw := &Server{
		Streams: r.s, Registry: r.gw.Registry, Principal: r.gw.Principal,
		Blobs: r.s, Ledger: r.s, Key: r.gw.Key, CacheDir: t.TempDir(),
		Grace: r.gw.Grace, Now: r.gw.Now,
	}
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	admin, err := NewClient(srv.URL, r.bobS, r.alice.Name(), r.s.As(r.bobS))
	if err != nil {
		t.Fatal(err)
	}
	return admin, func() { aged.Store(true) }
}

// An expired grace period does not hand an in-flight delete to a second
// cleanup. Only after the first finishes can the same bytes be published.
func TestDeleteInFlightHoldsOffPush(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(map[bool]string{false: "maintenance", true: "admin"}[admin], func(t *testing.T) {
			r := newRig(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if !admin {
				r.maintenance()
			}
			rival, age := cleanupRival(t, r)
			if err := r.alice.Create(ctx, "public"); err != nil {
				t.Fatal(err)
			}
			c1, p, id := orphanPack(t, r)
			tg, _ := r.gw.resolve(ctx, "alice", "app")
			paused := &pausedDeletes{started: make(chan string, 1), release: make(chan struct{})}
			unblock := sync.OnceFunc(func() { close(paused.release) })
			done := make(chan error, 1)
			var clean func() error
			if admin {
				paused.Blobs = r.alice.Uploads
				r.alice.Uploads = paused
				clean = func() error {
					_, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
					return err
				}
			} else {
				if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
					t.Fatal(err)
				}
				agent, _, _ := r.gw.agent(ctx, mustOrg(t, r, "alice"))
				paused.Blobs = agent
				clean = func() error {
					_, err := r.gw.sweep(ctx, tg, pausedAgent{agent, paused})
					return err
				}
			}
			go func() {
				defer close(done)
				done <- clean()
			}()
			defer func() {
				unblock()
				<-done
			}()
			select {
			case got := <-paused.started:
				if got != id {
					t.Fatalf("deleting %s, want %s", got, id)
				}
			case err := <-done:
				t.Fatalf("cleanup returned before deleting: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			age()
			if _, err := rival.AdminRepack(ctx, false, true, io.Discard); err == nil || !strings.Contains(err.Error(), "claimed by an earlier cleanup") {
				t.Fatalf("second admin did not report the in-flight deletion: %v", err)
			}
			update := repo.RefUpdate{Name: "refs/heads/main", New: c1}
			wantRefused(t, r.push(rival, p, update), "being cleaned up")
			unblock()
			if err := <-done; err != nil {
				t.Fatalf("cleanup: %v", err)
			}
			if got := r.push(rival, p, update); got != "" {
				t.Fatalf("push after the cleanup: %s", got)
			}
			var b bytes.Buffer
			if err := rival.GetPack(ctx, id, &b); err != nil || !bytes.HasPrefix(b.Bytes(), []byte("PACK")) {
				t.Fatalf("the published pack: %v", err)
			}
		})
	}
}

type cleanupTransport func(*http.Request) (*http.Response, error)

func (f cleanupTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCompletedDeleteKeepsNewlyUploadedOrphan(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	r.maintenance()
	rival, age := cleanupRival(t, r)
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	c1, p, id := orphanPack(t, r)
	update := repo.RefUpdate{Name: "refs/heads/main", New: c1}
	var reuploaded bool
	r.alice.http.Transport = cleanupTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == r.alice.repoPath("/forget") {
			gone(t, r.s, id)
			age()
			wantRefused(t, r.push(rival, p, update), "being cleaned up")
			if err := r.gw.Maintain(ctx, 2); err != nil {
				t.Fatal(err)
			}
			reuploaded = true
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	if _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); err != nil || !reuploaded {
		t.Fatalf("finish the successful deletion after reupload: %v (reuploaded %v)", err, reuploaded)
	}
	orphans, err := org.Orphans(ctx, r.s, *mustOrg(t, r, "alice"))
	if err != nil || orphans[id] != r.gw.now().Unix() {
		t.Fatalf("the new orphan record was lost: %v %v", orphans, err)
	}
	if up, err := r.s.Uploaders(ctx, id); err != nil || !slices.Contains(up, addrOf(r.bobS)) {
		t.Fatalf("the new upload was lost: %v %v", up, err)
	}
	if got := r.push(rival, p, update); got != "" {
		t.Fatalf("push after the cleanup: %s", got)
	}
	var b bytes.Buffer
	if err := rival.GetPack(ctx, id, &b); err != nil || !bytes.HasPrefix(b.Bytes(), []byte("PACK")) {
		t.Fatalf("the republished pack: %v", err)
	}
}

// A response that lists reservations can arrive after they were taken
// over, cleaned up and republished. It cannot authorize a storage call.
func TestDelayedCleanupResponseCannotDeleteRepublishedPack(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(map[bool]string{false: "due", true: "prepared-commit"}[prepared], func(t *testing.T) {
			r := newRig(t)
			ctx := t.Context()
			rival, age := cleanupRival(t, r)
			if err := r.alice.Create(ctx, "public"); err != nil {
				t.Fatal(err)
			}
			if prepared {
				r.pushes(r.alice, 2)
			}
			c1, p, id := orphanPack(t, r)
			checkPack := func() {
				t.Helper()
				var b bytes.Buffer
				if err := rival.GetPack(ctx, id, &b); err != nil || !bytes.HasPrefix(b.Bytes(), []byte("PACK")) {
					t.Fatalf("the republished pack: %v", err)
				}
			}
			var delayed bool
			r.alice.http.Transport = cleanupTransport(func(req *http.Request) (*http.Response, error) {
				resp, err := http.DefaultTransport.RoundTrip(req)
				claims := req.URL.Path == r.alice.repoPath("/due")
				if prepared {
					claims = req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, r.alice.repoPath("/repack/"))
				}
				if err != nil || !claims || resp.StatusCode != http.StatusOK {
					return resp, err
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					return nil, err
				}
				var held RepackResponse
				if err := json.Unmarshal(body, &held); err != nil || !slices.Contains(held.Due, id) {
					t.Fatalf("the delayed response did not claim %s: %+v %v", id, held, err)
				}
				delayed = true
				age()
				if _, err := rival.AdminRepack(ctx, false, true, io.Discard); err != nil {
					t.Fatalf("take over the unstarted deletion: %v", err)
				}
				gone(t, r.s, id)
				if got := r.push(rival, p, repo.RefUpdate{Name: "refs/heads/restored", New: c1}); got != "" {
					t.Fatalf("republish: %s", got)
				}
				checkPack()
				resp.Body = io.NopCloser(bytes.NewReader(body))
				return resp, nil
			})
			result, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
			var cleanup *CleanupError
			if !delayed || result == nil || !errors.As(err, &cleanup) || !strings.Contains(err.Error(), "deletion claim") {
				t.Fatalf("did not report the stale reservation: delayed %v, result %+v, error %v", delayed, result, err)
			}
			checkPack()
		})
	}
}

func TestCleanupStartsFreshClaimWithShortGrace(t *testing.T) {
	for _, grace := range []time.Duration{time.Second, time.Nanosecond} {
		t.Run(grace.String(), func(t *testing.T) {
			r := newRig(t)
			ctx := t.Context()
			now := time.Now().Truncate(time.Second).Add(800 * time.Millisecond)
			r.gw.Now = func() time.Time { return now }
			r.gw.Grace = grace
			if err := r.alice.Create(ctx, "public"); err != nil {
				t.Fatal(err)
			}
			_, _, id := orphanPack(t, r)
			if _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); err != nil {
				t.Fatalf("cleanup with a fresh claim: %v", err)
			}
			gone(t, r.s, id)
		})
	}
}

// Review of #51: an unconfirmed delete remains claimed and visible as
// pending, even after the grace period.
func TestCleanupRetryReportsPending(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	r.gw.Now = func() time.Time { return now }
	r.gw.Grace = 10 * time.Second
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	oid, pack, id := orphanPack(t, r)
	up := r.alice.Uploads
	r.alice.Uploads = failingDeletes{up}
	_, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "stays claimed") {
		t.Fatalf("first cleanup: %v", err)
	}
	r.alice.Uploads = up
	_, err = r.alice.AdminRepack(ctx, false, true, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "claimed by an earlier cleanup") {
		t.Fatalf("a retry at once: %v", err)
	}
	for range 4 {
		now = now.Add(9 * time.Second)
		wantRefused(t, r.push(r.alice, pack, repo.RefUpdate{Name: "refs/heads/main", New: oid}), "being cleaned up")
		var cleanup *CleanupError
		res, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
		if res == nil || !errors.As(err, &cleanup) || !strings.Contains(err.Error(), "claimed by an earlier cleanup") {
			t.Fatalf("refreshing an orphan must not hide its claim: %+v %v", res, err)
		}
	}
	if up, err := r.s.Uploaders(ctx, id); err != nil || !slices.Contains(up, addrOf(r.aliceS)) {
		t.Fatalf("the claimed pack's uploaders: %v %v", up, err)
	}
}

type failingDeletes struct{ store.Blobs }

func (failingDeletes) Delete(context.Context, string) error { return errors.New("relayer down") }

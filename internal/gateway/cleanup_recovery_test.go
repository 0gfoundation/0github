package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

func TestRecoverInterruptedDelete(t *testing.T) {
	for _, source := range []string{"maintenance", "lost-admin-start-response", "mark-only", "legacy"} {
		t.Run(source, func(t *testing.T) {
			r := newRig(t)
			ctx := t.Context()
			now := time.Now().Truncate(time.Second)
			var clockOffset atomic.Int64
			r.gw.Now = func() time.Time { return now.Add(time.Duration(clockOffset.Load())) }
			r.gw.Grace = 10 * time.Second
			if err := r.alice.Create(ctx, "public"); err != nil {
				t.Fatal(err)
			}
			c1, p, id := orphanPack(t, r)
			rec := mustOrg(t, r, "alice")
			ref := repo.RefUpdate{Name: "refs/heads/main", New: c1}
			switch source {
			case "maintenance":
				tg, err := r.gw.resolve(ctx, "alice", "app")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.gw.sweep(ctx, tg, failingAgent{}); err == nil || !strings.Contains(err.Error(), "left claimed") {
					t.Fatalf("interrupted maintenance: %v", err)
				}
			case "lost-admin-start-response":
				r.alice.http.Transport = cleanupTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := http.DefaultTransport.RoundTrip(req)
					if err == nil && resp.StatusCode == http.StatusOK && req.URL.Path == r.alice.repoPath("/start-delete") {
						resp.Body.Close()
						return nil, errors.New("start response lost")
					}
					return resp, err
				})
				if _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); err == nil || !strings.Contains(err.Error(), "start response lost") {
					t.Fatalf("interrupted admin cleanup: %v", err)
				}
				r.alice.http.Transport = nil
				// The refused upload updates the mark to started_orphan.
				wantRefused(t, r.push(r.alice, p, ref), "being cleaned up")
			case "mark-only", "legacy":
				// An older gateway could partially forget the pack.
				if err := r.s.Update(ctx, func(tx store.MultiTx) error {
					if err := tx.Delete(rec.Stream, []byte("orphan/"+id)); err != nil {
						return err
					}
					at := now.Add(-time.Hour)
					mark := (deletion{at, newAttempt(), deletionStarted}).value()
					if source == "legacy" {
						mark = []byte(fmt.Sprintf("%d-%s", at.Unix(), newAttempt()))
					}
					return tx.Put(rec.Stream, []byte(deletingPrefix+id), mark)
				}); err != nil {
					t.Fatal(err)
				}
			}

			clockOffset.Store(int64(time.Minute))
			before, err := org.Orphans(ctx, r.s, *rec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.alice.AdminRepack(ctx, false, false, io.Discard); err != nil {
				t.Fatalf("-no-sweep must ignore the claim: %v", err)
			}
			res, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
			if source == "mark-only" || source == "legacy" {
				if err != nil || res == nil {
					t.Fatalf("a claim with no related record should not affect the repack: %+v %v", res, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "claimed by an earlier cleanup") {
				t.Fatalf("the interrupted orphan deletion should still be pending: %v", err)
			}
			// A fresh operator process knows the site and pack but no attempt token.
			operator := &Server{Streams: r.s, Registry: r.gw.Registry, Now: r.gw.Now}
			if ids, err := operator.RecoverableDeletes(ctx, "alice"); err != nil || !slices.Equal(ids, []string{id}) {
				t.Fatalf("interrupted claim missing from recovery list: %v %v", ids, err)
			}
			expected, err := operator.RecoverDelete(ctx, "alice", id, "")
			if err != nil || expected == "" {
				t.Fatalf("inspect: %q %v", expected, err)
			}
			if _, err := operator.RecoverDelete(ctx, "alice", id, expected); err != nil {
				t.Fatalf("recover: %v", err)
			}
			after, err := org.Orphans(ctx, r.s, *rec)
			wantTime, hadOrphan := before[id]
			if !hadOrphan {
				wantTime = r.gw.now().Unix()
			}
			if at, found := after[id]; err != nil || !found || at != wantTime {
				t.Fatalf("orphan after recovery: %v %v (want %d)", after, err, wantTime)
			}
			if uploaders, err := r.s.Uploaders(ctx, id); err != nil || len(uploaders) == 0 {
				t.Fatalf("recovery deleted storage: %v %v", uploaders, err)
			}
			clockOffset.Store(int64(2 * time.Minute))
			if _, err := r.alice.AdminRepack(ctx, false, true, io.Discard); err != nil {
				t.Fatalf("retry cleanup: %v", err)
			}
			gone(t, r.s, id)
			if err := r.push(r.alice, p, ref); err != "" {
				t.Fatalf("publish after recovery: %s", err)
			}
			var pack bytes.Buffer
			if err := r.alice.GetPack(ctx, id, &pack); err != nil || !bytes.HasPrefix(pack.Bytes(), []byte("PACK")) {
				t.Fatalf("republished pack: %v", err)
			}
		})
	}
}

type hookedCleanupAgent struct {
	Agent
	delete func(context.Context, string) error
}

func (a hookedCleanupAgent) Delete(ctx context.Context, id string) error { return a.delete(ctx, id) }

func TestMaintenanceRetriesFailedDeleteWithoutReleasingClaim(t *testing.T) {
	for _, reupload := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry-once", true: "preserve-reupload"}[reupload], func(t *testing.T) {
			r := newRig(t)
			ctx := t.Context()
			r.maintenance()
			if err := r.alice.Create(ctx, "public"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
				t.Fatal(err)
			}
			oid, pack, id := orphanPack(t, r)
			rec := mustOrg(t, r, "alice")
			target, err := r.gw.resolve(ctx, "alice", "app")
			if err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			r.gw.Log = &log
			as := r.gw.As
			failure := errors.New("relayer down")
			var calls int
			var beforeRetry, attempt string
			r.gw.As = func(key *ecdsa.PrivateKey) (Agent, error) {
				agent, err := as(key)
				if err != nil {
					return nil, err
				}
				return hookedCleanupAgent{agent, func(ctx context.Context, deleting string) error {
					calls++
					if deleting != id {
						t.Fatalf("unexpected deletion of %s", deleting)
					}
					if calls == 1 {
						return failure
					}
					if calls != 2 || reupload {
						t.Fatalf("unexpected retry %d", calls)
					}
					if err := r.gw.forget(ctx, target, []string{id}, attempt); err == nil {
						t.Fatal("late acknowledgement released an active retry")
					}
					if _, err := r.gw.RecoverDelete(ctx, "alice", id, beforeRetry); err == nil || !strings.Contains(err.Error(), "changed") {
						t.Fatalf("a recovery inspected before the retry must not release it: %v", err)
					}
					return agent.Delete(ctx, deleting)
				}}, nil
			}

			if err := r.gw.Maintain(ctx, 2); !errors.Is(err, failure) || calls != 1 {
				t.Fatalf("first pass: %v, %d delete calls", err, calls)
			}
			if !strings.Contains(log.String(), "1 started or legacy deletion claim(s) still pending") {
				t.Fatalf("no pending claim in maintenance summary: %s", log.String())
			}
			beforeRetry, err = r.gw.RecoverDelete(ctx, "alice", id, "")
			if err != nil {
				t.Fatal(err)
			}
			mark, found, err := r.s.Read(ctx, rec.Stream, []byte(deletingPrefix+id))
			if err != nil || !found {
				t.Fatalf("missing claim: %q %v", mark, err)
			}
			attempt = claimOf(mark).attempt

			ref := repo.RefUpdate{Name: "refs/heads/main", New: oid}
			if reupload {
				wantRefused(t, r.push(r.alice, pack, ref), "being cleaned up")
			}
			for range 3 {
				if err := r.gw.Maintain(ctx, 2); err != nil {
					t.Fatal(err)
				}
			}
			if reupload {
				if calls != 1 {
					t.Fatalf("retried a pack with a new orphan: %d calls", calls)
				}
				if up, err := r.s.Uploaders(ctx, id); err != nil || len(up) == 0 {
					t.Fatalf("reupload was lost: %v %v", up, err)
				}
			} else {
				if calls != 2 {
					t.Fatalf("expected exactly one retry: %d calls", calls)
				}
				gone(t, r.s, id)
				wantRefused(t, r.push(r.alice, pack, ref), "being cleaned up")
			}
			current, err := r.gw.RecoverDelete(ctx, "alice", id, "")
			if err != nil {
				t.Fatalf("maintenance released the claim: %v", err)
			}
			if _, err := r.gw.RecoverDelete(ctx, "alice", id, current); err != nil {
				t.Fatal(err)
			}
			if got := r.push(r.alice, pack, ref); got != "" {
				t.Fatalf("publish after manual recovery: %s", got)
			}
		})
	}
}

func TestRecoverDeleteRefusesUnsafeTargets(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	_, _, id := orphanPack(t, r)
	rec := mustOrg(t, r, "alice")
	mark := deletion{r.gw.now(), newAttempt(), deletionStarted}
	setMark := func(id string, value []byte) {
		t.Helper()
		if err := r.s.Update(ctx, func(tx store.MultiTx) error {
			return tx.Put(rec.Stream, []byte(deletingPrefix+id), value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	inspect := func() string {
		t.Helper()
		got, err := r.gw.RecoverDelete(ctx, "alice", id, "")
		if err != nil || got == "" {
			t.Fatalf("inspect: %q %v", got, err)
		}
		return got
	}
	refuse := func(id, expected, reason string, unchanged []byte) {
		t.Helper()
		if _, err := r.gw.RecoverDelete(ctx, "alice", id, expected); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("recover: %v, want %q", err, reason)
		}
		got, found, err := r.s.Read(ctx, rec.Stream, []byte(deletingPrefix+id))
		if err != nil || !found || !bytes.Equal(got, unchanged) {
			t.Fatalf("deletion claim changed: %q %v", got, err)
		}
	}
	setMark(id, mark.value())
	old := inspect()
	otherID := strings.Repeat("f", 64)
	setMark(otherID, mark.value())
	refuse(otherID, old, "changed", mark.value())

	mark.attempt = newAttempt()
	setMark(id, mark.value())
	refuse(id, old, "changed", mark.value())
	current := inspect()

	other, err := NewClient(r.srv.URL, r.aliceS, "alice/other", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	target, err := r.gw.resolve(ctx, "alice", "other")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy inconsistency: another repository already uses it.
	if err := target.rp.ReplacePacks(ctx, nil, nil, &repo.PackEntry{ID: id}, false); err != nil {
		t.Fatal(err)
	}
	refuse(id, current, "is live", mark.value())

	reserved := deletion{mark.at, mark.attempt, deletionReserved}
	for _, invalid := range [][]byte{reserved.value(), []byte("1234567890-not-a-legacy-attempt")} {
		setMark(id, invalid)
		refuse(id, "", "no recognized started or legacy", invalid)
	}
}

func TestRecoverDeleteFencesOldUploadCheck(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	c1, p, id := orphanPack(t, r)
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	attempt := newAttempt()
	if claimed, err := r.gw.claim(ctx, tg, []string{id}, attempt); err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if started, err := r.gw.startDelete(ctx, tg, id, attempt); err != nil || !started {
		t.Fatalf("start deletion: %v %v", started, err)
	}
	expected, err := r.gw.RecoverDelete(ctx, "alice", id, "")
	if err != nil || expected == "" {
		t.Fatalf("inspect: %q %v", expected, err)
	}
	r.gw.Ledger = &hookLedger{Ledger: r.s, fn: func(id string) {
		// The original operation completed after the upload was checked.
		if err := r.alice.Uploads.Delete(ctx, id); err != nil {
			t.Error(err)
			return
		}
		if _, err := r.gw.RecoverDelete(ctx, "alice", id, expected); err != nil {
			t.Error(err)
		}
	}}
	ref := repo.RefUpdate{Name: "refs/heads/main", New: c1}
	wantRefused(t, r.push(r.alice, p, ref), "cleaned up while you pushed")
	if err := r.push(r.alice, p, ref); err != "" {
		t.Fatalf("fresh push after recovery: %s", err)
	}
}

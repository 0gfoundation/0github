package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Follow-ups on the review of #74-#80.

// #43: a client sends a lease only to a gateway that enforces it; against
// an older one, the leased update is refused, not weakened to a force.
func TestLeaseRefusedByOlderGateway(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	r.gw.olderGateway = true
	r.alice.state = nil
	st, _ := r.alice.Load(ctx)
	c2 := r.commit("f", "2\n")
	res, _, err := r.alice.Push(ctx, st.Gen, r.pack([]string{c2}, []string{c1}), []repo.RefUpdate{
		{Name: "refs/heads/main", Old: c1, New: c2, Force: true, Lease: true},
		{Name: "refs/heads/other", New: c2},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, x := range res {
		got[x.Name] = x.Err
	}
	if !strings.Contains(got["refs/heads/main"], "cannot enforce --force-with-lease") || got["refs/heads/other"] != "" {
		t.Fatalf("results: %v", got)
	}
	if st, _ := r.alice.Load(ctx); st.Refs["refs/heads/main"].OID != c1 {
		t.Fatal("main moved under a lease the gateway could not enforce")
	}
}

// #51: with the maintenance key the gateway commits the merged pack
// itself; a failure listing what is due afterwards is the cleanup's, and
// the committed result is returned with it.
func TestDueFailureKeepsCommittedRepack(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.alice.Create(ctx, "public")
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	r.pushes(r.alice, 2)
	r.gw.Streams = failingOrphanScans{r.s}
	res, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
	var ce *CleanupError
	if !errors.As(err, &ce) || res == nil || res.Pack == nil {
		t.Fatalf("AdminRepack: %+v %v", res, err)
	}
	wantPacks(t, r, res.Pack.ID)
}

// #57: a repository named before the stricter names (pack, ref...) stays
// reachable on the web; such a name cannot be created any more.
func TestOldReservedNameStaysReachable(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	tip := r.file("f", "x\n", "x")
	r.pushRefs(map[string]string{"refs/heads/main": tip})
	rec := mustOrg(t, r, "alice")
	// Rename alice/app to alice/pack, as an older gateway allowed.
	err := r.s.Update(ctx, func(tx store.MultiTx) error {
		id, _, err := tx.Get(ctx, rec.Stream, []byte("name/app"))
		if err != nil {
			return err
		}
		var rid string
		json.Unmarshal(id, &rid)
		b, _, _ := tx.Get(ctx, rec.Stream, []byte("repo/"+rid))
		var rr org.RepoRec
		json.Unmarshal(b, &rr)
		rr.Name = "pack"
		tx.Delete(rec.Stream, []byte("name/app"))
		tx.Put(rec.Stream, []byte("name/pack"), id)
		nb, _ := json.Marshal(rr)
		return tx.Put(rec.Stream, []byte("repo/"+rid), nb)
	})
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, r.srv.URL)
	if got := get(t, b, "/alice/pack/-/raw/main/f", 200); got != "x\n" {
		t.Fatalf("raw file of alice/pack: %q", got)
	}
	cid := addrOf(r.aliceK)
	if err := r.gw.doCreateRepo(ctx, caller{Signer: cid, User: cid}, "alice", "ref", "public"); err == nil {
		t.Fatal("created a repository named ref")
	}
}

// #70: the organization API refuses the site's reserved names too.
func TestOrgAPIRefusesReservedNames(t *testing.T) {
	r := newRig(t)
	cid := addrOf(r.bobK)
	for _, name := range []string{"install.sh", "v1", "pack"} {
		err := r.gw.doCreateOrg(context.Background(), caller{Signer: cid, User: cid}, CreateOrgRequest{Name: name, Link: Link{Org: name}})
		if err == nil || statusOf(err) != 400 {
			t.Fatalf("org %s: %v", name, err)
		}
	}
}

// #72: the sign-in page's script falls back to the page's return path for
// a wallet button without its own (the header's).
func TestHeaderWalletButtonKeepsReturn(t *testing.T) {
	w := newWebRig(t)
	_, body := newBrowser(t, w.srv.URL).get("/-/signin?return=%2F-%2Fnew")
	wantIn(t, body, `new URLSearchParams(location.search).get("return")`, `data-return="/-/new"`)
}

// countingUploads counts the packs put through it.
type countingUploads struct {
	store.Blobs
	puts *atomic.Int32
}

func (c countingUploads) Put(ctx context.Context, path string) (string, error) {
	c.puts.Add(1)
	return c.Blobs.Put(ctx, path)
}

// Review of #43: a push refused whole for a lease the gateway cannot
// enforce uploads nothing (no gateway hears of it, to record an orphan).
func TestRefusedLeaseUploadsNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.gw.olderGateway = true
	r.alice.state = nil
	var puts atomic.Int32
	r.alice.Uploads = countingUploads{r.alice.Uploads, &puts}
	c1 := r.commit("f", "1\n")
	res, _, err := r.alice.Push(ctx, 0, r.pack([]string{c1}, nil), []repo.RefUpdate{{Name: "refs/heads/main", New: c1, Lease: true}})
	if err != nil || len(res) != 1 || !strings.Contains(res[0].Err, "cannot enforce") {
		t.Fatalf("push: %+v %v", res, err)
	}
	if n := puts.Load(); n != 0 {
		t.Fatalf("%d upload(s) for a push refused whole", n)
	}
}

package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/helper"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

// The rig stands in for 0G with a local store: the gateway's key belongs
// to the operator's account, and its KV principal "gw" writes the
// registry. Alice owns the organization "alice", whose account pays for
// it; Bob has a storage key of that account too, but is a member only once
// a test makes him one. aliceK and bobK are their wallets (their 0github
// identities); aliceS and bobS their storage keys.
type rig struct {
	t        *testing.T
	s        *local.Store
	storeDir string
	gw       *Server
	srv      *httptest.Server
	src      string // a working repository the pushes are built from
	g        *gitx.Git
	alice    *Client // as alice's storage key
	bob      *Client // as bob's storage key
	aliceK   *ecdsa.PrivateKey
	bobK     *ecdsa.PrivateKey
	aliceS   *ecdsa.PrivateKey
	bobS     *ecdsa.PrivateKey
}

const orgAccount = "acct-alice-org"

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := context.Background()
	storeDir := t.TempDir()
	s, err := local.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	gk, _ := crypto.GenerateKey()
	s.RegisterKey(addrOf(gk), "acct-operator", "gw")
	reg, err := s.As(gk).CreateStream(ctx, "0github-registry")
	if err != nil {
		t.Fatal(err)
	}
	gw := &Server{Streams: s, Registry: reg, Principal: "gw", Blobs: s, Ledger: s, Key: gk, CacheDir: t.TempDir()}
	t.Cleanup(gw.WaitBackground) // background re-seals finish before the store goes
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	r := &rig{t: t, s: s, storeDir: storeDir, gw: gw, srv: srv, src: t.TempDir()}
	r.aliceK, _ = crypto.GenerateKey()
	r.bobK, _ = crypto.GenerateKey()
	r.aliceS, _ = crypto.GenerateKey()
	r.bobS, _ = crypto.GenerateKey()
	s.RegisterKey(addrOf(r.aliceS), orgAccount, "p-alice")
	s.RegisterKey(addrOf(r.bobS), orgAccount, "p-bob")
	r.createOrg("alice", r.aliceK, r.aliceS)
	r.alice, _ = NewClient(srv.URL, r.aliceS, "alice/app", s.As(r.aliceS))
	r.bob, _ = NewClient(srv.URL, r.bobS, "alice/app", s.As(r.bobS))
	r.git("init", "-q", "-b", "main")
	r.g = &gitx.Git{Dir: filepath.Join(r.src, ".git")}
	return r
}

func addrOf(k *ecdsa.PrivateKey) string { return crypto.PubkeyToAddress(k.PublicKey).Hex() }

// wallet is a gateway client signing as a wallet.
func (r *rig) wallet(k *ecdsa.PrivateKey) *Gateway {
	g, err := NewGateway(r.srv.URL, k)
	if err != nil {
		r.t.Fatal(err)
	}
	return g
}

// createOrg does what `0git org create` does.
func (r *rig) createOrg(name string, wallet, storage *ecdsa.PrivateKey) error {
	ctx := context.Background()
	admin := r.s.As(storage)
	stream, err := admin.CreateStream(ctx, "0github")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := admin.GrantWriter(ctx, stream, "gw"); err != nil {
		r.t.Fatal(err)
	}
	l, err := MakeLink(name, wallet, storage, admin, time.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	return r.wallet(wallet).CreateOrg(ctx, CreateOrgRequest{Name: name, Stream: stream, Link: l})
}

// join makes bob a member of alice's organization and links his key.
func (r *rig) join(role string) {
	r.t.Helper()
	ctx := context.Background()
	if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), role); err != nil {
		r.t.Fatal(err)
	}
	l, _ := MakeLink("alice", r.bobK, r.bobS, r.s.As(r.bobS), time.Now())
	if err := r.wallet(r.bobK).LinkKey(ctx, l); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) git(args ...string) string {
	r.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = r.src
	c.Env = fixtureGitEnv()
	out, err := c.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func fixtureGitEnv() []string {
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	return append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
}

func (r *rig) commit(file, content string) string {
	r.t.Helper()
	os.WriteFile(filepath.Join(r.src, file), []byte(content), 0o644)
	r.git("add", file)
	r.git("commit", "-qm", file)
	return r.git("rev-parse", "HEAD")
}

// pack builds a pack of wants beyond haves; nil when empty.
func (r *rig) pack(wants, haves []string) *helper.PackFile {
	r.t.Helper()
	path := filepath.Join(r.t.TempDir(), "p.pack")
	n, err := r.g.PackObjects(path, wants, haves)
	if err != nil {
		r.t.Fatal(err)
	}
	if n == 0 {
		return nil
	}
	sum, size, _ := helper.FileSHA256(path)
	return &helper.PackFile{Path: path, Size: size, Objects: n, SHA256: sum}
}

// push pushes one ref with c, returning its outcome ("" is success).
func (r *rig) push(c *Client, pack *helper.PackFile, u repo.RefUpdate) string {
	r.t.Helper()
	st, err := c.Load(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	res, _, err := c.Push(context.Background(), st.Gen, pack, []repo.RefUpdate{u})
	if err != nil {
		return err.Error()
	}
	return res[0].Err
}

func wantRefused(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("got %q, want a refusal containing %q", got, want)
	}
}

func TestPushNeedsRepoAndMembership(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c1 := r.commit("f", "1\n")
	wantRefused(t, r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}), "no such repository")
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	// Bob's key is the organization account's, but he is not a member.
	wantRefused(t, r.push(r.bob, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}), "permission denied")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("owner push: %s", got)
	}
	// Bob cannot make himself a member.
	if err := r.wallet(r.bobK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "member"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("self-add: %v", err)
	}
	r.join("member")
	c2 := r.commit("f", "2\n")
	if got := r.push(r.bob, r.pack([]string{c2}, []string{c1}), repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}); got != "" {
		t.Fatalf("member push: %s", got)
	}
	st, _ := r.alice.Load(ctx)
	e := st.Refs["refs/heads/main"]
	if e.OID != c2 || e.Update == nil || e.Update.Signer != addrOf(r.bobS) || e.Update.Verify("alice/app", "refs/heads/main", c2) != nil {
		t.Fatalf("ref entry does not carry bob's verifiable statement: %+v", e)
	}
	last := st.Packs[len(st.Packs)-1]
	if last.Pusher != addrOf(r.bobK) {
		t.Fatalf("pack pusher: %+v", last)
	}
	// The pack is the organization account's file, created by bob's key.
	if up, _ := r.s.Uploaders(ctx, last.ID); len(up) != 1 || up[0] != addrOf(r.bobS) {
		t.Fatalf("uploaders of bob's pack: %v", up)
	}
}

// The gateway records only a pack the pushing key uploaded itself.
// Maintenance marks a pack for deletion in the transaction that checks it
// is live nowhere, and a push that would record a marked pack is refused:
// a pack cannot become live between the check and the delete (#15).
func TestDeletionClaimFencesPushes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	p := r.pack([]string{c1}, nil)
	id, err := r.s.As(r.aliceS).Put(ctx, p.Path)
	if err != nil {
		t.Fatal(err)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 1 {
		t.Fatalf("claim: %v %v", got, err)
	}
	wantRefused(t, r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}), "being cleaned up")

	// Once released (its deletion failed, say), the push lands, and the
	// pack, live now, is not claimed again.
	if err := r.gw.unclaim(ctx, tg, []string{id}); err != nil {
		t.Fatal(err)
	}
	if got := r.push(r.alice, p, repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	if got, err := r.gw.claimIDs(ctx, tg, []string{id}); err != nil || len(got) != 0 {
		t.Fatalf("a live pack was claimed: %v %v", got, err)
	}
}

// A mirror whose seen file claims packs it does not hold (as an older
// version could record for a pruned repack) downloads every pack again
// rather than miss a ref's commit (#16).
func TestMirrorRecoversFromStaleSeen(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	packs, _ := filepath.Glob(filepath.Join(r.gw.mirrorDir(tg), "objects", "pack", "*"))
	for _, p := range packs {
		os.Remove(p)
	}
	st, _ := tg.rp.Load(ctx)
	g, _, err := r.gw.mirror(ctx, tg, st)
	if err != nil || !g.Has(c1) {
		t.Fatalf("mirror after a stale seen file: %v", err)
	}
}

func TestMirrorRepairsDamagedIndexes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	r.pushes(r.alice, 1)
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	mirror := func(t *testing.T) *gitx.Git {
		t.Helper()
		st, err := tg.rp.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		g, _, err := r.gw.mirror(ctx, tg, st)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	packs, err := mirror(t).Packs()
	if err != nil || len(packs) != 1 {
		t.Fatalf("parent's pack: %v %v", packs, err)
	}
	parent := packs[0]
	originalPack, err := os.ReadFile(parent)
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.TrimSuffix(parent, ".pack") + ".idx"
	original, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}

	tip := r.pushes(r.alice, 1)[0]
	g := mirror(t)
	packs, err = g.Packs()
	if err != nil || len(packs) != 2 {
		t.Fatalf("separate parent and child packs: %v %v", packs, err)
	}
	var other []byte
	for _, p := range packs {
		if p != parent {
			other, err = os.ReadFile(strings.TrimSuffix(p, ".pack") + ".idx")
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	refs := map[string]string{
		"refs/0g/connected/keep":   tip,
		"refs/0g/connected/" + tip: tip, // a mark left by an older gateway
		"refs/heads/local":         tip,
	}
	if err := g.SetRefs(refs); err != nil {
		t.Fatal(err)
	}
	changed := func(b []byte, offset int) []byte {
		b = bytes.Clone(b)
		b[offset] ^= 1
		return b
	}
	for _, tc := range []struct {
		name, path string
		data, want []byte
	}{
		{"index header only", idx, original[:8], original},
		{"valid index of a different pack", idx, other, original},
		{"index with same size and mtime but a changed OID", idx, changed(original, 8+256*4), original},
		{"changed index checksum only", idx, changed(original, len(original)-1), original},
		{"pack header only", parent, originalPack[:12], originalPack},
		{"wrong pack trailer", parent, changed(originalPack, len(originalPack)-1), originalPack},
		{"missing live index", idx, nil, original},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := os.Stat(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.data == nil {
				if err := os.Remove(tc.path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Chmod(tc.path, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tc.path, tc.data, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(tc.path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			g := mirror(t)
			if got, err := os.ReadFile(tc.path); err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("mirror did not restore %s: %d bytes, %v", filepath.Base(tc.path), len(got), err)
			}
			if got, err := g.Output("rev-list", "--count", tip); err != nil || got != "2" {
				t.Fatalf("repaired mirror cannot walk both commits: %s %v", got, err)
			}
			for ref, want := range refs {
				if got, err := g.Resolve(ref); err != nil || got != want {
					t.Fatalf("mirror changed the ref %s: %s %v", ref, got, err)
				}
			}
		})
	}
	t.Run("retired index may stay missing", func(t *testing.T) {
		if _, err := r.alice.AdminRepack(ctx, false, false, io.Discard); err != nil {
			t.Fatal(err)
		}
		st, err := tg.rp.Load(ctx)
		if err != nil || len(st.Packs) != 1 {
			t.Fatalf("repack did not replace the two live packs: %+v %v", st, err)
		}
		if err := os.Remove(idx); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		g := mirror(t)
		if _, err := g.Output("rev-list", "--objects", "--quiet", tip); err != nil {
			t.Fatalf("mirror cannot walk the tip's history after downloading the live repack: %v", err)
		}
	})
}

func TestPackMustBeThePushers(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.join("member")
	c1 := r.commit("f", "1\n")
	pack := r.pack([]string{c1}, nil)

	// Bob claims a pack only another account holds: 0G shows a file's
	// uploader only to its own account, so the organization's account is
	// what is checked.
	carolS, _ := crypto.GenerateKey()
	r.s.RegisterKey(addrOf(carolS), "acct-carol", "p-carol")
	id, _ := r.s.As(carolS).Put(ctx, pack.Path)
	r.bob.Load(ctx)
	signed, _ := repo.NewSigner(r.bobS).Sign(repo.Update{Repo: "alice/app", Ref: "refs/heads/main", New: c1, Pack: pack.SHA256, Time: time.Now().Unix()})
	_, err := r.bob.pushRequest(ctx, PushRequest{Pack: id, Updates: []WireUpdate{{Ref: "refs/heads/main", New: c1, Signed: signed}}}, pack.Path)
	if err == nil || !strings.Contains(err.Error(), "not a published file of alice's 0G account") {
		t.Fatalf("another account's upload: %v", err)
	}
	// Bob names one id and sends other bytes.
	other := r.pack([]string{r.commit("g", "x\n")}, nil)
	_, err = r.bob.pushRequest(ctx, PushRequest{Pack: id, Updates: []WireUpdate{{Ref: "refs/heads/main", New: c1, Signed: signed}}}, other.Path)
	if err == nil || !strings.Contains(err.Error(), "bytes are blob") {
		t.Fatalf("other bytes: %v", err)
	}
	// The same bytes are a live pack of another repository: a refused push
	// of them to this one must not delete them. The client deletes
	// nothing; the gateway records an orphan, which maintenance deletes
	// only once it is live nowhere.
	r.git("checkout", "-q", "--orphan", "x")
	c3 := r.commit("h", "y\n")
	p3 := r.pack([]string{c3}, nil)
	second, _ := NewClient(r.srv.URL, r.aliceS, "alice/other", r.s.As(r.aliceS))
	if err := second.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	if got := r.push(second, p3, repo.RefUpdate{Name: "refs/heads/main", New: c3}); got != "" {
		t.Fatal(got)
	}
	wantRefused(t, r.push(r.bob, p3, repo.RefUpdate{Name: "refs/heads/main", Old: "0000", New: c3}), "fetch first")
	id3 := mustID(t, r.s, p3.Path)
	if up, _ := r.s.Uploaders(ctx, id3); len(up) == 0 {
		t.Fatal("a refused push deleted a pack another repository uses")
	}
	rec, _ := r.gw.registry().Lookup(ctx, "alice")
	if o, _ := org.Orphans(ctx, r.s, *rec); o[id3] == 0 {
		t.Fatalf("the refused push's pack is not an orphan: %v", o)
	}
	r.gw.Grace = -time.Hour // everything is past the grace period
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	if due, _, err := r.gw.due(ctx, tg); err != nil || slices.Contains(due, id3) {
		t.Fatalf("a live pack is due for deletion: %v %v", due, err)
	}
}

// Issue #17, follow-up: two gateway instances rotate the same
// organization's maintenance key at once. The rotation that commits first
// must not remove the other's staged key file: when the other commits, its
// key is the recorded one and must load.
func TestOverlappingMaintenanceRotations(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	// A second instance, sharing the store and the key folder.
	second := &Server{Streams: r.s, Registry: r.gw.Registry, Principal: r.gw.Principal, Blobs: r.s, Ledger: r.s, Key: r.gw.Key,
		CacheDir: r.gw.CacheDir, Register: r.gw.Register, As: r.gw.As, Grace: r.gw.Grace}
	alice := caller{Signer: addrOf(r.aliceK), User: addrOf(r.aliceK)}
	req := MaintenanceRequest{Principal: "p-maint", MgmtKey: "mk-test"}
	var mtB *org.Maint
	// The first instance's rotation (A) has staged its key; just before
	// it commits, the second instance's rotation (B) runs to the end.
	r.gw.Streams = &hookUpdates{Streams: r.s, before: func() {
		var err error
		if mtB, err = second.doSetupMaintenance(ctx, alice, "alice", req); err != nil {
			t.Errorf("rotation B: %v", err)
		}
	}}
	mtA, err := r.gw.doSetupMaintenance(ctx, alice, "alice", req)
	r.gw.Streams = r.s
	if err != nil || mtB == nil || mtA.Address == mtB.Address {
		t.Fatalf("rotations: A %+v B %+v %v", mtA, mtB, err)
	}
	rec := mustOrg(t, r, "alice")
	if cur, _ := org.GetMaint(ctx, r.s, *rec); cur == nil || cur.Address != mtA.Address {
		t.Fatalf("recorded %+v, want A's %s", cur, mtA.Address)
	}
	a, mt, err := r.gw.agent(ctx, rec)
	if err != nil || a == nil || mt.Address != mtA.Address {
		t.Fatalf("the recorded key does not load: %v %+v %v", a, mt, err)
	}
	// B's key, which A's commit replaced, is obsolete: its file is gone.
	if _, err := os.Stat(r.gw.maintKeyPath("alice", mtB.Address)); err == nil {
		t.Fatal("the replaced key's file is still there")
	}
}

// hookUpdates runs before once, ahead of its first transaction.
type hookUpdates struct {
	store.Streams
	before func()
}

func (h *hookUpdates) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	if b := h.before; b != nil {
		h.before = nil
		b()
	}
	return h.Streams.Update(ctx, fn)
}

// failingUpdates is a KV whose transactions fail to commit.
type failingUpdates struct{ store.Streams }

func (failingUpdates) Update(context.Context, func(store.MultiTx) error) error {
	return errors.New("commit failed")
}

func mustOrg(t *testing.T, r *rig, name string) *org.Record {
	t.Helper()
	rec, err := r.gw.registry().Lookup(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func mustID(t *testing.T, s *local.Store, path string) string {
	id, err := s.ID(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOrgRegistration(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	carolW, _ := crypto.GenerateKey()
	carolS, _ := crypto.GenerateKey()
	r.s.RegisterKey(addrOf(carolS), "acct-carol", "p-carol")

	// The name, and alice's account, are taken.
	if err := r.createOrg("alice", carolW, carolS); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("taken name: %v", err)
	}
	if err := r.createOrg("alice2", r.aliceK, r.aliceS); err == nil || !strings.Contains(err.Error(), "already backs") {
		t.Fatalf("second org on one account: %v", err)
	}
	// A stream the gateway may not write.
	admin := r.s.As(carolS)
	stream, _ := admin.CreateStream(ctx, "0github-carol")
	l, _ := MakeLink("carol", carolW, carolS, admin, time.Now())
	if err := r.wallet(carolW).CreateOrg(ctx, CreateOrgRequest{Name: "carol", Stream: stream, Link: l}); err == nil || !strings.Contains(err.Error(), "writer") {
		t.Fatalf("stream without the gateway: %v", err)
	}
	// Alice's stream, claimed with carol's key.
	aliceStream, _ := r.gw.registry().Lookup(ctx, "alice")
	if err := r.wallet(carolW).CreateOrg(ctx, CreateOrgRequest{Name: "carol", Stream: aliceStream.Stream, Link: l}); err == nil || !strings.Contains(err.Error(), "not acct-carol") {
		t.Fatalf("another account's stream: %v", err)
	}
	// A link the wallet did not sign.
	bad := l
	bad.WalletSig, _ = repo.SignText(r.bobK, LinkMessage(l.Org, l.Wallet, l.Key, l.Time))
	admin.GrantWriter(ctx, stream, "gw")
	if err := r.wallet(carolW).CreateOrg(ctx, CreateOrgRequest{Name: "carol", Stream: stream, Link: bad}); err == nil || !strings.Contains(err.Error(), "wallet signature") {
		t.Fatalf("forged wallet signature: %v", err)
	}
	if err := r.wallet(carolW).CreateOrg(ctx, CreateOrgRequest{Name: "carol", Stream: stream, Link: l}); err != nil {
		t.Fatal(err)
	}
	orgs, _ := r.gw.registry().UserOrgs(ctx, addrOf(carolW))
	if orgs["carol"] != org.Owner {
		t.Fatalf("carol's orgs: %v", orgs)
	}
	// Carol cannot link a key of her account into alice's organization.
	l2, _ := MakeLink("alice", carolW, carolS, admin, time.Now())
	if err := r.wallet(carolW).LinkKey(ctx, l2); err == nil {
		t.Fatal("linked a key of another account")
	}
}

// The server decides fast-forward and completeness itself: a client that
// skips git's checks, or lies about force, gains nothing.
func TestServerEnforcesHistory(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	c1 := r.commit("f", "1\n")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	c2 := r.commit("f", "2\n")
	// A ref to objects the gateway was never sent.
	wantRefused(t, r.push(r.alice, nil, repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}), "missing objects")
	// A rewrite sent without force.
	r.git("reset", "-q", "--hard", "HEAD~1")
	r.git("checkout", "-q", "--orphan", "other")
	other := r.commit("g", "unrelated\n")
	wantRefused(t, r.push(r.alice, r.pack([]string{other}, nil), repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: other}), "non-fast-forward")
	// A tag moved without force.
	r.push(r.alice, nil, repo.RefUpdate{Name: "refs/tags/v1", New: c1})
	wantRefused(t, r.push(r.alice, r.pack([]string{other}, nil), repo.RefUpdate{Name: "refs/tags/v1", Old: c1, New: other}), "already exists")
}

func TestProtectedRefs(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.join("member")
	c1 := r.commit("f", "1\n")
	r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1})
	if err := r.bob.Protect(ctx, "refs/heads/main", true); err == nil {
		t.Fatal("a member protected a ref")
	}
	if err := r.alice.Protect(ctx, "refs/heads/main", true); err != nil {
		t.Fatal(err)
	}

	c2 := r.commit("f", "2\n")
	if got := r.push(r.bob, r.pack([]string{c2}, []string{c1}), repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}); got != "" {
		t.Fatalf("member fast-forward of a protected ref: %s", got)
	}
	r.git("reset", "-q", "--hard", "HEAD~1")
	c3 := r.commit("f", "3\n")
	rewrite := repo.RefUpdate{Name: "refs/heads/main", Old: c2, New: c3, Force: true}
	wantRefused(t, r.push(r.bob, r.pack([]string{c3}, []string{c2}), rewrite), "only admins may rewrite")
	wantRefused(t, r.push(r.bob, nil, repo.RefUpdate{Name: "refs/heads/main", Old: c2}), "only admins may delete")
	// Unprotected refs are the writer's to rewrite.
	r.push(r.bob, nil, repo.RefUpdate{Name: "refs/heads/dev", New: c2})
	if got := r.push(r.bob, r.pack([]string{c3}, []string{c2}), repo.RefUpdate{Name: "refs/heads/dev", Old: c2, New: c3, Force: true}); got != "" {
		t.Fatalf("member rewrite of dev: %s", got)
	}
	// A repository admin role lifts bob above the protection.
	if err := r.alice.SetRole(ctx, addrOf(r.bobK), "admin"); err != nil {
		t.Fatal(err)
	}
	if got := r.push(r.bob, nil, rewrite); got != "" {
		t.Fatalf("admin rewrite: %s", got)
	}
}

func TestAuthentication(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	c1 := r.commit("f", "1\n")

	// A clock far off is refused.
	skewed, _ := NewClient(r.srv.URL, r.aliceS, "alice/app", nil)
	skewed.Now = func() time.Time { return time.Now().Add(-time.Hour) }
	if err := skewed.Protect(ctx, "refs/heads/main", true); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("skewed clock: %v", err)
	}

	// A request whose Authorization names another address is refused.
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/v1/repos/alice/app/protect", strings.NewReader(`{"ref":"refs/heads/x","protected":true}`))
	h, _ := AuthHeader(r.bobK, http.MethodPost, "/v1/repos/alice/app/protect", time.Now(), strings.Repeat("0", 64))
	req.Header.Set("Authorization", strings.Replace(h, addrOf(r.bobK), addrOf(r.aliceK), 1))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged Authorization: %v %v", resp.StatusCode, err)
	}

	// Alice cannot pass off a statement signed by another key, nor one that
	// names another pack than the push's.
	pack := r.pack([]string{c1}, nil)
	id, _ := r.s.As(r.aliceS).Put(ctx, pack.Path)
	bobSigned, _ := repo.NewSigner(r.bobS).Sign(repo.Update{Repo: "alice/app", Ref: "refs/heads/main", New: c1, Pack: pack.SHA256, Time: time.Now().Unix()})
	res, err := r.alice.pushRequest(ctx, PushRequest{Pack: id, Updates: []WireUpdate{{Ref: "refs/heads/main", New: c1, Signed: bobSigned}}}, pack.Path)
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, res.Results[0].Error, "another key")
	aliceSigned, _ := repo.NewSigner(r.aliceS).Sign(repo.Update{Repo: "alice/app", Ref: "refs/heads/main", New: c1, Pack: "deadbeef", Time: time.Now().Unix()})
	res, _ = r.alice.pushRequest(ctx, PushRequest{Pack: id, Updates: []WireUpdate{{Ref: "refs/heads/main", New: c1, Signed: aliceSigned}}}, pack.Path)
	wantRefused(t, res.Results[0].Error, "does not match")
}

// A private repository is sealed on 0G: its packs, its values and its
// names. Members read it; others are told it does not exist; a removed
// member cannot open what is pushed after.
func TestPrivateRepository(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.join("member")
	if err := r.alice.Create(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	c1 := r.commit("secret.txt", "launch codes\n")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatalf("push: %s", got)
	}
	st, _ := r.alice.Load(ctx)
	p := st.Packs[0]
	if !p.Sealed || p.Epoch != 1 {
		t.Fatalf("pack entry: %+v", p)
	}
	var raw bytes.Buffer
	r.s.Get(ctx, p.ID, &raw)
	if bytes.HasPrefix(raw.Bytes(), []byte("PACK")) || bytes.Contains(raw.Bytes(), []byte("launch codes")) {
		t.Fatal("the stored pack is not sealed")
	}
	// Nothing in the organization's stream names the repository or its refs.
	rec, _ := r.gw.registry().Lookup(ctx, "alice")
	kvs, _ := r.s.Scan(ctx, rec.Stream, nil)
	for _, kv := range kvs {
		for _, leak := range []string{"app", "refs/heads", c1} {
			if strings.Contains(string(kv.Key), leak) || strings.Contains(string(kv.Value), leak) {
				t.Fatalf("%s leaks %q", kv.Key, leak)
			}
		}
	}

	// Bob, a member, reads it, and fetches the pack opened.
	bst, err := r.bob.Load(ctx)
	if err != nil || bst.Refs["refs/heads/main"].OID != c1 {
		t.Fatalf("member load: %v %+v", err, bst)
	}
	var got bytes.Buffer
	if err := r.bob.GetPack(ctx, p.ID, &got); err != nil || !bytes.HasPrefix(got.Bytes(), []byte("PACK")) {
		t.Fatalf("member pack: %v", err)
	}
	// Anonymous readers, and a non-member's key, see nothing.
	anon, _ := NewClient(r.srv.URL, nil, "alice/app", nil)
	if st, err := anon.Load(ctx); err != nil || len(st.Refs) != 0 {
		t.Fatalf("anonymous load: %v %+v", err, st)
	}
	if code, _, _ := (&rig{t: t, srv: r.srv}).get("/alice/app"); code != http.StatusNotFound {
		t.Fatalf("anonymous page: %d", code)
	}
	if o, _ := anon.Org(ctx, "alice"); len(o.Repos) != 0 || len(o.Members) != 0 {
		t.Fatalf("anonymous org view: %+v", o)
	}

	// Removing bob starts epoch 2, which he cannot open.
	if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none"); err != nil {
		t.Fatal(err)
	}
	c2 := r.commit("secret.txt", "new codes\n")
	if got := r.push(r.alice, r.pack([]string{c2}, []string{c1}), repo.RefUpdate{Name: "refs/heads/main", Old: c1, New: c2}); got != "" {
		t.Fatalf("push after removal: %s", got)
	}
	st, _ = r.alice.Load(ctx)
	if e := st.Packs[len(st.Packs)-1].Epoch; e != 2 {
		t.Fatalf("pack after removal sealed under epoch %d", e)
	}
	wraps, _ := org.Wraps(ctx, r.s, *rec)
	for _, w := range wraps {
		if w.Epoch == 2 && w.Address == addrOf(r.bobS) {
			t.Fatal("epoch 2 wrapped to the removed member")
		}
	}
	if st, _ := r.bob.Load(ctx); len(st.Refs) != 0 {
		t.Fatal("a removed member still reads the repository through the gateway")
	}
}

// maintenance gives the rig's gateway what it needs to hold maintenance
// keys, and makes replaced packs due at once.
func (r *rig) maintenance() {
	r.gw.Register = func(_ context.Context, mgmt, account, principal string, k *ecdsa.PrivateKey) error {
		if mgmt != "mk-test" {
			return errors.New("bad management key")
		}
		return r.s.RegisterKey(addrOf(k), account, principal)
	}
	r.gw.As = func(k *ecdsa.PrivateKey) (Agent, error) { return r.s.As(k), nil }
	r.gw.Grace = -time.Minute
}

// pushes makes n commits on main, one push each.
func (r *rig) pushes(c *Client, n int) []string {
	r.t.Helper()
	var oids []string
	prev := ""
	if st, _ := c.Load(context.Background()); st != nil {
		prev = st.Refs["refs/heads/main"].OID
	}
	for i := range n {
		oid := r.commit("f", fmt.Sprintf("%d %d\n", i, time.Now().UnixNano()))
		var haves []string
		if prev != "" {
			haves = []string{prev}
		}
		if got := r.push(c, r.pack([]string{oid}, haves), repo.RefUpdate{Name: "refs/heads/main", Old: prev, New: oid}); got != "" {
			r.t.Fatalf("push %d: %s", i, got)
		}
		prev = oid
		oids = append(oids, oid)
	}
	return oids
}

func gone(t *testing.T, s *local.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if up, _ := s.Uploaders(context.Background(), id); len(up) != 0 {
			t.Fatalf("pack %.12s is still stored (by %v)", id, up)
		}
	}
}

func TestMaintenanceKey(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.join("member")
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 3)
	before, _ := r.alice.Load(ctx)

	// Only an owner gives the gateway a maintenance key, and only with a
	// management key 0G accepts.
	if _, err := r.wallet(r.bobK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a member set the maintenance key: %v", err)
	}
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-wrong"); err == nil {
		t.Fatal("a bad management key was accepted")
	}
	mt, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test")
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := r.wallet(r.aliceK).Org(ctx, "alice"); o.Maintenance == nil || o.Maintenance.Address != mt.Address {
		t.Fatalf("org view: %+v", o.Maintenance)
	}
	if fi, err := os.Stat(r.gw.maintKeyPath("alice", mt.Address)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("maintenance key file: %v %v", fi, err)
	}
	// A rotation that fails leaves the recorded key working; one that
	// succeeds replaces it.
	r.gw.Streams = failingUpdates{r.s}
	_, err = r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test")
	r.gw.Streams = r.s
	if err == nil {
		t.Fatal("the rotation did not fail")
	}
	// Its outcome may be unknown: both keys' files are kept.
	if files, _ := filepath.Glob(filepath.Join(r.gw.maintDir(), "alice-*.key")); len(files) != 2 {
		t.Fatalf("key files after a failed rotation: %v", files)
	}
	if a, _, err := r.gw.agent(ctx, mustOrg(t, r, "alice")); err != nil || a == nil {
		t.Fatalf("after a failed rotation: %v %v", a, err)
	}
	old := mt
	if mt, err = r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil || mt.Address == old.Address {
		t.Fatalf("rotation: %+v %v", mt, err)
	}
	// The replaced key's file is gone. The failed rotation's is young: it
	// could be a concurrent rotation's, about to commit, so it stays...
	files, _ := filepath.Glob(filepath.Join(r.gw.maintDir(), "alice-*.key"))
	if len(files) != 2 || !slices.Contains(files, r.gw.maintKeyPath("alice", mt.Address)) || slices.Contains(files, r.gw.maintKeyPath("alice", old.Address)) {
		t.Fatalf("key files after a rotation: %v", files)
	}
	// ...until it is old enough to be known abandoned.
	for _, f := range files {
		os.Chtimes(f, time.Now().Add(-2*staleKeyAge), time.Now().Add(-2*staleKeyAge))
	}
	old = mt
	if mt, err = r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(r.gw.maintDir(), "alice-*.key")); len(files) != 1 || files[0] != r.gw.maintKeyPath("alice", mt.Address) {
		t.Fatalf("key files after a rotation (the replaced key's and the abandoned one are gone): %v", files)
	}
	if a, _, err := r.gw.agent(ctx, mustOrg(t, r, "alice")); err != nil || a == nil {
		t.Fatalf("after a rotation: %v %v", a, err)
	}

	// A maintenance pass merges the three packs into one the
	// organization's account owns, stored by the maintenance key...
	if err := r.gw.Maintain(ctx, 2); err != nil {
		t.Fatal(err)
	}
	st, _ := r.alice.Load(ctx)
	if len(st.Packs) != 1 || len(st.Packs[0].Covers) != 3 || st.Packs[0].Pusher != mt.Address {
		t.Fatalf("after maintenance: %+v", st.Packs)
	}
	if up, _ := r.s.Uploaders(ctx, st.Packs[0].ID); len(up) != 1 || up[0] != mt.Address {
		t.Fatalf("merged pack uploaded by %v", up)
	}
	// ...and deletes the replaced ones once due.
	if err := r.gw.Maintain(ctx, 2); err != nil {
		t.Fatal(err)
	}
	for _, p := range before.Packs {
		gone(t, r.s, p.ID)
	}
	if st, _ = r.alice.Load(ctx); len(st.Retired) != 0 {
		t.Fatalf("retired packs not forgotten: %+v", st.Retired)
	}
	// The repository still clones: a new push builds on the merged pack.
	r.pushes(r.bob, 1)
	var b bytes.Buffer
	if err := r.bob.GetPack(ctx, st.Packs[0].ID, &b); err != nil || !bytes.HasPrefix(b.Bytes(), []byte("PACK")) {
		t.Fatalf("merged pack: %v", err)
	}

	// A refused push's pack, which the client did not delete, is an orphan
	// the next pass deletes.
	r.git("checkout", "-q", "--orphan", "stray")
	stray := r.commit("g", "stray\n")
	p := r.pack([]string{stray}, nil)
	id, _ := r.s.As(r.bobS).Put(ctx, p.Path)
	signed, _ := repo.NewSigner(r.bobS).Sign(repo.Update{Repo: "alice/app", Ref: "refs/heads/main", New: stray, Pack: p.SHA256, Time: time.Now().Unix()})
	res, err := r.bob.pushRequest(ctx, PushRequest{Pack: id, Updates: []WireUpdate{{Ref: "refs/heads/main", New: stray, Signed: signed}}}, p.Path)
	if err != nil || res.Results[0].Error == "" {
		t.Fatalf("stray push: %v %+v", err, res)
	}
	rec, _ := r.gw.registry().Lookup(ctx, "alice")
	if o, _ := org.Orphans(ctx, r.s, *rec); len(o) != 1 {
		t.Fatalf("orphans: %v", o)
	}
	if err := r.gw.Maintain(ctx, 99); err != nil {
		t.Fatal(err)
	}
	gone(t, r.s, id)
	if o, _ := org.Orphans(ctx, r.s, *rec); len(o) != 0 {
		t.Fatalf("orphans after maintenance: %v", o)
	}
}

// Without a maintenance key, an admin repacks: the gateway prepares the
// merged pack, the admin's key stores it and deletes what is due.
func TestAdminRepack(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.gw.Grace = -time.Minute
	r.join("member")
	r.alice.Create(ctx, "private")
	r.pushes(r.alice, 3)
	before, _ := r.alice.Load(ctx)

	if _, err := r.bob.AdminRepack(ctx, false, true, io.Discard); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a member repacked: %v", err)
	}
	res, err := r.alice.AdminRepack(ctx, false, true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pack == nil || res.Merged != 3 || !res.Pack.Sealed {
		t.Fatalf("admin repack: %+v", res)
	}
	if up, _ := r.s.Uploaders(ctx, res.Pack.ID); len(up) != 1 || up[0] != addrOf(r.aliceS) {
		t.Fatalf("merged pack uploaded by %v", up)
	}
	for _, p := range before.Packs {
		gone(t, r.s, p.ID)
	}
	st, _ := r.bob.Load(ctx)
	if len(st.Packs) != 1 || len(st.Retired) != 0 || st.Refs["refs/heads/main"].OID != before.Refs["refs/heads/main"].OID {
		t.Fatalf("after admin repack: %+v", st)
	}
	// A pack no one stored is not swapped in.
	if _, err := r.alice.Repack(ctx, false); err != nil {
		t.Fatal(err)
	}
	r.pushes(r.alice, 2)
	pr, _ := r.alice.Repack(ctx, false)
	if pr.Prepared == nil {
		t.Fatalf("no prepared pack: %+v", pr)
	}
	if err := r.alice.post(ctx, r.alice.repoPath("/repack/"+pr.Prepared.ID+"/commit"), nil, nil); err == nil || !strings.Contains(err.Error(), "not a published file of") {
		t.Fatalf("committed an unstored pack: %v", err)
	}
	// Nor can an admin have a live pack forgotten.
	if err := r.alice.postJSON(ctx, r.alice.repoPath("/forget"), ForgetRequest{IDs: []string{st.Packs[0].ID}}); err == nil {
		t.Fatal("forgot a live pack")
	}
}

// Removing a member re-seals a private repository at the next maintenance:
// its packs under the new epoch, the old ones deleted, its KV values and
// name re-sealed; the remaining members read on.
func TestResealAfterRemoval(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.maintenance()
	r.join("member")
	r.alice.Create(ctx, "private")
	r.pushes(r.alice, 2)
	if tg, err := r.gw.resolve(ctx, "alice", "app"); err != nil {
		t.Fatal(err)
	} else if _, err := tg.rp.OpenIssue(ctx, addrOf(r.aliceK), "an issue", "its text", func(store.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.wallet(r.aliceK).SetupMaintenance(ctx, "alice", "p-maint", "mk-test"); err != nil {
		t.Fatal(err)
	}
	if err := r.wallet(r.aliceK).SetOrgMember(ctx, "alice", addrOf(r.bobK), "none"); err != nil {
		t.Fatal(err)
	}
	old, _ := r.alice.Load(ctx)
	if err := r.gw.Maintain(ctx, 99); err != nil { // re-sealing repacks whatever the count
		t.Fatal(err)
	}
	if err := r.gw.Maintain(ctx, 99); err != nil {
		t.Fatal(err)
	}
	st, err := r.alice.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Packs) != 1 || st.Packs[0].Epoch != 2 || st.Refs["refs/heads/main"].OID != old.Refs["refs/heads/main"].OID {
		t.Fatalf("after re-seal: %+v", st)
	}
	for _, p := range old.Packs {
		gone(t, r.s, p.ID)
	}
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil || tg.rr.Epoch != 2 {
		t.Fatalf("repository record after re-seal: %+v %v", tg, err)
	}
	// Nothing in the stream opens with epoch 1's key any more.
	rec, _ := r.gw.registry().Lookup(ctx, "alice")
	k1, _ := tg.ring.RepoKey(1, tg.rr.ID)
	kvs, _ := r.s.Scan(ctx, rec.Stream, []byte("r/"+tg.rr.ID+"/"))
	issues, _ := r.s.Scan(ctx, rec.Stream, []byte("i/"+tg.rr.ID+"/"))
	if len(issues) == 0 {
		t.Fatal("no issue keys")
	}
	if is, _, err := tg.rp.Issue(ctx, 1); err != nil || is.Body != "its text" {
		t.Fatalf("issue after re-seal: %+v %v", is, err)
	}
	for _, kv := range append(kvs, issues...) {
		if opensWith(k1, kv) {
			t.Fatalf("%s still opens with epoch 1's key", kv.Key)
		}
	}
	r.pushes(r.alice, 1)
}

// opensWith reports whether the sealed value kv opens with key: tagged
// with its epoch, or untagged (sealed before tags).
func opensWith(key []byte, kv store.KeyValue) bool {
	v := kv.Value
	if _, inner, ok := seal.ValueEpoch(v); ok {
		v = inner
	}
	_, err := seal.OpenValue(key, string(kv.Key), v)
	return err == nil
}

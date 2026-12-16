package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repack"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// Maintenance (design §7): merging an organization's packs means storing the
// merged pack in its account and deleting the replaced ones, which takes a
// key of that account. Either the organization gives the gateway one, a
// maintenance key, and the gateway repacks, re-seals and cleans up by itself;
// or an admin's client stores the merged pack the gateway prepared, and
// deletes what the gateway says is due, with the admin's own key.

// Agent is a store acting as one key: the maintenance key.
type Agent interface {
	store.Blobs
	store.Admin
}

// closeAgent closes an agent that holds connections (a 0G backend's gRPC
// client): each one made from a key is closed when done with, not left
// to leak one per organization and pass (#54).
func closeAgent(a Agent) {
	if c, ok := a.(io.Closer); ok && a != nil {
		c.Close()
	}
}

func (s *Server) maintDir() string {
	if s.MaintDir != "" {
		return s.MaintDir
	}
	return filepath.Join(s.CacheDir, "maint")
}

// maintKeyPath is where the organization's maintenance key with this
// address is kept. Each key has its own file, so a new key never replaces
// the recorded one before it is recorded itself (a rotation that fails
// leaves the old key working).
func (s *Server) maintKeyPath(orgName, address string) string {
	return filepath.Join(s.maintDir(), orgName+"-"+address+".key")
}

// legacyMaintKeyPath is where keys were kept before: one file per
// organization.
func (s *Server) legacyMaintKeyPath(orgName string) string {
	return filepath.Join(s.maintDir(), orgName+".key")
}

func (s *Server) grace() time.Duration {
	if s.Grace == 0 {
		return time.Hour
	}
	return s.Grace
}

// agent is the organization's maintenance key, as a store; nil when the
// organization gave the gateway none (or this instance does not hold it).
func (s *Server) agent(ctx context.Context, rec *org.Record) (Agent, *org.Maint, error) {
	mt, err := org.GetMaint(ctx, s.Streams, *rec)
	if err != nil || mt == nil || s.As == nil {
		return nil, nil, err
	}
	b, err := os.ReadFile(s.maintKeyPath(rec.Name, mt.Address))
	if errors.Is(err, os.ErrNotExist) {
		b, err = os.ReadFile(s.legacyMaintKeyPath(rec.Name))
	}
	if errors.Is(err, os.ErrNotExist) {
		s.logf("maintenance key of %s (%s) is not on this instance", rec.Name, mt.Address)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	k, err := crypto.HexToECDSA(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, nil, fmt.Errorf("maintenance key of %s: %w", rec.Name, err)
	}
	if crypto.PubkeyToAddress(k.PublicKey).Hex() != mt.Address {
		return nil, nil, fmt.Errorf("maintenance key of %s on disk is not the recorded %s", rec.Name, mt.Address)
	}
	a, err := s.As(k)
	return a, mt, err
}

func (s *Server) setupMaintenance(w http.ResponseWriter, r *http.Request) {
	var req MaintenanceRequest
	c, err := s.authJSON(r, &req)
	var mt *org.Maint
	if err == nil {
		mt, err = s.doSetupMaintenance(r.Context(), c, r.PathValue("org"), req)
		s.logf("org %s: maintenance key by %s: %v", r.PathValue("org"), c.User, err)
	}
	s.reply(w, mt, err)
}

// doSetupMaintenance makes the organization's maintenance key: the gateway
// draws a key, registers it for the service principal the owner named with
// the management key the owner gave (used once, never kept), checks with 0G
// that it is the organization's account's, and records its public half.
func (s *Server) doSetupMaintenance(ctx context.Context, c caller, orgName string, req MaintenanceRequest) (*org.Maint, error) {
	if s.Register == nil || s.As == nil {
		return nil, fail(http.StatusNotImplemented, "this gateway holds no maintenance keys")
	}
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return nil, err
	}
	if c.KeyOrg != "" {
		return nil, fail(http.StatusForbidden, "sign with your wallet")
	}
	if role, err := s.orgRole(ctx, rec, c.User); err != nil || role != org.Owner {
		if err == nil {
			err = fmt.Errorf("%w: only an owner of %s sets its maintenance key", repo.ErrForbidden, rec.Name)
		}
		return nil, err
	}
	if rec.Pending() {
		return nil, fail(http.StatusConflict, "%v for %s", org.ErrPending, rec.Name)
	}
	if req.Principal == "" || req.MgmtKey == "" {
		return nil, fail(http.StatusBadRequest, "name the service principal and give its management key")
	}
	// One rotation at a time on this instance (dropMaintKeys stays safe
	// across instances: it removes only files known to be obsolete).
	unlock := s.lock("maint/" + rec.Name)
	defer unlock()
	k, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	if err := s.Register(ctx, req.MgmtKey, rec.Account, req.Principal, k); err != nil {
		return nil, fail(http.StatusBadRequest, "registering the maintenance key at 0G: %v", err)
	}
	a, err := s.As(k)
	if err != nil {
		return nil, err
	}
	defer closeAgent(a)
	me, err := a.Whoami(ctx)
	if err != nil {
		return nil, fail(http.StatusBadGateway, "0G does not vouch for the new key: %v", err)
	}
	if me.Account != rec.Account || me.Principal != req.Principal {
		return nil, fail(http.StatusBadRequest, "the new key is %s/%s at 0G, not %s/%s", me.Account, me.Principal, rec.Account, req.Principal)
	}
	if err := os.MkdirAll(s.maintDir(), 0o700); err != nil {
		return nil, err
	}
	// The new key's file is written beside the recorded key's, and only
	// once the new key is recorded is the old one removed.
	path := s.maintKeyPath(rec.Name, me.Address)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hex.EncodeToString(crypto.FromECDSA(k))), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	mt := org.Maint{Address: me.Address, Principal: me.Principal, Since: s.now().Unix()}
	var replaced *org.Maint // the key this rotation replaced, read in its transaction
	err = s.Streams.Update(ctx, func(tx store.MultiTx) error {
		replaced = nil
		b, found, err := tx.Get(ctx, rec.Stream, []byte("maint"))
		if err != nil {
			return err
		}
		if found {
			replaced = new(org.Maint)
			if err := json.Unmarshal(b, replaced); err != nil {
				return err
			}
		}
		return org.PutMaint(tx, *rec, mt)
	})
	if err != nil {
		// The commit may still have landed (an outcome 0G could not
		// confirm): keep both keys' files. agent loads the recorded one.
		return nil, fmt.Errorf("recording the new maintenance key (both keys are kept): %w", err)
	}
	s.dropMaintKeys(rec.Name, me.Address, replaced)
	return &mt, nil
}

// staleKeyAge is how old a maintenance key file that is neither recorded
// nor just replaced must be before a rotation removes it: a file that young
// may be another rotation's, staged and not yet committed.
const staleKeyAge = time.Hour

// dropMaintKeys removes, after a rotation to keep committed, only key files
// known to be obsolete: the key it replaced, and files left by rotations
// that failed long ago. A newer file may be a concurrent rotation's, which
// may still commit and become the recorded key, so it stays.
func (s *Server) dropMaintKeys(orgName, keep string, replaced *org.Maint) {
	if replaced != nil && replaced.Address != keep {
		os.Remove(s.maintKeyPath(orgName, replaced.Address))
		if b, err := os.ReadFile(s.legacyMaintKeyPath(orgName)); err == nil {
			if k, err := crypto.HexToECDSA(strings.TrimSpace(string(b))); err == nil && crypto.PubkeyToAddress(k.PublicKey).Hex() == replaced.Address {
				os.Remove(s.legacyMaintKeyPath(orgName))
			}
		}
	}
	// The folder is read, not globbed: its path is taken literally (#40),
	// and only <org>-<address>.key names count, not another
	// organization's whose name starts with this one's.
	ents, _ := os.ReadDir(s.maintDir())
	for _, e := range ents {
		addr, okPrefix := strings.CutPrefix(e.Name(), orgName+"-")
		addr, okSuffix := strings.CutSuffix(addr, ".key")
		if !okPrefix || !okSuffix || !strings.HasPrefix(addr, "0x") || !common.IsHexAddress(addr) {
			continue
		}
		f := filepath.Join(s.maintDir(), e.Name())
		if f == s.maintKeyPath(orgName, keep) {
			continue
		}
		if fi, err := os.Stat(f); err == nil && time.Since(fi.ModTime()) > staleKeyAge {
			os.Remove(f)
		}
	}
}

// --- repacking ---

// repackAuth resolves a repository c may repack: its admins, and its
// organization's owners and admins.
func (s *Server) repackAuth(ctx context.Context, c caller, orgName, name string) (*target, error) {
	t, err := s.writable(ctx, c, orgName, name)
	if err != nil {
		return nil, err
	}
	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, err
	}
	role, err := s.orgRole(ctx, t.org, c.User)
	if err != nil {
		return nil, err
	}
	if effective(st.ACL, role, c.User) < repo.RoleAdmin {
		return nil, fmt.Errorf("%w: only admins repack %s", repo.ErrForbidden, t.name)
	}
	return t, nil
}

func (s *Server) repackHandler(w http.ResponseWriter, r *http.Request) {
	var req RepackRequest
	c, err := s.authJSON(r, &req)
	var resp *RepackResponse
	if err == nil {
		var t *target
		if t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name")); err == nil {
			resp, err = s.repackRepo(r.Context(), t, req.Prune, 0)
			s.logf("repack %s by %s: %v", t.name, c.User, err)
		}
	}
	s.reply(w, resp, err)
}

// sealFor seals a built pack under the organization's current epoch, for a
// private repository; else returns it as is.
func (s *Server) sealFor(t *target, path string) (string, uint32, bool, error) {
	if !t.private() {
		return path, 0, false, nil
	}
	epochs := t.ring.Epochs()
	if len(epochs) == 0 {
		return "", 0, false, fmt.Errorf("%s has no content key", t.org.Name)
	}
	key, err := t.ring.RepoKey(epochs[0], t.rr.ID)
	if err != nil {
		return "", 0, false, err
	}
	in, err := os.Open(path)
	if err != nil {
		return "", 0, false, err
	}
	defer in.Close()
	out, err := os.CreateTemp(s.tmpDir(), "sealed-*.pack")
	if err != nil {
		return "", 0, false, err
	}
	err = seal.Encrypt(key, epochs[0], in, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(out.Name())
		return "", 0, false, err
	}
	return out.Name(), epochs[0], true, nil
}

// prepared is a merged pack waiting for an admin to store it.
type prepared struct {
	Repo   string           `json:"repo"` // org/name
	Gen    uint64           `json:"gen"`
	Pushes uint64           `json:"pushes"`
	Merged []repo.PackEntry `json:"merged"`
	Entry  repo.PackEntry   `json:"entry"`
	Prune  bool             `json:"prune"`
}

func (s *Server) preparedDir() string { return filepath.Join(s.CacheDir, "prepared") }

// preparedPath is where t's prepared pack id is kept: per repository, as
// two repositories with the same objects prepare the same pack id.
func (s *Server) preparedPath(t *target, id string) string {
	return filepath.Join(s.preparedDir(), t.rr.ID, id)
}

// repackRepo merges a repository's packs: stored and swapped in with the
// maintenance key when the organization gave one, else prepared for an
// admin to store. minPacks 0 uses the default (2); a private repository
// with packs sealed under an older epoch is repacked whatever its count, so
// that it is re-sealed.
func (s *Server) repackRepo(ctx context.Context, t *target, prune bool, minPacks int) (*RepackResponse, error) {
	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	defer unlock()
	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, err
	}
	o := repack.Options{Prune: prune, MinPacks: minPacks, TempDir: s.tmpDir(), Log: s.Log, Grace: s.grace(), Now: s.Now}
	if t.private() && s.stale(t, st) {
		o.MinPacks = 1
	}
	if why := repack.Worth(st, o); why != "" {
		return &RepackResponse{Skipped: why}, nil
	}
	b, err := repack.Build(ctx, t.name, st, s.packGetter(t, st), o)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	agent, mt, err := s.agent(ctx, t.org)
	if err != nil {
		return nil, err
	}
	defer closeAgent(agent)
	var entry *repo.PackEntry
	var fence []byte
	if b.Path != "" {
		stored, epoch, sealed, err := s.sealFor(t, b.Path)
		if err != nil {
			return nil, err
		}
		if stored != b.Path {
			defer os.Remove(stored)
		}
		sum, err := fileSHA(stored)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(stored)
		if err != nil {
			return nil, err
		}
		if agent == nil {
			return s.prepare(ctx, t, st, b, stored, sum, fi.Size(), epoch, sealed, prune)
		}
		want, err := s.Blobs.ID(ctx, stored)
		if err != nil {
			return nil, err
		}
		// Read before the pack is stored: if a cleanup deletes the same
		// content after this (an orphan with the merged pack's bytes),
		// the swap's transaction sees the fence moved.
		if fence, _, err = s.Streams.Read(ctx, t.org.Stream, []byte(deletedPrefix+want)); err != nil {
			return nil, err
		}
		id, err := agent.Put(ctx, stored)
		if err != nil {
			return nil, fmt.Errorf("storing the merged pack with the maintenance key: %w", err)
		}
		if id != want {
			return nil, fmt.Errorf("the merged pack stored as %s, not %s", id, want)
		}
		entry = b.Entry(id)
		entry.SHA256, entry.Size, entry.Sealed, entry.Epoch, entry.Pusher = sum, fi.Size(), sealed, epoch, mt.Address
	} else if agent == nil {
		return s.prepare(ctx, t, st, b, "", "", 0, 0, false, prune)
	}
	rp := t.rp
	if entry != nil {
		rp = rp.Also(s.notDeleted(entry.ID, fence))
	}
	if err := rp.ReplacePacks(ctx, st, st.Packs, entry, prune); err != nil {
		return nil, err
	}
	repack.Report(s.Log, t.name, len(st.Packs), entry)
	return &RepackResponse{Merged: len(st.Packs), Pack: entry}, nil
}

// prepare keeps a merged pack for an admin to store with their own key.
func (s *Server) prepare(ctx context.Context, t *target, st *repo.State, b *repack.Built, stored, sum string, size int64, epoch uint32, sealed, prune bool) (*RepackResponse, error) {
	if stored == "" {
		return nil, fail(http.StatusConflict, "nothing reachable is left in %s: pruning it to no pack needs the organization's maintenance key", t.name)
	}
	id, err := s.Blobs.ID(ctx, stored)
	if err != nil {
		return nil, err
	}
	entry := b.Entry(id)
	entry.SHA256, entry.Size, entry.Sealed, entry.Epoch = sum, size, sealed, epoch
	p := prepared{Repo: t.name, Gen: st.Gen, Pushes: st.Pushes, Merged: st.Packs, Entry: *entry, Prune: prune}
	dir := s.preparedPath(t, id)
	// Other preparations of the repository are left be: one whose merged
	// packs are still live can still commit (#52). Abandoned ones expire.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// A preparation made again (the same id) gets its full time anew.
	now := s.now()
	defer os.Chtimes(dir, now, now)
	js, _ := json.Marshal(p)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), js, 0o600); err != nil {
		return nil, err
	}
	in, err := os.Open(stored)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "pack"))
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return &RepackResponse{Prepared: &Prepared{ID: id, Size: size, Merged: len(st.Packs)}}, nil
}

func (s *Server) loadPrepared(t *target, id string) (*prepared, string, error) {
	if _, err := hex.DecodeString(id); err != nil || len(id) != 64 {
		return nil, "", fail(http.StatusBadRequest, "bad pack id")
	}
	dir := s.preparedPath(t, id)
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, "", fail(http.StatusNotFound, "no prepared pack %s: repack again", id)
	}
	var p prepared
	if err := json.Unmarshal(b, &p); err != nil || p.Repo != t.name {
		return nil, "", fail(http.StatusNotFound, "no prepared pack %s for %s", id, t.name)
	}
	return &p, filepath.Join(dir, "pack"), nil
}

func (s *Server) getPrepared(w http.ResponseWriter, r *http.Request) {
	c, err := s.reader(r)
	var t *target
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	var path string
	if err == nil {
		_, path, err = s.loadPrepared(t, r.PathValue("id"))
	}
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, path)
}

// commitPrepared swaps in a prepared pack an admin stored: it must be a
// file of the organization's account, uploaded by a key linked to it.
func (s *Server) commitPrepared(w http.ResponseWriter, r *http.Request) {
	var req CommitRequest
	c, err := s.authJSON(r, &req)
	var resp *RepackResponse
	if err == nil {
		resp, err = s.doCommitPrepared(r.Context(), c, r.PathValue("org"), r.PathValue("name"), r.PathValue("id"), !req.NoSweep)
		s.logf("repack %s/%s commit by %s: %v", r.PathValue("org"), r.PathValue("name"), c.User, err)
	}
	s.reply(w, resp, err)
}

func (s *Server) doCommitPrepared(ctx context.Context, c caller, orgName, name, id string, sweep bool) (*RepackResponse, error) {
	t, err := s.repackAuth(ctx, c, orgName, name)
	if err != nil {
		return nil, err
	}
	p, _, err := s.loadPrepared(t, id)
	if err != nil {
		return nil, err
	}
	// Read before the upload is checked, as a push does: a cleanup that
	// deletes this content after the check moves it, and the swap is
	// refused rather than record a pack that no longer exists.
	fence, _, err := s.Streams.Read(ctx, t.org.Stream, []byte(deletedPrefix+p.Entry.ID))
	if err != nil {
		return nil, err
	}
	uploaders, err := s.Ledger.Uploaders(ctx, id)
	if err != nil {
		return nil, err
	}
	ours := false
	for _, u := range uploaders {
		if ko, err := s.registry().KeyOwner(ctx, u); err == nil && ko != nil && ko.Org == t.org.Name {
			ours = true
		}
	}
	if !ours {
		return nil, fail(http.StatusBadRequest, "pack %s is not stored by a key of %s: upload it first", id, t.org.Name)
	}
	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	defer unlock()
	entry := p.Entry
	entry.Pusher = c.User
	base := &repo.State{Gen: p.Gen, Pushes: p.Pushes}
	if err := t.rp.Also(s.notDeleted(entry.ID, fence)).ReplacePacks(ctx, base, p.Merged, &entry, p.Prune); err != nil {
		return nil, err
	}
	os.RemoveAll(s.preparedPath(t, id))
	repack.Report(s.Log, t.name, len(p.Merged), &entry)
	if !sweep {
		return &RepackResponse{Merged: len(p.Merged), Pack: &entry}, nil
	}
	resp := &RepackResponse{Merged: len(p.Merged), Pack: &entry}
	due, err := s.due(ctx, t)
	if err == nil {
		due, err = s.claim(ctx, t, due) // the admin deletes these next
	}
	// The repack is committed whatever happens here: an error is the
	// cleanup's, answered beside the result rather than in place of it,
	// which would tell the admin the repack failed (#51).
	if err != nil {
		s.logf("repack %s: committed, but listing what is due failed: %v", t.name, err)
		resp.CleanupError = err.Error()
	} else {
		resp.Due = due
	}
	return resp, nil
}

// stale reports whether a private repository holds packs, or KV values,
// sealed under an epoch older than the current one.
func (s *Server) stale(t *target, st *repo.State) bool {
	epochs := t.ring.Epochs()
	if len(epochs) == 0 {
		return false
	}
	for _, p := range st.Packs {
		if p.Sealed && p.Epoch < epochs[0] {
			return true
		}
	}
	return false
}

// --- deleting what is no longer needed ---

// due lists the packs past the grace period that may be deleted: retired
// ones and recorded orphans, neither live in any repository of the
// organization.
func (s *Server) due(ctx context.Context, t *target) ([]string, error) {
	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, err
	}
	cutoff := s.now().Add(-s.grace()).Unix()
	var out []string
	for _, r := range st.Retired {
		if r.Time <= cutoff {
			out = append(out, r.ID)
		}
	}
	orphans, err := org.Orphans(ctx, s.Streams, *t.org)
	if err != nil {
		return nil, err
	}
	for id, at := range orphans {
		if at <= cutoff && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	var dead []string
	kv := store.On(s.Streams, t.org.Stream)
	for _, id := range out {
		live, err := repo.PackInUse(ctx, kv, id)
		if err != nil {
			return nil, err
		}
		if !live {
			dead = append(dead, id)
		}
	}
	return dead, nil
}

// forget drops the records of packs that were deleted (or are live again):
// the repository's retired entries, and the organization's orphan entries.
func (s *Server) forget(ctx context.Context, t *target, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := t.rp.Forget(ctx, ids...); err != nil {
		return err
	}
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		old, err := tx.Scan(ctx, t.org.Stream, []byte(deletedPrefix))
		if err != nil {
			return err
		}
		for _, kv := range old {
			at, _, _ := strings.Cut(string(kv.Value), "-")
			if n, _ := strconv.ParseInt(at, 10, 64); s.now().Sub(time.Unix(n, 0)) > 2*s.grace() {
				if err := tx.Delete(t.org.Stream, kv.Key); err != nil {
					return err
				}
			}
		}
		for _, id := range ids {
			if err := tx.Delete(t.org.Stream, []byte("orphan/"+id)); err != nil {
				return err
			}
			if err := tx.Delete(t.org.Stream, []byte(deletingPrefix+id)); err != nil {
				return err
			}
			if err := tx.Put(t.org.Stream, []byte(deletedPrefix+id), deletedFence(s.now())); err != nil {
				return err
			}
		}
		return nil
	})
}

// deletingPrefix marks a pack being deleted: deleting/<id> → unix time.
const deletingPrefix = "deleting/"

// deletedPrefix fences a deleted pack: deleted/<id> → "<unix time>-<random>",
// new at each deletion. A push reads it before it checks its upload and
// again in its transaction: if it moved, the content was deleted after the
// check (and the claim that marked it is gone), so the push is refused
// rather than record a pack that no longer exists. Fences older than twice
// the grace period are dropped.
const deletedPrefix = "deleted/"

func deletedFence(now time.Time) []byte {
	var b [8]byte
	rand.Read(b[:])
	return []byte(strconv.FormatInt(now.Unix(), 10) + "-" + hex.EncodeToString(b[:]))
}

// claim marks the due packs ids for deletion, in one transaction that
// checks that none is live in any repository of the organization; it
// returns those it marked. A push that would record a marked pack is
// refused (checked in its own transaction), so a pack cannot become live
// between this check and its deletion: either the push commits first and
// the pack is live here, or the mark is there when the push commits. The
// mark is dropped when the pack is forgotten, or released if its deletion
// fails; a push ignores one older than the grace period (a deleter that
// went away).
func (s *Server) claim(ctx context.Context, t *target, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []string
	err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
		out = out[:0]
		kvs, err := tx.Scan(ctx, t.org.Stream, []byte("r/"))
		if err != nil {
			return err
		}
		live := repo.LivePacks(kvs)
		now := []byte(strconv.FormatInt(s.now().Unix(), 10))
		for _, id := range ids {
			if live[id] {
				continue
			}
			// A claim is exclusive: a pack another cleanup claimed is
			// its to delete. Two claims of one pack let the second
			// delete it after the first forgot it and a push recorded
			// the same content again (#15).
			if v, found, err := tx.Get(ctx, t.org.Stream, []byte(deletingPrefix+id)); err != nil {
				return err
			} else if found && s.claimHeld(v) {
				continue
			}
			if err := tx.Put(t.org.Stream, []byte(deletingPrefix+id), now); err != nil {
				return err
			}
			out = append(out, id)
		}
		return nil
	})
	return out, err
}

// release drops the deletion marks of packs that were not deleted.
func (s *Server) release(ctx context.Context, t *target, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		for _, id := range ids {
			if err := tx.Delete(t.org.Stream, []byte(deletingPrefix+id)); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleting reports, in a push's transaction on the organization's stream,
// whether pack id is marked for deletion (and the mark is recent).
func (s *Server) deleting(ctx context.Context, tx store.Tx, id string) (bool, error) {
	v, found, err := tx.Get(ctx, []byte(deletingPrefix+id))
	if err != nil || !found {
		return false, err
	}
	return s.claimHeld(v), nil
}

// claimFresh reports whether this pass's claim of id is young enough to
// delete on: under half the grace period old. With no grace period there
// is nothing to measure against.
func (s *Server) claimFresh(ctx context.Context, t *target, id string) bool {
	if s.grace() <= 0 {
		return true
	}
	v, found, err := s.Streams.Read(ctx, t.org.Stream, []byte(deletingPrefix+id))
	if err != nil || !found {
		return false
	}
	at, _ := strconv.ParseInt(string(v), 10, 64)
	return s.now().Sub(time.Unix(at, 0)) < s.grace()/2
}

// claimHeld reports whether a deletion mark (its unix time) still holds:
// one older than the grace period is a deleter's that went away.
func (s *Server) claimHeld(v []byte) bool {
	at, _ := strconv.ParseInt(string(v), 10, 64)
	return s.now().Sub(time.Unix(at, 0)) < s.grace()
}

// notDeleted is a repack's precondition, checked in the transaction that
// swaps its pack id in, as a push checks its own: the pack is not claimed
// for deletion, and was not deleted since fence was read. Recording it
// would leave a live pack that a cleanup deletes, or already deleted
// (#15); refused, the merged packs stay live.
func (s *Server) notDeleted(id string, fence []byte) func(context.Context, store.Tx) error {
	return func(ctx context.Context, tx store.Tx) error {
		if d, err := s.deleting(ctx, tx, id); err != nil {
			return err
		} else if d {
			return fail(http.StatusConflict, "the merged pack %.12s is being cleaned up: repack again in a minute", id)
		}
		now, _, err := tx.Get(ctx, []byte(deletedPrefix+id))
		if err != nil {
			return err
		}
		if !bytes.Equal(now, fence) {
			return fail(http.StatusConflict, "the merged pack %.12s was cleaned up meanwhile: repack again", id)
		}
		return nil
	}
}

func (s *Server) dueHandler(w http.ResponseWriter, r *http.Request) {
	c, err := s.reader(r)
	var t *target
	var due []string
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil {
		due, err = s.due(r.Context(), t)
	}
	if err == nil {
		// The admin deletes these next: mark them (claim).
		due, err = s.claim(r.Context(), t, due)
	}
	s.reply(w, RepackResponse{Due: due}, err)
}

// forgetHandler forgets packs an admin deleted with their own key: only
// those due, and only once 0G no longer holds them for the organization.
func (s *Server) forgetHandler(w http.ResponseWriter, r *http.Request) {
	var req ForgetRequest
	c, err := s.authJSON(r, &req)
	var t *target
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil {
		err = s.doForget(r.Context(), t, req.IDs)
	}
	s.reply(w, map[string]int{"forgotten": len(req.IDs)}, err)
}

func (s *Server) doForget(ctx context.Context, t *target, ids []string) error {
	due, err := s.due(ctx, t)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.Contains(due, id) {
			return fail(http.StatusBadRequest, "pack %s is not due for deletion", id)
		}
		up, err := s.Ledger.Uploaders(ctx, id)
		if err != nil {
			return err
		}
		for _, u := range up {
			if ko, err := s.registry().KeyOwner(ctx, u); err == nil && ko != nil && ko.Org == t.org.Name {
				return fail(http.StatusConflict, "pack %s is still stored in %s's account: delete it first", id, t.org.Name)
			}
		}
	}
	return s.forget(ctx, t, ids)
}

// sweep deletes what is due with the maintenance key and forgets it.
func (s *Server) sweep(ctx context.Context, t *target, agent Agent) (repack.SweepResult, error) {
	var res repack.SweepResult
	due, err := s.due(ctx, t)
	if err == nil {
		due, err = s.claim(ctx, t, due)
	}
	if err != nil {
		return res, err
	}
	var done, failed []string
	for _, id := range due {
		// A claim lapses after the grace period, and then a push may
		// publish the same content again: a pass slowed past that point
		// (a stall, a long queue) must not delete it. Deleting by content
		// id cannot be made conditional, so the claim must still be well
		// within its time, or the pack is left for a later pass (#15).
		if !s.claimFresh(ctx, t, id) {
			s.logf("sweep %s: claim of %.12s too old to act on: left for a later pass", t.name, id)
			failed = append(failed, id)
			continue
		}
		err := agent.Delete(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			res.NotOurs++
		case err != nil:
			s.logf("sweep %s: delete %.12s: %v", t.name, id, err)
			failed = append(failed, id)
			continue
		default:
			res.Deleted++
		}
		done = append(done, id)
	}
	if err := s.release(ctx, t, failed); err != nil {
		return res, err
	}
	return res, s.forget(ctx, t, done)
}

// --- re-sealing a private repository's KV values ---

// reseal re-seals a private repository's KV values (its issues too) and
// name under the current epoch, once a member was removed: from then on
// only the current members' keys open them.
//
// It does so in bounded transactions, not one (#46): a large repository's
// keys may be more than a KV commit takes. Writes to the repository are
// refused meanwhile (its record names the old epoch, keyCurrent), so its
// values hold still. They are written, re-sealed, into the repository's
// next key space in batches; one small transaction then switches the
// record to the new epoch and space, and the old space is deleted in
// batches. A re-seal cut short before the switch is redone from the start
// (the next space is cleared first); one cut short after it is finished by
// retire.
func (s *Server) reseal(ctx context.Context, t *target) error {
	epochs := t.ring.Epochs()
	if !t.private() || len(epochs) == 0 || t.rr.Epoch >= epochs[0] {
		return nil
	}
	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	defer unlock()
	stored, err := s.repoRec(ctx, t)
	if err != nil {
		return err
	}
	if stored.Epoch != t.rr.Epoch || stored.Space != t.rr.Space {
		return nil // re-sealed already
	}
	_, short, _ := strings.Cut(t.name, "/")
	next := stored
	next.Epoch, next.Space, next.Retire = epochs[0], stored.Space+1, stored.KVKey()
	if err := t.ring.SealName(&next, short); err != nil {
		return err
	}
	oldCodec, newCodec := t.rp.Codec, mustCodec(t.ring, next)
	oldH, err := t.ring.NameHMAC(stored.Epoch)
	if err != nil {
		return err
	}
	newH, _ := t.ring.NameHMAC(next.Epoch)
	oldR, oldI := "r/"+stored.KVKey()+"/", "i/"+stored.KVKey()+"/"
	newR, newI := "r/"+next.KVKey()+"/", "i/"+next.KVKey()+"/"

	// Each batch checks that the record is still the one re-sealed from:
	// another instance's switch conflicts with it, and stops this one.
	still := func(tx store.MultiTx) error {
		b, found, err := tx.Get(ctx, t.org.Stream, []byte("repo/"+t.rr.ID))
		if err != nil {
			return err
		}
		var rr org.RepoRec
		if !found {
			return repo.ErrNoRepo
		}
		if err := json.Unmarshal(b, &rr); err != nil {
			return err
		}
		if rr.Epoch != stored.Epoch || rr.Space != stored.Space {
			return errResealed
		}
		return nil
	}
	// Leftovers of a re-seal cut short (perhaps under another epoch,
	// whose ref keys would differ) go first.
	if err := s.deletePrefixes(ctx, t, still, newR, newI); err != nil {
		return resealErr(err)
	}
	var kvs []store.KeyValue
	for _, p := range []string{oldR, oldI} {
		got, err := s.Streams.Scan(ctx, t.org.Stream, []byte(p))
		if err != nil {
			return err
		}
		kvs = append(kvs, got...)
	}
	var batch []store.KeyValue
	size := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
			if err := still(tx); err != nil {
				return err
			}
			for _, kv := range batch {
				if err := tx.Put(t.org.Stream, kv.Key, kv.Value); err != nil {
					return err
				}
			}
			return nil
		})
		batch, size = batch[:0], 0
		return err
	}
	for _, kv := range kvs {
		k := string(kv.Key)
		v, err := oldCodec.Open(k, kv.Value)
		if err != nil {
			return err
		}
		var nk string
		switch {
		case strings.HasPrefix(k, oldR+"ref/"):
			var e repo.RefEntry
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			nk = newR + "ref/" + newCodec.Name(e.Name)
		case strings.HasPrefix(k, oldR):
			nk = newR + strings.TrimPrefix(k, oldR)
		default:
			nk = newI + strings.TrimPrefix(k, oldI)
		}
		sealed, err := newCodec.Seal(nk, v)
		if err != nil {
			return err
		}
		if len(batch) >= s.resealBatchKeys() || (len(batch) > 0 && size+len(nk)+len(sealed) > s.resealBatchBytes()) {
			if err := flush(); err != nil {
				return resealErr(err)
			}
		}
		batch = append(batch, store.KeyValue{Key: []byte(nk), Value: sealed})
		size += len(nk) + len(sealed)
	}
	if err := flush(); err != nil {
		return resealErr(err)
	}
	err = s.Streams.Update(ctx, func(tx store.MultiTx) error {
		if err := still(tx); err != nil {
			return err
		}
		if err := tx.Delete(t.org.Stream, []byte(org.RepoName(short, true, oldH))); err != nil {
			return err
		}
		if err := tx.Put(t.org.Stream, []byte(org.RepoName(short, true, newH)), jsonBytes(next.ID)); err != nil {
			return err
		}
		rec := next
		rec.Name = ""
		return tx.Put(t.org.Stream, []byte("repo/"+next.ID), jsonBytes(rec))
	})
	if err != nil {
		return resealErr(err)
	}
	moved := *t
	moved.rr = &next
	if err := s.retireLocked(ctx, &moved); err != nil {
		s.logf("re-seal %s: deleting the old values: %v", t.name, err)
	}
	return nil
}

// errResealed stops a re-seal whose repository another one switched.
var errResealed = errors.New("re-sealed meanwhile")

func resealErr(err error) error {
	if errors.Is(err, errResealed) {
		return nil
	}
	return err
}

// repoRec reads t's repository record as committed.
func (s *Server) repoRec(ctx context.Context, t *target) (org.RepoRec, error) {
	var rr org.RepoRec
	b, found, err := s.Streams.Read(ctx, t.org.Stream, []byte("repo/"+t.rr.ID))
	if err != nil {
		return rr, err
	}
	if !found {
		return rr, repo.ErrNoRepo
	}
	return rr, json.Unmarshal(b, &rr)
}

// retire deletes the values of the key space t's last re-seal switched
// away from, in batches, and then clears the record's mark of it.
func (s *Server) retire(ctx context.Context, t *target) error {
	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	defer unlock()
	return s.retireLocked(ctx, t)
}

func (s *Server) retireLocked(ctx context.Context, t *target) error {
	old := t.rr.Retire
	if old == "" || old == t.rr.KVKey() {
		return nil
	}
	if err := s.deletePrefixes(ctx, t, nil, "r/"+old+"/", "i/"+old+"/"); err != nil {
		return err
	}
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		b, found, err := tx.Get(ctx, t.org.Stream, []byte("repo/"+t.rr.ID))
		if err != nil || !found {
			return err
		}
		var rr org.RepoRec
		if err := json.Unmarshal(b, &rr); err != nil {
			return err
		}
		if rr.Retire != old {
			return nil
		}
		rr.Retire = ""
		return tx.Put(t.org.Stream, []byte("repo/"+t.rr.ID), jsonBytes(rr))
	})
}

// deletePrefixes deletes every key under prefixes in t's organization's
// stream, in batches, each checking check (if set) first.
func (s *Server) deletePrefixes(ctx context.Context, t *target, check func(store.MultiTx) error, prefixes ...string) error {
	for _, p := range prefixes {
		kvs, err := s.Streams.Scan(ctx, t.org.Stream, []byte(p))
		if err != nil {
			return err
		}
		for len(kvs) > 0 {
			n := min(len(kvs), s.resealBatchKeys())
			err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
				if check != nil {
					if err := check(tx); err != nil {
						return err
					}
				}
				for _, kv := range kvs[:n] {
					if err := tx.Delete(t.org.Stream, kv.Key); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			kvs = kvs[n:]
		}
	}
	return nil
}

// Default re-seal batch bounds: well under what a KV commit is expected to
// take. 0G documents no per-commit limit, so they are kept small and can be
// tuned (Server.ResealBatchKeys, ResealBatchBytes).
const (
	defaultResealBatchKeys  = 256
	defaultResealBatchBytes = 512 << 10
)

func (s *Server) resealBatchKeys() int {
	if s.ResealBatchKeys > 0 {
		return s.ResealBatchKeys
	}
	return defaultResealBatchKeys
}

func (s *Server) resealBatchBytes() int {
	if s.ResealBatchBytes > 0 {
		return s.ResealBatchBytes
	}
	return defaultResealBatchBytes
}

func mustCodec(ring *org.Keyring, rr org.RepoRec) repo.Codec {
	c, _ := ring.Codec(rr)
	return c
}

func jsonBytes(v any) []byte { b, _ := json.Marshal(v); return b }

// --- the maintenance pass ---

// Maintain runs one maintenance pass over every organization that gave this
// gateway its maintenance key: for each repository, re-seal a private one
// after a removal, repack when it has minPacks packs or more (or holds packs
// sealed under an older epoch), and delete what is due.
func (s *Server) Maintain(ctx context.Context, minPacks int) error {
	recs, err := s.registry().Orgs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range recs {
		rec := &recs[i]
		agent, _, err := s.agent(ctx, rec)
		if err != nil || agent == nil {
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", rec.Name, err))
			}
			continue
		}
		errs = append(errs, s.maintainOrg(ctx, rec, agent, minPacks)...)
		closeAgent(agent)
	}
	s.sweepPrepared(ctx)
	return errors.Join(errs...)
}

// maintainOrg runs maintenance on each repository of rec with agent.
func (s *Server) maintainOrg(ctx context.Context, rec *org.Record, agent Agent, minPacks int) []error {
	ring, err := s.keyring(ctx, rec)
	if err != nil {
		return []error{err}
	}
	repos, err := org.Repos(ctx, s.Streams, *rec)
	if err != nil {
		return []error{err}
	}
	var errs []error
	for _, rr := range repos {
		name, err := ring.OpenName(rr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.maintainRepo(ctx, rec.Name, name, agent, minPacks); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", rec.Name, name, err))
		}
	}
	return errs
}

// preparedTTL is how long a prepared pack waits for its admin to store
// and commit it.
const preparedTTL = 24 * time.Hour

// sweepPrepared deletes prepared packs no admin committed within
// preparedTTL: an abandoned or failed admin repack leaves a whole merged
// pack on the gateway's disk, which nothing else removes (#52). Its pack
// id is recorded as an orphan of the organization first: the admin may
// have stored the pack without committing it, and maintenance then deletes
// it once it is past the grace period and live nowhere.
func (s *Server) sweepPrepared(ctx context.Context) {
	repos, _ := os.ReadDir(s.preparedDir())
	for _, r := range repos {
		dir := filepath.Join(s.preparedDir(), r.Name())
		ids, _ := os.ReadDir(dir)
		left := len(ids)
		for _, id := range ids {
			fi, err := id.Info()
			if err != nil || s.now().Sub(fi.ModTime()) <= preparedTTL {
				continue
			}
			p := filepath.Join(dir, id.Name())
			if err := s.orphanPrepared(ctx, p, id.Name()); err != nil {
				s.logf("prepared %s: recording it as an orphan: %v", id.Name(), err)
				continue // kept, and tried again at the next pass
			}
			if os.RemoveAll(p) == nil {
				left--
			}
		}
		if left == 0 {
			os.Remove(dir)
		}
	}
}

// orphanPrepared records the pack of the preparation at dir as an orphan of
// its repository's organization.
func (s *Server) orphanPrepared(ctx context.Context, dir, id string) error {
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil // nothing to go on: an incomplete preparation
	}
	var p prepared
	if err := json.Unmarshal(b, &p); err != nil {
		return nil
	}
	orgName, _, _ := strings.Cut(p.Repo, "/")
	rec, err := s.registry().Lookup(ctx, orgName)
	if errors.Is(err, org.ErrNoOrg) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		return org.Orphan(tx, *rec, id, s.now().Unix())
	})
}

func (s *Server) maintainRepo(ctx context.Context, orgName, name string, agent Agent, minPacks int) error {
	t, err := s.resolve(ctx, orgName, name)
	if err != nil {
		return err
	}
	if t, err = s.current(ctx, t); err != nil {
		return err
	}
	if _, err := s.repackRepo(ctx, t, false, minPacks); err != nil && !errors.Is(err, repo.ErrStale) {
		return fmt.Errorf("repack: %w", err)
	}
	res, err := s.sweep(ctx, t, agent)
	if res.Deleted+res.NotOurs > 0 {
		s.logf("sweep %s: deleted %d, not the account's %d", t.name, res.Deleted, res.NotOurs)
	}
	return err
}

// RunMaintenance runs Maintain every interval until ctx ends.
func (s *Server) RunMaintenance(ctx context.Context, every time.Duration, minPacks int) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := s.Maintain(ctx, minPacks); err != nil {
			s.logf("maintenance: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

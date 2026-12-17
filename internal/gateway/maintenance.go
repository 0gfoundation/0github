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

// lockPrepared serializes making, serving and expiring the preparation at
// dir (#52): a sweep cannot remove one renewed after it looked.
func (s *Server) lockPrepared(dir string) func() { return s.lock("prepared:" + dir) }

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
	defer s.lockPrepared(dir)()
	// Other preparations of the repository are left be: one whose merged
	// packs are still live can still commit (#52). Abandoned ones expire.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// A preparation made again (the same id) gets its full time anew.
	now := s.now()
	defer os.Chtimes(dir, now, now)
	// Both files are written aside and renamed into place, never
	// rewritten: a download of the same id already under way keeps
	// reading the file it opened (#100), and a commit never reads a
	// half-written meta.json. The pack goes first, so a meta.json always
	// has its pack.
	in, err := os.Open(stored)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	if err := s.replaceFile(dir, "pack", in); err != nil {
		return nil, err
	}
	js, _ := json.Marshal(p)
	if err := s.replaceFile(dir, "meta.json", bytes.NewReader(js)); err != nil {
		return nil, err
	}
	return &RepackResponse{Prepared: &Prepared{ID: id, Size: size, Merged: len(st.Packs)}}, nil
}

// replaceFile atomically replaces dir/name with src's contents: written to
// a temporary file in dir, then renamed over it. Readers that already
// opened the old file keep reading it whole.
func (s *Server) replaceFile(dir, name string, src io.Reader) error {
	out, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	if s.preparedWriting != nil {
		s.preparedWriting(name)
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(out.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		os.Remove(out.Name())
	}
	return err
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
	var f *os.File
	if err == nil {
		// Opened under the preparation's lock: a sweep removing it
		// after leaves this download whole.
		var path string
		unlock := s.lockPrepared(s.preparedPath(t, r.PathValue("id")))
		if _, path, err = s.loadPrepared(t, r.PathValue("id")); err == nil {
			if f, err = os.Open(path); err != nil {
				err = fail(http.StatusNotFound, "no prepared pack %s: repack again", r.PathValue("id"))
			}
		}
		unlock()
	}
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	defer f.Close()
	if s.preparedServing != nil {
		s.preparedServing()
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	fi, _ := f.Stat()
	http.ServeContent(w, r, "pack", fi.ModTime(), f)
}

// commitPrepared swaps in a prepared pack an admin stored. Only the new
// route can return deletion claims: older clients would delete without
// first starting their claims.
func (s *Server) commitPrepared(canSweep bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req CommitRequest
		c, err := s.authJSON(r, &req)
		var resp *RepackResponse
		if err == nil && !canSweep && !req.NoSweep {
			err = errLegacyCleanup
		}
		if err == nil {
			resp, err = s.doCommitPrepared(r.Context(), c, r.PathValue("org"), r.PathValue("name"), r.PathValue("id"), !req.NoSweep)
			s.logf("repack %s/%s commit by %s: %v", r.PathValue("org"), r.PathValue("name"), c.User, err)
		}
		s.reply(w, resp, err)
	}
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
	ours, err := s.Ledger.Holds(ctx, id, t.org.Account)
	if err != nil {
		return nil, err
	}
	if !ours {
		return nil, fail(http.StatusBadRequest, "pack %s is not a published file of %s's 0G account: upload it with a key of that account first", id, t.org.Name)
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
	resp := &RepackResponse{Merged: len(p.Merged), Pack: &entry}
	if !sweep {
		return resp, nil
	}
	// The repack is committed whatever happens here: an error is the
	// cleanup's, answered beside the result rather than in place of it,
	// which would tell the admin the repack failed (#51).
	if err := s.claimDue(ctx, t, c, resp); err != nil {
		s.logf("repack %s: committed, but claiming what is due failed: %v", t.name, err)
		resp.CleanupError = err.Error()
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

// due lists this repository's retired packs and the organization's
// orphans that are past grace and not live. It also returns all those
// pack IDs before filtering, to identify related deletion claims.
func (s *Server) due(ctx context.Context, t *target) ([]string, map[string]bool, error) {
	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, nil, err
	}
	orphans, err := org.Orphans(ctx, s.Streams, *t.org)
	if err != nil {
		return nil, nil, err
	}
	cutoff := s.now().Add(-s.grace()).Unix()
	related := make(map[string]bool, len(st.Retired)+len(orphans))
	var out []string
	for _, r := range st.Retired {
		related[r.ID] = true
		if r.Time <= cutoff {
			out = append(out, r.ID)
		}
	}
	for id, at := range orphans {
		related[id] = true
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
			return nil, nil, err
		}
		if !live {
			dead = append(dead, id)
		}
	}
	return dead, related, nil
}

// Four keys are needed to acknowledge one retired pack with an orphan
// record. Stay within that minimum budget for reservations and fence
// pruning too, without probing the store or retrying failed commits.
const cleanupBatchKeys = 4

// forget acknowledges each pack in one guarded repo transaction. A
// failed commit must not lose its retired record while leaving the claim
// behind. Nor may a late acknowledgement clear another cleanup's mark.
func (s *Server) forget(ctx context.Context, t *target, ids []string, attempt string) error {
	if len(ids) == 0 {
		return nil
	}
	for done, id := range ids {
		finish := func(ctx context.Context, tx store.Tx) error {
			key := []byte(deletingPrefix + id)
			v, found, err := tx.Get(ctx, key)
			if err != nil {
				return err
			}
			d := claimOf(v)
			if !found || d.attempt != attempt || (d.phase != deletionStarted && d.phase != deletionStartedWithOrphan) {
				return fail(http.StatusConflict, "pack %.12s has no started deletion for this cleanup", id)
			}
			if d.phase != deletionStartedWithOrphan {
				if err := tx.Delete([]byte("orphan/" + id)); err != nil {
					return err
				}
			}
			if err := tx.Delete(key); err != nil {
				return err
			}
			return tx.Put([]byte(deletedPrefix+id), deletedFence(s.now()))
		}
		if err := t.rp.Also(finish).Forget(ctx, id); err != nil {
			return fmt.Errorf("acknowledging deletions (%d of %d already confirmed): %w", done, len(ids), err)
		}
	}
	if err := s.pruneDeletedFences(ctx, t.org, ids); err != nil {
		return fmt.Errorf("deletions acknowledged, but pruning old fences failed: %w", err)
	}
	return nil
}

// Prune independently of acknowledgements, so a backlog or a failed
// pruning commit cannot strand a pack whose deletion was confirmed.
func (s *Server) pruneDeletedFences(ctx context.Context, rec *org.Record, keep []string) error {
	fences, err := s.Streams.Scan(ctx, rec.Stream, []byte(deletedPrefix))
	if err != nil {
		return err
	}
	kept := make(map[string]bool, len(keep))
	for _, id := range keep {
		kept[deletedPrefix+id] = true
	}
	now := s.now()
	expired := fences[:0]
	for _, fence := range fences {
		at, _, _ := strings.Cut(string(fence.Value), "-")
		if n, err := strconv.ParseInt(at, 10, 64); err == nil && now.Sub(time.Unix(n, 0)) > 2*s.grace() && !kept[string(fence.Key)] {
			expired = append(expired, fence)
		}
	}
	for batch := range slices.Chunk(expired, cleanupBatchKeys) {
		if err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
			for _, fence := range batch {
				v, found, err := tx.Get(ctx, rec.Stream, fence.Key)
				if err != nil {
					return err
				}
				if found && bytes.Equal(v, fence.Value) {
					if err := tx.Delete(rec.Stream, fence.Key); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// deletingPrefix marks a pack being deleted: deleting/<id> →
// "<unix nanoseconds>ns-<attempt>-<phase>". Older marks may already
// have been acted on, so they cannot safely be taken over.
const deletingPrefix = "deleting/"

const (
	deletionReserved          = "reserved"
	deletionStarted           = "started"
	deletionStartedWithOrphan = "started_orphan"
	deletionRetryable         = "retryable"
	deletionRetrySpent        = "retry_spent"
	deletionAttemptBytes      = 8
)

// Keep any orphan recorded after a delete was started, including one
// written in the same second or by a gateway with a different clock.
func (s *Server) recordPackOrphan(ctx context.Context, rec *org.Record, id string) error {
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		key := []byte(deletingPrefix + id)
		v, found, err := tx.Get(ctx, rec.Stream, key)
		if err != nil {
			return err
		}
		d := claimOf(v)
		if found && (d.phase == deletionStarted || d.phase == deletionRetryable) {
			if d.phase == deletionStarted {
				d.phase = deletionStartedWithOrphan
			} else {
				d.phase = deletionRetrySpent // do not retry against a known reupload
			}
			if err := tx.Put(rec.Stream, key, d.value()); err != nil {
				return err
			}
		}
		return org.Orphan(tx, *rec, id, s.now().Unix())
	})
}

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

// A claim of a pack for deletion, as deleting/<id> holds it.
type deletion struct {
	at      time.Time
	attempt string
	phase   string
}

func (d deletion) value() []byte {
	return []byte(strconv.FormatInt(d.at.UnixNano(), 10) + "ns-" + d.attempt + "-" + d.phase)
}

func claimOf(v []byte) deletion {
	at, rest, precise := strings.Cut(string(v), "ns-")
	if !precise {
		return deletion{}
	}
	attempt, phase, _ := strings.Cut(rest, "-")
	n, err := strconv.ParseInt(at, 10, 64)
	if err != nil || attempt == "" {
		return deletion{}
	}
	return deletion{time.Unix(0, n), attempt, phase}
}

func newAttempt() string {
	var b [deletionAttemptBytes]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// claim reserves due packs in bounded transactions that check whether
// they are live anywhere in the organization.
//
// Only an unstarted claim can be taken over after the grace period. An
// unconfirmed delete may still land, however old its claim: 0G deletes
// by content ID, unconditionally (#15).
func (s *Server) claim(ctx context.Context, t *target, ids []string, attempt string) ([]string, error) {
	var claimed []string
	for batch := range slices.Chunk(ids, cleanupBatchKeys) {
		var reserved []string
		err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
			reserved = reserved[:0]
			kvs, err := tx.Scan(ctx, t.org.Stream, []byte("r/"))
			if err != nil {
				return err
			}
			live := repo.LivePacks(kvs)
			now := s.now()
			mark := deletion{now, attempt, deletionReserved}.value()
			for _, id := range batch {
				if live[id] {
					continue
				}
				v, found, err := tx.Get(ctx, t.org.Stream, []byte(deletingPrefix+id))
				if err != nil {
					return err
				}
				if found {
					d := claimOf(v)
					if d.phase != deletionReserved || now.Sub(d.at) < s.grace() {
						continue
					}
				}
				if err := tx.Put(t.org.Stream, []byte(deletingPrefix+id), mark); err != nil {
					return err
				}
				reserved = append(reserved, id)
			}
			return nil
		})
		if err != nil {
			// Do not hand out a partial deletion list. Any reservations
			// that committed can expire and be taken over normally.
			return nil, fmt.Errorf("reserving packs for deletion: %w", err)
		}
		claimed = append(claimed, reserved...)
	}
	return claimed, nil
}

// claimCleanup reports only claims related to this repository's cleanup.
// An active reservation is a wait for maintenance, not an admin error.
func (s *Server) claimCleanup(ctx context.Context, t *target, attempt string) (claimed, pending []string, heldReservations int, err error) {
	due, related, err := s.due(ctx, t)
	if err != nil {
		return nil, nil, 0, err
	}
	claimed, err = s.claim(ctx, t, due, attempt)
	if err != nil || len(related) == 0 {
		return claimed, nil, 0, err
	}
	marks, err := s.Streams.Scan(ctx, t.org.Stream, []byte(deletingPrefix))
	if err != nil {
		return nil, nil, 0, fmt.Errorf("listing pending deletions: %w", err)
	}
	now := s.now()
	for _, mark := range marks {
		id := strings.TrimPrefix(string(mark.Key), deletingPrefix)
		if !related[id] {
			continue
		}
		d := claimOf(mark.Value)
		if d.phase != deletionReserved {
			pending = append(pending, id)
		} else if d.attempt != attempt && now.Sub(d.at) < s.grace() {
			heldReservations++
		}
	}
	return claimed, pending, heldReservations, nil
}

// deleting reports, in a push's transaction on the organization's stream,
// whether pack id is claimed for deletion: at any age, until forgotten.
func (s *Server) deleting(ctx context.Context, tx store.Tx, id string) (bool, error) {
	_, found, err := tx.Get(ctx, []byte(deletingPrefix+id))
	return found, err
}

// startDelete turns a reservation into a non-expiring claim before the
// storage call. Taking over a reservation and starting it contend on the
// same KV key, so only one can win, even on different gateways.
func (s *Server) startDelete(ctx context.Context, t *target, id, attempt string) (bool, error) {
	key := []byte(deletingPrefix + id)
	var started bool
	err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
		started = false
		v, found, err := tx.Get(ctx, t.org.Stream, key)
		if err != nil || !found {
			return err
		}
		d := claimOf(v)
		if d.phase != deletionReserved || d.attempt != attempt {
			return nil
		}
		// Round half up so a fresh claim can start even at 1 ns of grace.
		if grace := s.grace(); grace > 0 && s.now().Sub(d.at) >= grace-grace/2 {
			return nil
		}
		d.phase = deletionStarted
		started = true
		return tx.Put(t.org.Stream, key, d.value())
	})
	return started, err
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
			return fail(http.StatusConflict, "the merged pack %.12s is being cleaned up: repack again later", id)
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

// Admins acknowledge their own deletion. Claim marks are visible in KV;
// knowing the token does not let a different signer finish the attempt.
func (c caller) deleteAttempt(claim string) string {
	return c.Signer + ":" + claim
}

func (s *Server) claimDue(ctx context.Context, t *target, c caller, resp *RepackResponse) error {
	claim := newAttempt()
	claimed, pending, _, err := s.claimCleanup(ctx, t, c.deleteAttempt(claim))
	if err != nil {
		return err
	}
	resp.Due, resp.Pending, resp.Claim = claimed, pending, claim
	return nil
}

var errLegacyCleanup = fail(http.StatusConflict, "pack cleanup requires an updated 0git: upgrade it or use -no-sweep")

func (s *Server) legacyDue(w http.ResponseWriter, _ *http.Request) {
	s.reply(w, nil, errLegacyCleanup)
}

func (s *Server) dueHandler(w http.ResponseWriter, r *http.Request) {
	c, err := s.authJSON(r, nil)
	var t *target
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	resp := RepackResponse{}
	if err == nil {
		err = s.claimDue(r.Context(), t, c, &resp)
	}
	s.reply(w, resp, err)
}

func (s *Server) startDeleteHandler(w http.ResponseWriter, r *http.Request) {
	var req StartDeleteRequest
	c, err := s.authJSON(r, &req)
	var t *target
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil && (req.ID == "" || req.Claim == "") {
		err = fail(http.StatusBadRequest, "a pack ID and deletion claim are required")
	}
	if err == nil && c.KeyOrg != t.org.Name {
		err = fail(http.StatusForbidden, "sign with a storage key linked to %s to delete packs", t.org.Name)
	}
	var started bool
	if err == nil {
		started, err = s.startDelete(r.Context(), t, req.ID, c.deleteAttempt(req.Claim))
		if err == nil && !started {
			err = fail(http.StatusConflict, "the deletion claim for pack %.12s expired or is no longer available to start", req.ID)
		}
	}
	s.reply(w, StartDeleteResponse{Started: started}, err)
}

// forgetHandler accepts the deleting client's acknowledgement of a
// definitive storage result. A new copy may already have been uploaded;
// its presence tells us nothing about the previous delete.
func (s *Server) forgetHandler(w http.ResponseWriter, r *http.Request) {
	var req ForgetRequest
	c, err := s.authJSON(r, &req)
	var t *target
	if err == nil {
		t, err = s.repackAuth(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil && req.Claim == "" {
		err = fail(http.StatusBadRequest, "a started deletion claim is required")
	}
	if err == nil {
		err = s.forget(r.Context(), t, req.IDs, c.deleteAttempt(req.Claim))
	}
	s.reply(w, map[string]int{"forgotten": len(req.IDs)}, err)
}

// sweep deletes what is due with the maintenance key and forgets it.
// An unconfirmed delete stays claimed; it is not safe to take it over.
func (s *Server) sweep(ctx context.Context, t *target, agent Agent) (repack.SweepResult, error) {
	var res repack.SweepResult
	attempt := newAttempt()
	due, pending, heldReservations, err := s.claimCleanup(ctx, t, attempt)
	if err != nil {
		return res, err
	}
	res.Waiting = len(pending) + heldReservations
	var done []string
	var errs []error
	for _, id := range due {
		started, err := s.startDelete(ctx, t, id, attempt)
		if err != nil {
			errs = append(errs, fmt.Errorf("start deleting %.12s: %w", id, err))
			res.Waiting++
			continue
		}
		if !started {
			s.logf("sweep %s: claim of %.12s expired or no longer available to start", t.name, id)
			res.Waiting++
			continue
		}
		err = agent.Delete(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			res.NotOurs++
		case err != nil:
			errs = append(errs, fmt.Errorf("delete %.12s (left claimed: the outcome is unconfirmed): %w", id, err))
			errs = append(errs, s.queueDeleteRetry(ctx, t.org, id, attempt))
			res.Waiting++
			continue
		default:
			res.Deleted++
		}
		done = append(done, id)
	}
	errs = append(errs, s.forget(ctx, t, done, attempt))
	return res, errors.Join(errs...)
}

// --- re-sealing a private repository's KV values ---

// A removal starts a new epoch. Writes seal under it at once (the codec
// opens every epoch the gateway holds), and the values still sealed under
// an older one are rewritten in the background, a few at a time (#87):
// each batch is its own transaction, each value in it replaced only if it
// is still what was read. There is no switch to make, so a rewrite cut
// short is simply carried on by the next one, two at once (two gateways)
// only repeat each other's work, and a reader always sees every value,
// old or new. Once none is left under an older epoch, the record's epoch
// and sealed name follow, in one small transaction.

// Bounds on one rewrite transaction; 0 in the fields is the default.
const (
	defaultRewriteKeys  = 256
	defaultRewriteBytes = 512 << 10
)

func (s *Server) rewriteBounds() (keys, bytes int) {
	keys, bytes = s.rewriteKeys, s.rewriteBytes
	if keys <= 0 {
		keys = defaultRewriteKeys
	}
	if bytes <= 0 {
		bytes = defaultRewriteBytes
	}
	return keys, bytes
}

// rewriteLater re-seals t in the background. If a re-seal of it is under
// way here already, that one runs again when done (with t resolved anew):
// a request under a newer epoch than it started with is not dropped.
func (s *Server) rewriteLater(t *target) {
	if s.noBackground {
		return
	}
	key := t.org.Name + "/" + t.rr.ID
	s.bgMu.Lock()
	if s.stopping {
		s.bgMu.Unlock()
		return
	}
	if _, busy := s.rewrites[key]; busy {
		s.rewrites[key] = true
		s.bgMu.Unlock()
		return
	}
	if s.rewrites == nil {
		s.rewrites = map[string]bool{}
	}
	if s.bgCtx == nil {
		s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	}
	s.rewrites[key] = false
	ctx := s.bgCtx
	s.background.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.background.Done()
		orgName, short, _ := strings.Cut(t.name, "/")
		for {
			rctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			if err := s.rewrite(rctx, t); err != nil && ctx.Err() == nil {
				s.logf("re-seal %s: %v", t.name, err)
			}
			cancel()
			s.bgMu.Lock()
			again := s.rewrites[key] && ctx.Err() == nil
			if !again {
				delete(s.rewrites, key)
				s.bgMu.Unlock()
				return
			}
			s.rewrites[key] = false
			s.bgMu.Unlock()
			nt, err := s.resolve(ctx, orgName, short)
			if err != nil {
				s.logf("re-seal %s: %v", t.name, err)
				s.bgMu.Lock()
				delete(s.rewrites, key)
				s.bgMu.Unlock()
				return
			}
			t = nt
		}
	}()
}

// WaitBackground waits for the background work this gateway started (the
// re-seals) to finish.
func (s *Server) WaitBackground() { s.background.Wait() }

// StopBackground prevents new background re-seals and cancels those running.
// The returned channel closes when they have finished (#53).
func (s *Server) StopBackground() <-chan struct{} {
	s.bgMu.Lock()
	s.stopping = true
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.bgMu.Unlock()
	done := make(chan struct{})
	go func() { s.WaitBackground(); close(done) }()
	return done
}

// rewriteItem is one value to re-seal: from where it is, as it was read,
// to its key under the current epoch (a ref's name changes with it).
type rewriteItem struct {
	from, to   []byte
	was, value []byte
}

// errNewerEpoch stops a rewrite whose epoch another removal superseded:
// the next rewrite seals under the newer one.
var errNewerEpoch = errors.New("a newer content key was made meanwhile")

// rewrite re-seals t's KV values (its issues too) still sealed under an
// older epoch, then its record and name.
func (s *Server) rewrite(ctx context.Context, t *target) error {
	codec, ok := t.rp.Codec.(*org.EpochCodec)
	if !t.private() || !ok || t.rr.Epoch >= t.epoch {
		return nil
	}
	repoP, issueP := "r/"+t.rr.ID+"/", t.rp.IssuePrefix()
	refP := repoP + "ref/"
	maxKeys, maxBytes := s.rewriteBounds()
	for range 3 {
		var items []rewriteItem
		for _, p := range []string{repoP, issueP} {
			kvs, err := s.Streams.Scan(ctx, t.org.Stream, []byte(p))
			if err != nil {
				return err
			}
			for _, kv := range kvs {
				k := string(kv.Key)
				if codec.Current(k, kv.Value) {
					continue
				}
				plain, err := codec.Open(k, kv.Value)
				if err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				to := k
				if strings.HasPrefix(k, refP) {
					var e repo.RefEntry
					if err := json.Unmarshal(plain, &e); err != nil {
						return fmt.Errorf("%s: %w", k, err)
					}
					to = refP + codec.Name(e.Name)
				}
				sealed, err := codec.Seal(to, plain)
				if err != nil {
					return err
				}
				items = append(items, rewriteItem{from: kv.Key, to: []byte(to), was: kv.Value, value: sealed})
			}
		}
		if len(items) == 0 {
			if err := s.finishRewrite(ctx, t); err != nil {
				return fmt.Errorf("recording the re-seal (one commit of 3 keys): %w", err)
			}
			return nil
		}
		for len(items) > 0 {
			n, keys, size := 0, 0, 0
			for n < len(items) {
				it := items[n]
				k, b := 1, len(it.to)+len(it.value)
				if string(it.from) != string(it.to) {
					k, b = 2, b+len(it.from)
				}
				// A value over the byte bound goes alone: it cannot be
				// split, and the commit takes it as any write of it does.
				if n > 0 && (keys+k > maxKeys || size+b > maxBytes) {
					break
				}
				n, keys, size = n+1, keys+k, size+b
			}
			if err := s.rewriteBatch(ctx, t, items[:n]); err != nil {
				if errors.Is(err, errNewerEpoch) {
					return nil
				}
				// A store may take fewer keys a commit than the bound
				// (zg_kv's max_commit_keys): halve it and try again,
				// down to one value (with its ref's move) a commit.
				if n > 1 && ctx.Err() == nil {
					maxKeys = max(keys/2, 1)
					continue
				}
				return err
			}
			items = items[n:]
		}
	}
	return errors.New("values are still sealed under an older key after three passes")
}

// rewriteBatch replaces each value of batch still as it was read, in one
// transaction under the epoch t seals with.
func (s *Server) rewriteBatch(ctx context.Context, t *target, batch []rewriteItem) error {
	return s.Streams.Update(ctx, func(tx store.MultiTx) error {
		if err := s.epochStill(ctx, tx, t); err != nil {
			return err
		}
		for _, it := range batch {
			v, found, err := tx.Get(ctx, t.org.Stream, it.from)
			if err != nil {
				return err
			}
			if !found || !bytes.Equal(v, it.was) {
				continue // written (under the current key) or deleted since
			}
			if string(it.from) != string(it.to) {
				if err := tx.Delete(t.org.Stream, it.from); err != nil {
					return err
				}
			}
			if err := tx.Put(t.org.Stream, it.to, it.value); err != nil {
				return err
			}
		}
		return nil
	})
}

// epochStill fails with errNewerEpoch if the organization's current epoch
// is no longer the one t seals with.
func (s *Server) epochStill(ctx context.Context, tx store.MultiTx, t *target) error {
	b, found, err := tx.Get(ctx, t.org.Stream, []byte("crypt/current"))
	if err != nil || !found {
		return err
	}
	if cur, _ := strconv.ParseUint(string(b), 10, 32); uint32(cur) != t.epoch {
		return errNewerEpoch
	}
	return nil
}

// finishRewrite records that every value of t is under its epoch: the
// record's epoch and sealed name, and the name's index entry, follow.
func (s *Server) finishRewrite(ctx context.Context, t *target) error {
	_, short, _ := strings.Cut(t.name, "/")
	err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
		if err := s.epochStill(ctx, tx, t); err != nil {
			return err
		}
		b, found, err := tx.Get(ctx, t.org.Stream, []byte("repo/"+t.rr.ID))
		if err != nil {
			return err
		}
		if !found {
			return repo.ErrNoRepo
		}
		var rr org.RepoRec
		if err := json.Unmarshal(b, &rr); err != nil {
			return err
		}
		if rr.Epoch >= t.epoch {
			return nil
		}
		oldH, err := t.ring.NameHMAC(rr.Epoch)
		if err != nil {
			return err
		}
		newH, err := t.ring.NameHMAC(t.epoch)
		if err != nil {
			return err
		}
		next := rr
		next.Epoch = t.epoch
		if err := t.ring.SealName(&next, short); err != nil {
			return err
		}
		next.Name = ""
		if err := tx.Delete(t.org.Stream, []byte(org.RepoName(short, true, oldH))); err != nil {
			return err
		}
		if err := tx.Put(t.org.Stream, []byte(org.RepoName(short, true, newH)), jsonBytes(next.ID)); err != nil {
			return err
		}
		return tx.Put(t.org.Stream, []byte("repo/"+next.ID), jsonBytes(next))
	})
	if errors.Is(err, errNewerEpoch) {
		return nil
	}
	return err
}

func jsonBytes(v any) []byte { b, _ := json.Marshal(v); return b }

// --- the maintenance pass ---

// Maintain runs one maintenance pass over every organization: for each
// repository, re-seal a private one after a removal; and, where the
// organization gave this gateway its maintenance key, repack when it has
// minPacks packs or more (or holds packs sealed under an older epoch), and
// delete what is due.
func (s *Server) Maintain(ctx context.Context, minPacks int) error {
	recs, err := s.registry().Orgs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range recs {
		rec := &recs[i]
		if rec.Pending() {
			continue
		}
		agent, _, err := s.agent(ctx, rec)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", rec.Name, err))
		case agent == nil:
			// No maintenance key: no blobs to repack or delete, but
			// values under an older key are still re-sealed (#87).
			errs = append(errs, s.rewriteOrg(ctx, rec)...)
		default:
			if err := s.retryDeletes(ctx, rec, agent); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", rec.Name, err))
			}
			errs = append(errs, s.maintainOrg(ctx, rec, agent, minPacks)...)
			closeAgent(agent)
		}
		ids, err := s.interruptedDeletes(ctx, rec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: listing interrupted deletions: %w", rec.Name, err))
		} else if len(ids) > 0 {
			s.logf("sweep %s: %d started or legacy deletion claim(s) still pending; see recover-delete", rec.Name, len(ids))
		}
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

// rewriteOrg re-seals each private repository of rec that holds values
// under an older epoch than its newest.
func (s *Server) rewriteOrg(ctx context.Context, rec *org.Record) []error {
	if rec.Pending() {
		return nil
	}
	ring, err := s.keyring(ctx, rec)
	if err != nil {
		return []error{fmt.Errorf("%s: %w", rec.Name, err)}
	}
	epochs := ring.Epochs()
	if len(epochs) == 0 {
		return nil
	}
	repos, err := org.Repos(ctx, s.Streams, *rec)
	if err != nil {
		return []error{fmt.Errorf("%s: %w", rec.Name, err)}
	}
	var errs []error
	for _, rr := range repos {
		if rr.Visibility != org.Private || rr.Epoch >= epochs[0] {
			continue
		}
		name, err := ring.OpenName(rr)
		if err == nil {
			var t *target
			if t, err = s.resolve(ctx, rec.Name, name); err == nil {
				err = s.rewrite(ctx, t)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s re-seal: %w", rec.Name, err))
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
			if strings.Contains(id.Name(), ".expired-") {
				os.RemoveAll(filepath.Join(dir, id.Name())) // a sweep's cut short
				left--
				continue
			}
			fi, err := id.Info()
			if err != nil || s.now().Sub(fi.ModTime()) <= preparedTTL {
				continue
			}
			if s.preparedExpiring != nil {
				s.preparedExpiring(id.Name())
			}
			if s.expirePrepared(ctx, filepath.Join(dir, id.Name()), id.Name()) {
				left--
			}
		}
		if left == 0 {
			os.Remove(dir)
		}
	}
}

// expirePrepared removes the preparation at dir if it is still expired,
// checked again under its lock (a renewal may have come since it was
// listed). Its pack is recorded as an orphan first, and the directory moved
// aside before it is removed: a renewal after never reuses the path being
// deleted.
func (s *Server) expirePrepared(ctx context.Context, dir, id string) bool {
	unlock := s.lockPrepared(dir)
	fi, err := os.Stat(dir)
	if err != nil || s.now().Sub(fi.ModTime()) <= preparedTTL {
		unlock()
		return false
	}
	if err := s.orphanPrepared(ctx, dir, id); err != nil {
		unlock()
		s.logf("prepared %s: recording it as an orphan: %v", id, err)
		return false // kept, and tried again at the next pass
	}
	aside := dir + ".expired-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	err = os.Rename(dir, aside)
	unlock()
	if err != nil {
		return false
	}
	os.RemoveAll(aside)
	return true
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
	return s.recordPackOrphan(ctx, rec, id)
}

func (s *Server) maintainRepo(ctx context.Context, orgName, name string, agent Agent, minPacks int) error {
	t, err := s.resolve(ctx, orgName, name)
	if err != nil {
		return err
	}
	// Values still under an older key are re-sealed here, not left to a
	// write's background run.
	if err := s.rewrite(ctx, t); err != nil {
		return fmt.Errorf("re-seal: %w", err)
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
	for ctx.Err() == nil {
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

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/packsync"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	resp, err := s.doPush(r)
	s.reply(w, resp, err)
}

// doPush checks and applies a push:
//
//  1. authenticate the whole body, signed by a storage key linked to a
//     member of the repository's organization; check every signed
//     statement;
//  2. refuse at once a caller who could not write (the decisive check is
//     step 6's);
//  3. check, with 0G, that the pack the body carries is a file the
//     organization's account holds: its bytes have the blob id the request
//     names, and the account holds a published copy. The signing key is
//     the account's (checked when it was linked), so the organization owns
//     and pays for the file. 0G shows a file's uploading key only to its
//     own account, so the key itself is not checked;
//  4. open a private repository's sealed pack, under the current epoch;
//  5. bring the repository's mirror up to date and index the pack into it:
//     this validates the pack, and gives the gateway the objects to check
//     each new ref is complete and to tell a fast-forward from a rewrite;
//  6. commit, the ACL and the member's role read and enforced inside the
//     transaction.
func (s *Server) doPush(r *http.Request) (result *PushResponse, _ error) {
	ctx := r.Context()
	// The request's signature and its refs' statements are timed against
	// its arrival, not against when the body finished arriving or the
	// repository's lock came free: a large or contended push is not
	// refused as too old for the time it took here (#50).
	arrival := s.now()
	maxPush := s.MaxPush
	if maxPush == 0 {
		maxPush = 2 << 30
	}
	body, err := os.CreateTemp(s.tmpDir(), "push-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(body.Name())
	defer body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(body, h), io.LimitReader(r.Body, maxPush+1))
	if err != nil {
		return nil, err
	}
	if n > maxPush {
		return nil, fail(http.StatusRequestEntityTooLarge, "push larger than %d bytes", maxPush)
	}
	bodySHA := hex.EncodeToString(h.Sum(nil))
	signer, err := authenticate(r, bodySHA, arrival, s.window())
	if err != nil {
		if errors.Is(err, errClock) {
			s.orphanMistimed(ctx, r, bodySHA, body, n)
		}
		return nil, fail(http.StatusUnauthorized, "%v", err)
	}
	c, err := s.identify(ctx, signer)
	if err != nil {
		return nil, err
	}
	t, err := s.writable(ctx, c, r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	if c.KeyOrg != t.org.Name {
		return nil, fail(http.StatusForbidden, "permission denied: push with a storage key of %s's account, linked with `0git org link %s`", t.org.Name, t.org.Name)
	}

	req, stored, storedSHA, err := s.unframe(body, n)
	if err != nil {
		return nil, err
	}
	if stored != "" {
		defer os.Remove(stored)
	}
	if (stored == "") != (req.Pack == "") {
		return nil, fail(http.StatusBadRequest, "the request's pack id and its body disagree")
	}
	if stored != "" {
		// From here the caller is a member, and the pack a file of the
		// organization's account if they uploaded it: unless the push
		// records it, it is recorded as an orphan, for maintenance to
		// delete once it is past the grace period and live nowhere. The
		// client deletes nothing, since another push may have stored the
		// same content under the same id.
		defer func() {
			if result != nil && result.Pack != nil {
				return
			}
			s.recordOrphan(ctx, t, stored, req.Pack)
		}()
	}

	unlock := s.lock(t.org.Name + "/" + t.rr.ID)
	defer unlock()

	st, err := t.rp.Load(ctx)
	if err != nil {
		return nil, err
	}
	if st.ACL == nil {
		return nil, fail(http.StatusNotFound, "%s has no permissions here", t.name)
	}
	role, err := s.orgRole(ctx, t.org, c.User)
	if err != nil {
		return nil, err
	}
	if effective(st.ACL, role, c.User) < repo.RoleWriter {
		return nil, fail(http.StatusForbidden, "permission denied: %s may not write %s", c.User, t.name)
	}

	var pack *repo.PackEntry
	packPath := ""
	var fence []byte
	if stored != "" {
		// Read before the upload is checked: if maintenance deletes this
		// content after the check, the push's transaction sees the fence
		// changed (deletedFence) and refuses to record it.
		if fence, _, err = s.Streams.Read(ctx, t.org.Stream, []byte(deletedPrefix+strings.TrimPrefix(req.Pack, "0x"))); err != nil {
			return nil, err
		}
		if pack, packPath, err = s.checkPack(ctx, t, c, req.Pack, stored, storedSHA); err != nil {
			return nil, err
		}
		if packPath != stored {
			defer os.Remove(packPath)
		}
	}

	g, st, err := s.mirror(ctx, t, st)
	if err != nil {
		return nil, err
	}
	if pack != nil {
		if pack.Objects, err = gitx.PackCount(packPath); err != nil {
			return nil, fail(http.StatusBadRequest, "%v", err)
		}
		if err := g.IndexPack(packPath); err != nil {
			return nil, fail(http.StatusBadRequest, "pack rejected: %v", err)
		}
		if pack.Objects == 0 {
			pack = nil
		}
	}

	results := make([]WireResult, len(req.Updates))
	rewrite := map[string]bool{}
	var updates []repo.RefUpdate
	var bases []string
	for _, e := range st.Refs {
		bases = append(bases, e.OID)
	}
	for i, wu := range req.Updates {
		results[i].Ref = wu.Ref
		u, isRewrite, reason := s.checkUpdate(g, t.name, c.Signer, storedSHA, bases, wu, arrival)
		if reason != "" {
			results[i].Error = reason
			continue
		}
		rewrite[u.Name] = isRewrite
		updates = append(updates, u)
	}
	resp := &PushResponse{Results: results}
	if len(updates) == 0 {
		return resp, nil
	}

	check := func(ctx context.Context, tx store.Tx, acl *repo.ACL, u repo.RefUpdate) string {
		if acl == nil {
			return "no such repository"
		}
		orgRole, err := memberRoleIn(ctx, tx, c.User)
		if err != nil {
			return "cannot read your membership"
		}
		if t.private() && orgRole == "" {
			return "permission denied" // removed from the organization meanwhile
		}
		r := effective(acl, orgRole, c.User)
		if r < repo.RoleWriter {
			return "permission denied"
		}
		if pack != nil {
			// The same content may be a pack maintenance is deleting
			// (claim), or deleted since the upload was checked (the
			// fence moved): recording it would leave a live pack deleted.
			if d, err := s.deleting(ctx, tx, pack.ID); err != nil {
				return "cannot check the pack"
			} else if d {
				return "its pack is being cleaned up: push again after the cleanup completes"
			}
			if now, _, err := tx.Get(ctx, []byte(deletedPrefix+pack.ID)); err != nil {
				return "cannot check the pack"
			} else if !bytes.Equal(now, fence) {
				return "its pack was cleaned up while you pushed: push again"
			}
		}
		if acl.IsProtected(u.Name) && r < repo.RoleAdmin {
			if u.New == "" {
				return "protected ref: only admins may delete it"
			}
			if rewrite[u.Name] {
				return "protected ref: only admins may rewrite it"
			}
		}
		return ""
	}
	res, err := t.rp.PushChecked(ctx, req.Gen, pack, updates, check)
	if err != nil {
		return nil, err
	}
	recorded := false
	var applied []repo.RefUpdate
	for _, r := range res {
		for i := range results {
			if results[i].Ref == r.Name && results[i].Error == "" {
				results[i].Error = r.Err
			}
		}
		recorded = recorded || r.Err == ""
		if r.Err == "" {
			for _, u := range updates {
				if u.Name == r.Name {
					applied = append(applied, u)
				}
			}
		}
	}
	// Pull requests the push merged or moved: after the commit, and never
	// failing the push.
	s.afterPush(ctx, t, g, st, applied, c.User)
	if recorded && pack != nil {
		resp.Pack = pack
		packsync.Mark(s.seenFile(t), nil, pack.ID)
	}
	s.logf("push %s by %s (key %s): %d ref(s), pack %v", t.name, c.User, c.Signer, len(updates), pack != nil)
	return resp, nil
}

// checkPack checks that the stored file (the bytes the push carries) is the
// blob id the caller's key uploaded, and returns its entry and the path of
// its plain pack: stored itself, or the opened copy of a sealed one.
func (s *Server) checkPack(ctx context.Context, t *target, c caller, id, stored, storedSHA string) (*repo.PackEntry, string, error) {
	got, err := s.Blobs.ID(ctx, stored)
	if err != nil {
		return nil, "", err
	}
	if got != strings.TrimPrefix(id, "0x") {
		return nil, "", fail(http.StatusBadRequest, "the pack's bytes are blob %s, not %s", got, id)
	}
	held, err := s.Ledger.Holds(ctx, got, t.org.Account)
	if err != nil {
		return nil, "", err
	}
	if !held {
		return nil, "", fail(http.StatusBadRequest, "pack %s is not a published file of %s's 0G account: upload it with a key of that account first", got, t.org.Name)
	}
	fi, err := os.Stat(stored)
	if err != nil {
		return nil, "", err
	}
	pack := &repo.PackEntry{ID: got, Size: fi.Size(), SHA256: storedSHA, Pusher: c.User}

	head := make([]byte, 5)
	f, err := os.Open(stored)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	k, _ := io.ReadFull(f, head)
	sealed := seal.IsSealed(head[:k])
	if !t.private() {
		if sealed {
			return nil, "", fail(http.StatusBadRequest, "%s is public: push its pack unsealed", t.name)
		}
		return pack, stored, nil
	}
	if !sealed {
		return nil, "", fail(http.StatusBadRequest, "%s is private: seal its pack (update git-remote-0g)", t.name)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, "", err
	}
	epoch, err := seal.Epoch(f)
	if err != nil {
		return nil, "", fail(http.StatusBadRequest, "%v", err)
	}
	if cur := t.ring.Epochs(); len(cur) == 0 || epoch != cur[0] {
		return nil, "", fail(http.StatusConflict, "pack sealed under epoch %d, not the current one: fetch the key again and push again", epoch)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, "", err
	}
	plain, err := os.CreateTemp(s.tmpDir(), "plain-*.pack")
	if err != nil {
		return nil, "", err
	}
	err = seal.Decrypt(func(e uint32) ([]byte, error) { return t.ring.RepoKey(e, t.rr.ID) }, f, plain)
	if cerr := plain.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(plain.Name())
		return nil, "", fail(http.StatusBadRequest, "the sealed pack does not open: %v", err)
	}
	pack.Sealed, pack.Epoch = true, epoch
	return pack, plain.Name(), nil
}

// recordOrphan records a push's uploaded pack, which the push did not
// record, as an orphan of t's organization, for maintenance to delete once
// it is past the grace period and live nowhere. The client deletes
// nothing, since another push may have stored the same content under the
// same id.
func (s *Server) recordOrphan(ctx context.Context, t *target, stored, packID string) {
	id, err := s.Blobs.ID(ctx, stored)
	if err != nil || id != strings.TrimPrefix(packID, "0x") {
		return // not the bytes it names: nothing of ours to clean
	}
	err = s.recordPackOrphan(context.WithoutCancel(ctx), t.org, id)
	if err != nil {
		s.logf("push %s: recording orphan %.12s: %v", t.name, id, err)
	}
}

// orphanMistimed records the pack of a push refused only for its time (a
// clock off by more than the window): its signature is good, and when the
// signer's key is linked to the repository's organization, the pack it
// uploaded is the organization's file, which nothing would record or
// delete otherwise (#50).
func (s *Server) orphanMistimed(ctx context.Context, r *http.Request, bodySHA string, body *os.File, n int64) {
	signer, err := authenticate(r, bodySHA, s.now(), time.Duration(math.MaxInt64))
	if err != nil {
		return
	}
	c, err := s.identify(ctx, signer)
	if err != nil {
		return
	}
	t, err := s.resolve(ctx, r.PathValue("org"), r.PathValue("name"))
	if err != nil || c.KeyOrg != t.org.Name {
		return
	}
	req, stored, _, err := s.unframe(body, n)
	if err != nil || stored == "" {
		return
	}
	defer os.Remove(stored)
	s.recordOrphan(ctx, t, stored, req.Pack)
}

// checkUpdate checks one ref of a push against the mirror: its statement,
// its objects, and whether it rewrites. Force is honoured only for a
// rewrite: a fast-forward keeps its compare-and-swap, so it can never land
// on a ref that moved since the pusher listed it.
func (s *Server) checkUpdate(g *gitx.Git, name, signer, packSHA string, bases []string, wu WireUpdate, arrival time.Time) (repo.RefUpdate, bool, string) {
	u := repo.RefUpdate{Name: wu.Ref, Old: wu.Old, New: wu.New, Force: wu.Force, Lease: wu.Lease, Signed: wu.Signed}
	if !strings.HasPrefix(u.Name, "refs/") {
		return u, false, "bad ref name"
	}
	sig := wu.Signed
	switch {
	case sig == nil:
		return u, false, "unsigned update"
	case sig.Verify(name, u.Name, u.New) != nil:
		return u, false, "bad signed statement"
	case repo.Addr(sig.Signer) != signer:
		return u, false, "statement signed by another key"
	case sig.Old != u.Old || sig.Pack != packSHA:
		return u, false, "statement does not match the push"
	case absDuration(arrival.Sub(time.Unix(sig.Time, 0))) > s.window():
		return u, false, "statement too old"
	}
	if u.New != "" {
		if err := g.Connected(u.New, bases); err != nil {
			return u, false, "missing objects"
		}
	}
	rewrite := u.New == ""
	if u.Old != "" && u.New != "" && u.Old != u.New {
		switch {
		case !g.Has(u.Old):
			return u, false, "fetch first"
		case strings.HasPrefix(u.Name, "refs/tags/"):
			rewrite = true
		default:
			rewrite = !g.IsAncestor(u.Old, u.New)
		}
	}
	if rewrite && u.New != "" && !u.Force {
		if strings.HasPrefix(u.Name, "refs/tags/") {
			return u, false, "already exists"
		}
		return u, false, "non-fast-forward"
	}
	if !rewrite {
		u.Force, u.Lease = false, false // the compare-and-swap holds anyway
	}
	return u, rewrite, ""
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// unframe splits a push body into its request and its pack, which it moves
// to a file of its own, with the pack's SHA-256.
func (s *Server) unframe(body *os.File, n int64) (*PushRequest, string, string, error) {
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, "", "", err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(body, hdr[:]); err != nil {
		return nil, "", "", fail(http.StatusBadRequest, "short push body")
	}
	jl := int64(binary.BigEndian.Uint32(hdr[:]))
	if jl > maxJSON || 4+jl > n {
		return nil, "", "", fail(http.StatusBadRequest, "bad push framing")
	}
	var req PushRequest
	if err := json.NewDecoder(io.LimitReader(body, jl)).Decode(&req); err != nil {
		return nil, "", "", fail(http.StatusBadRequest, "push request: %v", err)
	}
	if len(req.Updates) == 0 {
		return nil, "", "", fail(http.StatusBadRequest, "push names no refs")
	}
	if n == 4+jl {
		return &req, "", "", nil
	}
	if _, err := body.Seek(4+jl, io.SeekStart); err != nil {
		return nil, "", "", err
	}
	pf, err := os.CreateTemp(s.tmpDir(), "pack-*")
	if err != nil {
		return nil, "", "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(pf, h), body)
	if cerr := pf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(pf.Name())
		return nil, "", "", err
	}
	return &req, pf.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/packsync"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
	"github.com/0gfoundation/0github/internal/store"
)

// Server is the gateway.
type Server struct {
	// Streams is the KV, written through the gateway's own KV instance,
	// whose principal (Principal) organizations make a writer of their
	// streams. Registry is the registry stream, the gateway's own.
	Streams   store.Streams
	Registry  store.StreamID
	Principal string
	// Blobs reads packs (and computes ids); the gateway uploads nothing.
	Blobs store.Blobs
	// Ledger checks, with 0G, streams, uploads and keys.
	Ledger store.Ledger
	// Key is the gateway's own key: organizations' content keys are
	// wrapped to it, so it can check and show private repositories.
	Key *ecdsa.PrivateKey

	// Maintenance (maintenance.go). Register registers a storage key for a
	// principal of an account with a management key (0G's account
	// service); As is the store acting as a key. Both nil: the gateway holds
	// no maintenance keys, and admins repack with their own. MaintDir holds
	// the keys (default CacheDir/maint); Grace is how long a replaced or
	// orphaned pack is kept before it is deleted (default 1h).
	Register func(ctx context.Context, mgmtKey, account, principal string, key *ecdsa.PrivateKey) error
	As       func(key *ecdsa.PrivateKey) (Agent, error)
	MaintDir string
	Grace    time.Duration

	// CacheDir holds a bare mirror of each repository the gateway has
	// served, kept current from the store, against which pushes are checked
	// (objects complete, fast-forward or not) and pages are rendered.
	CacheDir string
	// MaxPush bounds a push's body (default 2 GiB).
	MaxPush int64
	Window  time.Duration // default DefaultWindow
	Log     io.Writer
	Now     func() time.Time

	// Web UI sign-in (session.go). SessionKey MACs sessions and sign-in
	// nonces; empty draws a random key at start (sessions end on restart).
	// PublicURL is the https://host browsers reach the gateway at, which
	// sign-in messages name; empty uses each request's Host over http.
	// ChainID is the one sign-in messages name (default 16602, 0G testnet).
	SessionKey []byte
	PublicURL  string
	ChainID    uint64

	// Accounts is 0G's account service, for signing in with a 0G account
	// and seeing and funding its balance (zg.go); nil turns that off.
	Accounts *account.Client

	// locksMu guards locks: the mutexes of s.lock by key, each kept only
	// while it is held or waited for (#103).
	locksMu sync.Mutex
	locks   map[string]*keyLock
	// bgMu guards rewrites, stopping and bgCtx: the background re-seals
	// running here (org/id → asked again while running), whether
	// StopBackground has been called, and their context (which it ends).
	bgMu     sync.Mutex
	rewrites map[string]bool
	stopping bool
	bgCtx    context.Context
	bgCancel context.CancelFunc
	// background counts the background re-seals running (WaitBackground).
	background sync.WaitGroup
	// rewriteKeys and rewriteBytes bound each re-seal transaction (0: the
	// defaults); tests set them.
	rewriteKeys, rewriteBytes int
	// noBackground, for tests, starts no background re-seal.
	noBackground bool
	// preparedExpiring, for tests, runs when a sweep has found a
	// preparation expired, before it acts on that.
	preparedExpiring func(id string)
	// preparedWriting, for tests, runs when a preparation's file name is
	// about to be written; preparedServing when a download of one has
	// opened its pack, before sending it.
	preparedWriting func(name string)
	preparedServing func()
	// olderGateway, for tests, answers as a gateway before leases did.
	olderGateway bool
	sess         sessions
	mailLimit    limiter   // sign-in codes asked for, per client
	logins       loginBook // 0git logins waiting (login.go)
	loginLimit   limiter   // logins started, per client
	issueLimit   limiter   // issues and comments by outsiders, per person and repository
	issueOnce    sync.Once
}

const maxJSON = 1 << 20

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) window() time.Duration {
	if s.Window == 0 {
		return DefaultWindow
	}
	return s.Window
}

func (s *Server) logf(format string, a ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, "gateway: "+format+"\n", a...)
	}
}

func (s *Server) address() string { return crypto.PubkeyToAddress(s.Key.PublicKey).Hex() }

func (s *Server) registry() org.Registry { return org.Registry{Streams: s.Streams, ID: s.Registry} }

// Handler serves the API and the web UI.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", s.getInfo)
	mux.HandleFunc("POST /v1/login", s.loginStart)
	mux.HandleFunc("GET /v1/login/{id}", s.loginPoll)
	mux.HandleFunc("POST /v1/login/{id}", s.loginFinish)
	mux.HandleFunc("POST /v1/orgs", s.createOrg)
	mux.HandleFunc("GET /v1/orgs/{org}", s.getOrg)
	mux.HandleFunc("POST /v1/orgs/{org}/members", s.orgMembers)
	mux.HandleFunc("POST /v1/orgs/{org}/keys", s.linkKey)
	mux.HandleFunc("GET /v1/repos/{org}/{name}", s.getRepo)
	mux.HandleFunc("POST /v1/repos/{org}/{name}", s.createRepo)
	mux.HandleFunc("GET /v1/repos/{org}/{name}/key", s.getKey)
	mux.HandleFunc("GET /v1/repos/{org}/{name}/packs/{id}", s.getPack)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/members", s.repoMembers)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/protect", s.protect)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/push", s.push)
	mux.HandleFunc("POST /v1/orgs/{org}/maintenance", s.setupMaintenance)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/repack", s.repackHandler)
	mux.HandleFunc("GET /v1/repos/{org}/{name}/repack/{id}", s.getPrepared)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/repack/{id}", s.commitPrepared(false))
	mux.HandleFunc("POST /v1/repos/{org}/{name}/repack/{id}/commit", s.commitPrepared(true))
	mux.HandleFunc("GET /v1/repos/{org}/{name}/due", s.legacyDue)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/due", s.dueHandler)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/start-delete", s.startDeleteHandler)
	mux.HandleFunc("POST /v1/repos/{org}/{name}/forget", s.forgetHandler)
	s.registerUI(mux)
	return mux
}

// httpError is an error with its status.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func fail(status int, format string, a ...any) error {
	return &httpError{status, fmt.Sprintf(format, a...)}
}

func statusOf(err error) int {
	var he *httpError
	switch {
	case errors.As(err, &he):
		return he.status
	case errors.Is(err, repo.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, repo.ErrNoRepo), errors.Is(err, org.ErrNoOrg), errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, repo.ErrExists), errors.Is(err, org.ErrTaken), errors.Is(err, org.ErrKeyTaken), errors.Is(err, org.ErrPending):
		return http.StatusConflict
	case errors.Is(err, org.ErrNoMember):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (s *Server) reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		status := statusOf(err)
		if status == http.StatusInternalServerError {
			s.logf("%v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(ErrorResponse{Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// --- who is calling ---

// caller is who signed a request: Signer the signing key, Wallet the person
// (the signer itself, or the wallet a linked storage key belongs to), and
// KeyOrg the organization a storage key is linked for ("" for a wallet).
type caller struct {
	Signer, User, KeyOrg string
}

func (s *Server) identify(ctx context.Context, signer string) (caller, error) {
	c := caller{Signer: signer, User: signer}
	ko, err := s.registry().KeyOwner(ctx, signer)
	if err != nil {
		return c, err
	}
	if ko != nil {
		c.User, c.KeyOrg = ko.User, ko.Org
	}
	return c, nil
}

// authJSON authenticates a small JSON request and decodes its body.
func (s *Server) authJSON(r *http.Request, v any) (caller, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSON+1))
	if err != nil {
		return caller{}, err
	}
	if len(body) > maxJSON {
		return caller{}, fail(http.StatusRequestEntityTooLarge, "body too large")
	}
	sum := sha256.Sum256(body)
	signer, err := authenticate(r, hex.EncodeToString(sum[:]), s.now(), s.window())
	if err != nil {
		return caller{}, fail(http.StatusUnauthorized, "%v", err)
	}
	if v != nil && len(body) > 0 {
		if err := json.Unmarshal(body, v); err != nil {
			return caller{}, fail(http.StatusBadRequest, "%v", err)
		}
	}
	return s.identify(r.Context(), signer)
}

var emptySHA = hex.EncodeToString(func() []byte { h := sha256.Sum256(nil); return h[:] }())

// reader is who reads: a signed GET's signer, else the web session's user,
// else no one.
func (s *Server) reader(r *http.Request) (caller, error) {
	if r.Header.Get("Authorization") != "" {
		signer, err := authenticate(r, emptySHA, s.now(), s.window())
		if err != nil {
			return caller{}, fail(http.StatusUnauthorized, "%v", err)
		}
		return s.identify(r.Context(), signer)
	}
	if user, _ := s.sessionUser(r); user != "" {
		return caller{Signer: user, User: user}, nil
	}
	return caller{}, nil
}

// --- repositories ---

// target is a resolved repository.
type target struct {
	org  *org.Record
	rr   *org.RepoRec
	name string // org/name
	rp   *repo.Repo
	ring *org.Keyring
	// epoch is the content key epoch a private repository's writes seal
	// under: the organization's current one when t was resolved.
	epoch uint32
}

func (t *target) private() bool { return t.rr.Visibility == org.Private }

// keyring is the content keys of an organization the gateway can open.
func (s *Server) keyring(ctx context.Context, rec *org.Record) (*org.Keyring, error) {
	if rec.Pending() {
		return org.NewKeyring(map[uint32][]byte{}), nil
	}
	wraps, err := org.Wraps(ctx, s.Streams, *rec)
	if err != nil {
		return nil, err
	}
	return org.OpenKeyring(wraps, s.address(), s.Key)
}

// unprovisioned is the error of a gateway missing a content key it needs:
// the current epoch's, or an earlier one's that names still use.
func (s *Server) unprovisioned(orgName string, epoch uint32, current bool) error {
	if current {
		s.logf("%s: no content key of epoch %d is wrapped to this gateway (%s): check its key provisioning", orgName, epoch, s.address())
		return fail(http.StatusInternalServerError, "this gateway holds no content key of %s's current epoch %d: its operator must check the gateway's key provisioning", orgName, epoch)
	}
	s.logf("%s: a content key of an epoch before %d that repository names still use is not wrapped to this gateway (%s): check its key provisioning", orgName, epoch, s.address())
	return fail(http.StatusInternalServerError, "this gateway lacks a content key of an earlier epoch of %s that its repository names still use: its operator must check the gateway's key provisioning", orgName)
}

// holdsAll reports whether ring opens every epoch up to its newest. Epochs
// count up from 1, one per rotation, so such a keyring can search every
// name index that existed when it was read. It does not rely on wraps:
// unlinking a key deletes that key's wraps.
func holdsAll(ring *org.Keyring) bool {
	held := ring.Epochs()
	if len(held) == 0 {
		return true
	}
	for e := uint32(1); e <= held[0]; e++ {
		if _, err := ring.Content(e); err != nil {
			return false
		}
	}
	return true
}

// missingNameKey reports whether a private name may be indexed under an
// epoch that ring cannot open, from epochs read before ring's search. An
// epoch newer than ring's newest is a rotation since ring was read: retry.
func missingNameKey(epochs map[uint32]bool, ring *org.Keyring) (missing, retry bool) {
	held := ring.Epochs()
	for e := range epochs {
		if _, err := ring.Content(e); err == nil {
			continue
		}
		if len(held) == 0 || e > held[0] {
			return false, true
		}
		missing = true
	}
	return missing, false
}

// resolve finds orgName/repoName.
func (s *Server) resolve(ctx context.Context, orgName, repoName string) (*target, error) {
	if !org.LookupName(orgName) || !org.LookupName(repoName) {
		return nil, fail(http.StatusBadRequest, "bad repository name %s/%s", orgName, repoName)
	}
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return nil, err
	}
	if rec.Pending() {
		return nil, fmt.Errorf("%w: %s/%s", repo.ErrNoRepo, orgName, repoName)
	}
	const attempts = 3
	var ring *org.Keyring
	var rr *org.RepoRec
	// found reports whether FindRepo's answer is a usable match.
	found := func() (bool, error) {
		if err == nil {
			if rr.Visibility != org.Private {
				return true, nil
			}
			// A matched name can move before its record is read.
			if _, keyErr := ring.Content(rr.Epoch); keyErr == nil {
				return true, nil
			}
		} else if !errors.Is(err, org.ErrNoRepo) {
			return false, err
		}
		return false, nil
	}
	for attempt := range attempts {
		ring, err = s.keyring(ctx, rec)
		if err != nil {
			return nil, err
		}
		rr, err = org.FindRepo(ctx, s.Streams, *rec, repoName, ring.NameHMACs())
		if ok, ferr := found(); ferr != nil {
			return nil, ferr
		} else if ok {
			break
		}
		// The keyring may be stale (a rotation under way), or this gateway
		// may never have been given the current key, which no retry mends.
		// One snapshot tells them apart (#96).
		ks, stateErr := org.KeyState(ctx, s.Streams, *rec, s.address())
		if stateErr != nil {
			return nil, stateErr
		}
		if ks.Found && !ks.Wrapped() {
			return nil, s.unprovisioned(orgName, ks.Epoch, true)
		}
		if err != nil {
			// FindRepo retries moves within its candidates, not moves to an
			// epoch that was absent when the keyring was read.
			epochs := ring.Epochs()
			if (!ks.Found && len(epochs) == 0) || (ks.Found && len(epochs) > 0 && epochs[0] == ks.Epoch) {
				// A miss is believed only if the search could see every
				// name index in use: a name indexed under an epoch whose
				// key this gateway was never given would read as an empty
				// repository, and a fetch would prune its refs. A keyring
				// opening every epoch up to the current one sees them all.
				if holdsAll(ring) {
					return nil, err
				}
				// Otherwise the name epochs must be read before a search
				// with this keyring, not after: a re-seal finishing, or a
				// wrap appearing, in between would make a later check pass
				// for a search that could not see the name. A name leaves
				// an epoch only for a newer one, so the epochs read before
				// the search, and the current epoch read after it, cover
				// every index the search had to see.
				epochs, nameErr := org.NameEpochs(ctx, s.Streams, *rec)
				if nameErr != nil {
					return nil, nameErr
				}
				rr, err = org.FindRepo(ctx, s.Streams, *rec, repoName, ring.NameHMACs())
				if ok, ferr := found(); ferr != nil {
					return nil, ferr
				} else if ok {
					break
				}
				if errors.Is(err, org.ErrNoRepo) {
					missing, retry := missingNameKey(epochs, ring)
					if !retry {
						// A name can also have moved to an epoch made
						// after the name epochs were read: one past ring's
						// newest is seen in the current epoch now.
						current, ok, epochErr := org.ReadEpoch(ctx, s.Streams, *rec)
						if epochErr != nil {
							return nil, epochErr
						}
						held := ring.Epochs()
						retry = ok && (len(held) == 0 || current > held[0])
					}
					if !retry {
						if missing {
							return nil, s.unprovisioned(orgName, ks.Epoch, false)
						}
						return nil, err
					}
				}
			}
		}
		if attempt == attempts-1 {
			return nil, fail(http.StatusServiceUnavailable, "the organization's content keys are not current: try again")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond << attempt):
		}
	}
	name := orgName + "/" + repoName
	t := &target{org: rec, rr: rr, name: name, ring: ring, rp: &repo.Repo{
		Name: name, Key: rr.ID, KV: store.On(s.Streams, rec.Stream), Blobs: s.Blobs, Now: s.Now,
	}}
	if t.private() {
		// Sealing under the current epoch, opening any: values not yet
		// re-sealed after a removal read alongside new ones (#87).
		codec, err := ring.EpochCodec(*rr)
		if err != nil {
			return nil, err
		}
		t.rp.Codec, t.epoch = codec, codec.Epoch()
		t.rp.Guard = t.keyCurrent
	}
	return t, nil
}

// errKeyChanged refuses a write sealed under a key that is no longer the
// organization's current one: a member was removed since the repository
// was read. The write is retried after re-sealing (writable).
var errKeyChanged = fail(http.StatusConflict, "the organization's key changed just now: try again")

// keyCurrent checks, in a write's transaction, that the key t's values are
// sealed with is the organization's current one and the repository's
// record: if a removal or a re-seal committed since t was resolved, the
// write is refused rather than sealed under a key a removed member holds.
func (t *target) keyCurrent(ctx context.Context, tx store.Tx) error {
	b, found, err := tx.Get(ctx, []byte("crypt/current"))
	if err != nil {
		return err
	}
	if found {
		cur, err := strconv.ParseUint(string(b), 10, 32)
		if err != nil {
			return err
		}
		if uint32(cur) != t.epoch {
			return errKeyChanged
		}
	}
	if _, found, err = tx.Get(ctx, []byte("repo/"+t.rr.ID)); err != nil {
		return err
	} else if !found {
		return repo.ErrNoRepo
	}
	return nil
}

// writable is readable, for a write. Writes seal under the current key at
// once; a private repository still holding values sealed under an older
// one (a member was removed) has them re-sealed in the background.
func (s *Server) writable(ctx context.Context, c caller, orgName, repoName string) (*target, error) {
	t, err := s.readable(ctx, c, orgName, repoName)
	if err != nil {
		return nil, err
	}
	return s.current(ctx, t)
}

// current starts re-sealing t in the background if it holds values sealed
// under an older key, and answers t at once: its writes seal under the
// current key whatever the rewrite has reached (#87).
func (s *Server) current(ctx context.Context, t *target) (*target, error) {
	if t.private() && t.rr.Epoch < t.epoch {
		s.rewriteLater(t)
	}
	return t, nil
}

// orgRole is user's role in rec ("" for none).
func (s *Server) orgRole(ctx context.Context, rec *org.Record, user string) (org.Role, error) {
	if user = repo.UserID(user); user == "" {
		return "", nil
	}
	if rec.Pending() {
		if user == rec.Owner {
			return org.Owner, nil
		}
		return "", nil
	}
	var m org.MemberRec
	found, err := org.Read(ctx, s.Streams, rec.Stream, "member/"+user, &m)
	if err != nil || !found {
		return "", err
	}
	return m.Role, nil
}

// effective is a role in a repository: the higher of its ACL's and the
// organization's (owners own every repository, admins administer them,
// members write them).
func effective(acl *repo.ACL, orgRole org.Role, wallet string) repo.Role {
	r := acl.Role(wallet)
	switch orgRole {
	case org.Owner:
		return repo.RoleOwner
	case org.Admin:
		r = max(r, repo.RoleAdmin)
	case org.Member:
		r = max(r, repo.RoleWriter)
	}
	return r
}

// readable resolves a repository c may read: any public one; a private one
// for members of its organization only, as if it did not exist to others.
func (s *Server) readable(ctx context.Context, c caller, orgName, repoName string) (*target, error) {
	t, err := s.resolve(ctx, orgName, repoName)
	if err != nil {
		if errors.Is(err, repo.ErrNoRepo) {
			return nil, fmt.Errorf("%w: %s/%s", repo.ErrNoRepo, orgName, repoName)
		}
		return nil, err
	}
	if t.private() {
		role, err := s.orgRole(ctx, t.org, c.User)
		if err != nil {
			return nil, err
		}
		if role == "" || (c.KeyOrg != "" && c.KeyOrg != t.org.Name) {
			return nil, fmt.Errorf("%w: %s/%s", repo.ErrNoRepo, orgName, repoName)
		}
	}
	return t, nil
}

func (s *Server) getInfo(w http.ResponseWriter, r *http.Request) {
	s.reply(w, Info{Registry: s.Registry, Principal: s.Principal, Address: s.address()}, nil)
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.reader(r)
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	t, err := s.readable(ctx, c, r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	st, err := t.rp.Load(ctx)
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	resp := RepoState{State: *st, ID: t.rr.ID, Visibility: t.rr.Visibility, Account: t.org.Account, Features: []string{FeatureLease}}
	if s.olderGateway {
		resp.Features = nil
	}
	if t.private() {
		if e := t.ring.Epochs(); len(e) > 0 {
			resp.Epoch = e[0]
		}
	}
	s.reply(w, resp, nil)
}

// getKey answers the current content key of a private repository's
// organization, wrapped to the calling storage key: what a member's client
// seals packs with.
func (s *Server) getKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.reader(r)
	if err == nil && c.KeyOrg == "" {
		err = fail(http.StatusUnauthorized, "sign with your storage key of the organization")
	}
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	t, err := s.readable(ctx, c, r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	if !t.private() {
		s.reply(w, nil, fail(http.StatusBadRequest, "%s is public: its packs are not sealed", t.name))
		return
	}
	epochs := t.ring.Epochs()
	if len(epochs) == 0 {
		s.reply(w, nil, fail(http.StatusInternalServerError, "%s has no content key", t.org.Name))
		return
	}
	wraps, err := org.Wraps(ctx, s.Streams, *t.org)
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	for _, wr := range wraps {
		if wr.Epoch == epochs[0] && repo.Addr(wr.Address) == c.Signer {
			s.reply(w, KeyResponse{Epoch: wr.Epoch, Wrapped: wr.Wrapped}, nil)
			return
		}
	}
	s.reply(w, nil, fail(http.StatusNotFound, "no content key of epoch %d for %s: link it again", epochs[0], c.Signer))
}

// getPack serves a pack of a repository the caller may read: a private
// repository's opened.
func (s *Server) getPack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.reader(r)
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	t, err := s.readable(ctx, c, r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	st, err := t.rp.Load(ctx)
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	id := r.PathValue("id")
	var entry *repo.PackEntry
	for i := range st.Packs {
		if st.Packs[i].ID == id {
			entry = &st.Packs[i]
		}
	}
	if entry == nil {
		s.reply(w, nil, fail(http.StatusNotFound, "no live pack %s in %s", id, t.name))
		return
	}
	// Spool, so a failed download answers an error rather than a short body.
	f, err := os.CreateTemp(s.tmpDir(), "get-*.pack")
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := s.packGetter(t, st)(ctx, id, f); err != nil {
		s.reply(w, nil, err)
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		s.reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// packGetter downloads a repository's packs, opening sealed ones.
func (s *Server) packGetter(t *target, st *repo.State) func(context.Context, string, io.Writer) error {
	sealed := map[string]bool{}
	for _, p := range st.Packs {
		sealed[p.ID] = p.Sealed
	}
	return func(ctx context.Context, id string, w io.Writer) error {
		if !sealed[id] {
			return s.Blobs.Get(ctx, id, w)
		}
		f, err := os.CreateTemp(s.tmpDir(), "sealed-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if err := s.Blobs.Get(ctx, id, f); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return seal.Decrypt(func(e uint32) ([]byte, error) { return t.ring.RepoKey(e, t.rr.ID) }, f, w)
	}
}

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) createRepo(w http.ResponseWriter, r *http.Request) {
	var req CreateRepoRequest
	c, err := s.authJSON(r, &req)
	if err == nil {
		err = s.doCreateRepo(r.Context(), c, r.PathValue("org"), r.PathValue("name"), req.Visibility)
		s.logf("create %s/%s (%s) by %s: %v", r.PathValue("org"), r.PathValue("name"), req.Visibility, c.User, err)
	}
	s.reply(w, map[string]string{"repo": "created"}, err)
}

// doCreateRepo creates a repository; any member of the organization may.
// Its creator owns it. A private repository is sealed under the current
// content key, made (and wrapped to every member) with the first one.
func (s *Server) doCreateRepo(ctx context.Context, c caller, orgName, name, visibility string) error {
	switch visibility {
	case "":
		visibility = org.Public
	case org.Public, org.Private:
	default:
		return fail(http.StatusBadRequest, "visibility %q: want public or private", visibility)
	}
	if !org.ValidName(name) {
		return fail(http.StatusBadRequest, "bad repository name %q", name)
	}
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return err
	}
	if c.KeyOrg != "" && c.KeyOrg != rec.Name {
		return fmt.Errorf("%w: that storage key is %s's", repo.ErrForbidden, c.KeyOrg)
	}
	if role, err := s.orgRole(ctx, rec, c.User); err != nil || role == "" {
		if err == nil {
			err = fmt.Errorf("%w: %s is not a member of %s", repo.ErrForbidden, c.User, rec.Name)
		}
		return err
	}
	if rec.Pending() {
		return fail(http.StatusConflict, "%v for %s: its owner sets it up on its page", org.ErrPending, rec.Name)
	}
	ring, err := s.keyring(ctx, rec)
	if err != nil {
		return err
	}
	rr := org.RepoRec{ID: randomID(), Name: name, Visibility: visibility, Created: s.now().Unix()}
	rp := &repo.Repo{Name: orgName + "/" + name, Key: rr.ID}
	nameKey := "name/" + name
	var fresh map[uint32][]byte // a first content key, made with this repository
	if visibility == org.Private {
		if epochs := ring.Epochs(); len(epochs) > 0 {
			rr.Epoch = epochs[0]
		} else {
			k, err := seal.NewKey()
			if err != nil {
				return err
			}
			rr.Epoch, fresh = 1, map[uint32][]byte{1: k}
			ring = org.NewKeyring(fresh)
		}
		h, err := ring.NameHMAC(rr.Epoch)
		if err != nil {
			return err
		}
		nameKey = org.RepoName(name, true, h)
		if err := ring.SealName(&rr, name); err != nil {
			return err
		}
		if rp.Codec, err = ring.EpochCodec(rr); err != nil {
			return err
		}
	}
	return org.CreateRepo(ctx, s.Streams, *rec, rr, nameKey, ring.NameHMACs(), func(tx store.MultiTx) error {
		if fresh != nil {
			if _, exists, err := org.CurrentEpoch(ctx, tx, *rec); err != nil || exists {
				if err == nil {
					err = errors.New("a content key was made meanwhile: try again")
				}
				return err
			}
			if err := s.wrapToAll(ctx, tx, rec, 1, fresh[1], nil); err != nil {
				return err
			}
			if err := org.SetEpoch(tx, *rec, 1); err != nil {
				return err
			}
		}
		return rp.Init(ctx, store.TxOn(tx, rec.Stream), repo.ACL{Owner: c.User})
	})
}

func (s *Server) repoMembers(w http.ResponseWriter, r *http.Request) {
	var req MemberRequest
	c, err := s.authJSON(r, &req)
	var t *target
	if err == nil {
		t, err = s.writable(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil {
		var role repo.Role
		if role, err = repo.ParseRole(req.Role); err == nil {
			err = s.editRepoACL(r.Context(), t, c, func(acl *repo.ACL, by repo.Role) error {
				return setRole(acl, by, req.Address, role)
			})
		}
	}
	s.reply(w, map[string]string{"members": "updated"}, err)
}

func (s *Server) protect(w http.ResponseWriter, r *http.Request) {
	var req ProtectRequest
	c, err := s.authJSON(r, &req)
	var t *target
	if err == nil {
		t, err = s.writable(r.Context(), c, r.PathValue("org"), r.PathValue("name"))
	}
	if err == nil {
		err = s.editRepoACL(r.Context(), t, c, func(acl *repo.ACL, _ repo.Role) error {
			return protectRef(acl, req.Ref, req.Protected)
		})
	}
	s.reply(w, map[string]string{"protect": "updated"}, err)
}

// editRepoACL changes a repository's ACL on c's authority, its effective
// role read in the same transaction.
func (s *Server) editRepoACL(ctx context.Context, t *target, c caller, fn func(*repo.ACL, repo.Role) error) error {
	return t.rp.Update(ctx, func(tx store.Tx) error {
		acl, err := t.rp.ReadACL(ctx, tx)
		if err != nil {
			return err
		}
		if acl == nil {
			return repo.ErrNoRepo
		}
		role, err := memberRoleIn(ctx, tx, c.User)
		if err != nil {
			return err
		}
		if t.private() && role == "" {
			return fmt.Errorf("%w: %s", repo.ErrNoRepo, t.name)
		}
		by := effective(acl, role, c.User)
		if by < repo.RoleAdmin {
			return fmt.Errorf("%w: %s is %s in %s, not an admin", repo.ErrForbidden, c.User, by, t.name)
		}
		if err := fn(acl, by); err != nil {
			return err
		}
		return t.rp.WriteACL(tx, acl)
	})
}

// memberRoleIn reads a member's role from the organization stream's tx.
func memberRoleIn(ctx context.Context, tx store.Tx, wallet string) (org.Role, error) {
	if wallet == "" {
		return "", nil
	}
	b, found, err := tx.Get(ctx, []byte("member/"+repo.UserID(wallet)))
	if err != nil || !found {
		return "", err
	}
	var m org.MemberRec
	if err := json.Unmarshal(b, &m); err != nil {
		return "", err
	}
	return m.Role, nil
}

// setRole and protectRef are repo.SetRole's and repo.Protect's rules, on an
// ACL the caller already holds.
func setRole(acl *repo.ACL, by repo.Role, addr string, role repo.Role) error {
	return repo.SetRoleIn(acl, by, addr, role)
}

func protectRef(acl *repo.ACL, pattern string, on bool) error {
	return repo.ProtectIn(acl, pattern, on)
}

func (s *Server) tmpDir() string {
	d := filepath.Join(s.CacheDir, "tmp")
	os.MkdirAll(d, 0o755)
	return d
}

// keyLock is one key's mutex in s.locks, with the number of callers
// holding or waiting for it.
type keyLock struct {
	mu   sync.Mutex
	refs int
}

// lock takes key's mutex, returning its unlock. An entry is removed only
// when no caller holds or waits for it, so every caller for a key shares
// one mutex while any is interested, and keys used once (each preparation
// directory) are not kept forever (#103).
func (s *Server) lock(key string) func() {
	s.locksMu.Lock()
	if s.locks == nil {
		s.locks = map[string]*keyLock{}
	}
	l := s.locks[key]
	if l == nil {
		l = &keyLock{}
		s.locks[key] = l
	}
	l.refs++
	s.locksMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.locksMu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, key)
		}
		s.locksMu.Unlock()
	}
}

func (s *Server) mirrorDir(t *target) string {
	return filepath.Join(s.CacheDir, "mirrors", t.org.Name, t.rr.ID+".git")
}

func (s *Server) seenFile(t *target) string {
	return filepath.Join(s.mirrorDir(t), "0g-seen")
}

// checkMirror checks history as well as tips: a seen pack can be missing
// even when all tips are present.
func (s *Server) checkMirror(g *gitx.Git, st *repo.State) error {
	oids := make([]string, 0, len(st.Refs))
	for _, e := range st.Refs {
		oids = append(oids, e.OID)
	}
	return g.MirrorConnected(oids, s.logf)
}

// mirror brings the repository's mirror up to date with st (listing again
// if a pack was retired meanwhile) and returns it with the state it holds.
func (s *Server) mirror(ctx context.Context, t *target, st *repo.State) (*gitx.Git, *repo.State, error) {
	dir := s.mirrorDir(t)
	g := &gitx.Git{Dir: dir, Isolated: true}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if g, err = gitx.InitBare(dir, nil); err != nil {
			return nil, nil, err
		}
	}
	for attempt := 1; ; attempt++ {
		err := packsync.Sync(ctx, g, s.tmpDir(), s.seenFile(t), st.Packs, s.packGetter(t, st), nil)
		if err == nil {
			if checkErr := s.checkMirror(g, st); checkErr != nil {
				// A stale seen file or a damaged cache can hide a live pack.
				s.logf("mirror %s: %v; downloading every pack again", t.name, checkErr)
				err = packsync.Resync(ctx, g, s.tmpDir(), s.seenFile(t), st.Packs, s.packGetter(t, st), nil)
				if err == nil {
					if checkErr := s.checkMirror(g, st); checkErr != nil {
						err = fmt.Errorf("mirror %s still incomplete after downloading every pack: %w", t.name, checkErr)
					}
				}
			}
		}
		if err == nil {
			return g, st, nil
		}
		if attempt == 3 {
			return nil, nil, err
		}
		if st, err = t.rp.Load(ctx); err != nil {
			return nil, nil, err
		}
	}
}

// Package repo is a git repository's state on a store: its refs and the
// packfiles that hold its objects.
//
// Keys, in one KV stream shared by every repository:
//
//	r/<repo>/HEAD             the symbolic HEAD, e.g. "refs/heads/main"
//	r/<repo>/ref/<refname>    a RefEntry (JSON)
//	r/<repo>/pack/<blob id>   a PackEntry (JSON): the live packs
//	r/<repo>/retired/<id>     a Retired (JSON): packs a repack replaced,
//	                          kept for a grace period, then deleted
//	r/<repo>/gen              prune generation (decimal), bumped by a
//	                          repack that drops unreachable objects
//	r/<repo>/pushes           push counter (decimal), bumped by every push
//	r/<repo>/acl              an ACL (JSON), for repositories made through
//	                          a gateway, which enforces it
//	ns/<namespace>            the address owning a namespace (a gateway
//	                          repository's first name segment)
//
// Every push uploads at most one self-contained pack, then commits one
// transaction that checks each ref still holds the value the pusher saw
// (compare-and-swap) and records the pack. The union of the live packs holds
// every object any ref reaches. A repack replaces some live packs with one
// that holds their objects, in one transaction (ReplacePacks).
package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0gfoundation/0github/internal/store"
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// reserved are the key segments that follow a repository's name, which a
// name may therefore not contain: keys then parse back to one name.
var reserved = map[string]bool{"HEAD": true, "ref": true, "pack": true, "retired": true, "gen": true, "pushes": true, "acl": true}

// ValidName reports whether name may name a repository in a stream of its
// own (direct mode): ValidSyntax, and no segment a key segment.
func ValidName(name string) bool {
	if !ValidSyntax(name) {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if reserved[seg] {
			return false
		}
	}
	return true
}

// ValidSyntax reports whether name is well formed as a 0g:// URL's path:
// segments of letters, digits, '.', '_' and '-', none "." or "..". What a
// backend accepts besides is its own rule: ValidName in direct mode; a
// gateway's names may be ones made before it was stricter (#57).
func ValidSyntax(name string) bool {
	if !nameRE.MatchString(name) || len(name) > 200 {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// RefEntry is a ref's value.
type RefEntry struct {
	// Name is the ref's name, kept in the value when the key hides it
	// (a private repository's); Load moves it to the map key.
	Name string `json:"name,omitempty"`
	OID  string `json:"oid"`
	// Update is the signed statement that set it, when the pusher signed.
	Update *SignedUpdate `json:"update,omitempty"`
}

// PackEntry is one live pack.
type PackEntry struct {
	ID      string `json:"id"`
	Size    int64  `json:"size"`
	Objects uint32 `json:"objects"`
	// SHA256 of the pack's bytes, which signed ref updates name.
	SHA256 string `json:"sha256,omitempty"`
	Pusher string `json:"pusher,omitempty"`
	Time   int64  `json:"time"`
	// Covers, set on a repacked pack, lists the pushed packs whose objects
	// it holds (all of them, transitively through earlier repacks; with
	// pruning, all of their objects that were still reachable). A clone that
	// holds every pack it covers needs nothing from it.
	Covers []string `json:"covers,omitempty"`
	// Pruned says the pack, or a pack it merged, dropped objects no ref
	// reached: it holds less than the packs it covers, so downloading it
	// does not stand for having them.
	Pruned bool `json:"pruned,omitempty"`
	// Epoch is the org content key's epoch a private repository's pack is
	// sealed under; Sealed says it is.
	Sealed bool   `json:"sealed,omitempty"`
	Epoch  uint32 `json:"epoch,omitempty"`
}

// Leaves is the pushed packs p stands for: Covers, or p itself.
func (p PackEntry) Leaves() []string {
	if len(p.Covers) > 0 {
		return p.Covers
	}
	return []string{p.ID}
}

// Retired is a pack a repack replaced, awaiting deletion.
type Retired struct {
	ID   string `json:"id"`
	Time int64  `json:"time"` // unix seconds it was retired
}

// RefUpdate is one ref of a push.
type RefUpdate struct {
	Name  string
	Old   string // the value the pusher saw; "" if absent
	New   string // "" deletes
	Force bool
	// Lease, with Force, keeps the compare-and-swap on Old: a forced
	// update only from the value the pusher saw (git push
	// --force-with-lease), refused with "stale info" otherwise (#43).
	Lease bool
	// Signed, when set, is the pusher's own signed statement of this
	// update (a gateway pushes on users' behalf); otherwise Repo.Signer
	// signs, if set.
	Signed *SignedUpdate
}

// Result is a ref's outcome: Err empty on success.
type Result struct {
	Name string
	Err  string
}

// Repo is one repository on a store.
type Repo struct {
	// Name is the repository's full name, which signed statements name.
	Name string
	// Key, when set, stands for Name in KV keys: an organization's
	// repositories are keyed by their ids (r/<id>/...), so a rename or a
	// private name costs nothing.
	Key string
	// Codec, when set, seals every value and hides ref names: a private
	// repository's state on a public KV.
	Codec  Codec
	KV     store.KV
	Blobs  store.Blobs
	Signer *Signer // optional
	Now    func() time.Time
	// Guard, when set, runs first in every transaction that writes the
	// repository's state or issues, and aborts it with its error: the
	// gateway checks there that a private repository's key is still its
	// organization's current one, so nothing is sealed under a key a
	// removed member holds.
	Guard func(ctx context.Context, tx store.Tx) error
}

// Also is r with check run in its write transactions too, after Guard: a
// precondition one write needs, such as the gateway's that a repack's pack
// is not being deleted.
func (r *Repo) Also(check func(ctx context.Context, tx store.Tx) error) *Repo {
	c := *r
	guard := r.Guard
	c.Guard = func(ctx context.Context, tx store.Tx) error {
		if guard != nil {
			if err := guard(ctx, tx); err != nil {
				return err
			}
		}
		return check(ctx, tx)
	}
	return &c
}

// Update runs fn in a transaction on the repository's stream, after Guard.
func (r *Repo) Update(ctx context.Context, fn func(tx store.Tx) error) error {
	return r.KV.Update(ctx, func(tx store.Tx) error {
		if r.Guard != nil {
			if err := r.Guard(ctx, tx); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// Codec seals a private repository's values and names.
type Codec interface {
	// Seal and Open seal a value stored under key, bound to it.
	Seal(key string, v []byte) ([]byte, error)
	Open(key string, v []byte) ([]byte, error)
	// Name is the key segment standing for a ref name.
	Name(ref string) string
}

func (r *Repo) prefix() string {
	if r.Key != "" {
		return "r/" + r.Key + "/"
	}
	return "r/" + r.Name + "/"
}

// MultiNamer is a Codec whose ref names change with its key (a private
// repository's, per epoch): Names are a ref's key segments under every key
// it may still be under, the current one (Name) first.
type MultiNamer interface {
	Names(ref string) []string
}

// findRef reads ref name in tx under its current key, or under an older
// one a re-seal has not moved it from yet: the key it is under, and its
// value, opened.
func (r *Repo) findRef(ctx context.Context, tx store.Tx, name string) (key, v []byte, found bool, err error) {
	key = r.refKey(name)
	if v, found, err = r.get(ctx, tx, key); err != nil || found {
		return key, v, found, err
	}
	mn, ok := r.Codec.(MultiNamer)
	if !ok {
		return key, nil, false, nil
	}
	for _, seg := range mn.Names(name)[1:] {
		k := []byte(r.refPrefix() + seg)
		if v, found, err = r.get(ctx, tx, k); err != nil || found {
			return k, v, found, err
		}
	}
	return r.refKey(name), nil, false, nil
}

func (r *Repo) refKey(name string) []byte {
	if r.Codec != nil {
		name = r.Codec.Name(name)
	}
	return []byte(r.refPrefix() + name)
}

// creates reports whether any update may create a ref.
func creates(updates []RefUpdate) bool {
	for _, u := range updates {
		if u.New != "" && (u.Old == "" || u.Force) {
			return true
		}
	}
	return false
}

// refNames lists the repository's ref names, in tx when it can scan (at
// its snapshot, so a later commit conflicts with it), else as of the latest
// commit.
func (r *Repo) refNames(ctx context.Context, tx store.Tx) (map[string]bool, error) {
	var kvs []store.KeyValue
	var err error
	if sc, ok := tx.(store.TxScanner); ok {
		kvs, err = sc.Scan(ctx, []byte(r.refPrefix()))
	} else {
		kvs, err = r.KV.Scan(ctx, []byte(r.refPrefix()))
	}
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, kv := range kvs {
		name := strings.TrimPrefix(string(kv.Key), r.refPrefix())
		if r.Codec != nil {
			v, err := r.open(kv.Key, kv.Value)
			if err != nil {
				return nil, err
			}
			var e RefEntry
			if err := json.Unmarshal(v, &e); err != nil {
				return nil, fmt.Errorf("repo: %s: %w", kv.Key, err)
			}
			name = e.Name
		}
		names[name] = true
	}
	return names, nil
}

// refConflict names a ref that name cannot sit beside, as in git, where a
// ref is a file and its name's parents are directories: an existing ref
// that is a parent of name (refs/heads/topic for refs/heads/topic/sub),
// read in tx, or one of have below name. Git clients could not fetch both,
// and a repack's scratch repository could not hold them (#41).
func (r *Repo) refConflict(ctx context.Context, tx store.Tx, name string, have map[string]bool) (string, error) {
	for i := len("refs/"); i < len(name); i++ {
		if name[i] != '/' {
			continue
		}
		parent := name[:i]
		if have[parent] {
			return parent, nil
		}
		if _, _, found, err := r.findRef(ctx, tx, parent); err != nil {
			return "", err
		} else if found {
			return parent, nil
		}
	}
	var below []string
	for n := range have {
		if strings.HasPrefix(n, name+"/") {
			below = append(below, n)
		}
	}
	if len(below) > 0 {
		slices.Sort(below)
		return below[0], nil
	}
	return "", nil
}

// get reads key in tx, opened.
func (r *Repo) get(ctx context.Context, tx store.Tx, key []byte) ([]byte, bool, error) {
	v, found, err := tx.Get(ctx, key)
	if err != nil || !found || r.Codec == nil {
		return v, found, err
	}
	v, err = r.Codec.Open(string(key), v)
	return v, err == nil, err
}

// put writes key in tx, sealed.
func (r *Repo) put(tx store.Tx, key, v []byte) error {
	if r.Codec != nil {
		var err error
		if v, err = r.Codec.Seal(string(key), v); err != nil {
			return err
		}
	}
	return tx.Put(key, v)
}

func (r *Repo) open(key, v []byte) ([]byte, error) {
	if r.Codec == nil {
		return v, nil
	}
	return r.Codec.Open(string(key), v)
}
func (r *Repo) headKey() []byte       { return []byte(r.prefix() + "HEAD") }
func (r *Repo) genKey() []byte        { return []byte(r.prefix() + "gen") }
func (r *Repo) pushesKey() []byte     { return []byte(r.prefix() + "pushes") }
func (r *Repo) refPrefix() string     { return r.prefix() + "ref/" }
func (r *Repo) packPrefix() string    { return r.prefix() + "pack/" }
func (r *Repo) retiredPrefix() string { return r.prefix() + "retired/" }

func (r *Repo) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// State is a repository as of one read.
type State struct {
	Head    string              `json:"head,omitempty"` // symbolic target, "" if unset
	Refs    map[string]RefEntry `json:"refs"`           // by full ref name
	Packs   []PackEntry         `json:"packs"`          // oldest first
	Retired []Retired           `json:"retired,omitempty"`
	Gen     uint64              `json:"gen"`
	Pushes  uint64              `json:"pushes"`
	ACL     *ACL                `json:"acl,omitempty"` // nil unless made through a gateway
}

// Load reads the whole repository at one snapshot.
func (r *Repo) Load(ctx context.Context) (*State, error) {
	kvs, err := r.KV.Scan(ctx, []byte(r.prefix()))
	if err != nil {
		return nil, err
	}
	st := &State{Refs: map[string]RefEntry{}}
	for _, kv := range kvs {
		k := string(kv.Key)
		v, err := r.open(kv.Key, kv.Value)
		if err != nil {
			return nil, err
		}
		switch {
		case k == string(r.headKey()):
			st.Head = string(v)
		case k == string(r.genKey()):
			st.Gen, err = parseCount(v)
		case k == string(r.pushesKey()):
			st.Pushes, err = parseCount(v)
		case k == string(r.aclKey()):
			st.ACL = &ACL{}
			err = json.Unmarshal(v, st.ACL)
		case strings.HasPrefix(k, r.refPrefix()):
			var e RefEntry
			err = json.Unmarshal(v, &e)
			name := strings.TrimPrefix(k, r.refPrefix())
			if r.Codec != nil {
				name, e.Name = e.Name, ""
			}
			st.Refs[name] = e
		case strings.HasPrefix(k, r.packPrefix()):
			var p PackEntry
			err = json.Unmarshal(v, &p)
			st.Packs = append(st.Packs, p)
		case strings.HasPrefix(k, r.retiredPrefix()):
			var t Retired
			err = json.Unmarshal(v, &t)
			st.Retired = append(st.Retired, t)
		}
		if err != nil {
			return nil, fmt.Errorf("repo: %s: %w", k, err)
		}
	}
	sort.Slice(st.Packs, func(i, j int) bool { return st.Packs[i].Time < st.Packs[j].Time })
	return st, nil
}

func parseCount(v []byte) (uint64, error) { return strconv.ParseUint(string(v), 10, 64) }

// count reads a counter in tx; absent is 0.
func (r *Repo) count(ctx context.Context, tx store.Tx, key []byte) (uint64, error) {
	v, found, err := r.get(ctx, tx, key)
	if err != nil || !found {
		return 0, err
	}
	return parseCount(v)
}

func (r *Repo) putCount(tx store.Tx, key []byte, n uint64) error {
	return r.put(tx, key, []byte(strconv.FormatUint(n, 10)))
}

// Push records pack (nil when the push carries no new objects) and applies
// the ref updates in one transaction. gen is the prune generation the pusher
// listed at: its pack leaves out objects the refs it listed reach, so a
// prune since then may have dropped objects it needs, and every ref is
// refused with "fetch first" (a retried push lists again). Otherwise a ref
// whose current value is not the Old its pusher saw is refused unless
// forced, and the others apply, as a non-atomic git push does. The
// transaction is retried on a conflict, and each retry re-checks everything.
func (r *Repo) Push(ctx context.Context, gen uint64, pack *PackEntry, updates []RefUpdate) ([]Result, error) {
	return r.PushChecked(ctx, gen, pack, updates, nil)
}

// Check decides one ref update against the repository's ACL, read in the
// push's own transaction (nil when it has none): a refusal reason, or "".
// tx is that transaction, for anything else the decision reads (an
// organization's member record, in the same stream).
type Check func(ctx context.Context, tx store.Tx, acl *ACL, u RefUpdate) string

// PushChecked is Push with check deciding each update inside the
// transaction, so a revocation and a push are ordered: once SetRole
// returns, no later push decides with the old role.
func (r *Repo) PushChecked(ctx context.Context, gen uint64, pack *PackEntry, updates []RefUpdate, check Check) ([]Result, error) {
	if pack != nil && r.Signer != nil {
		pack.Pusher = r.Signer.Address()
	}
	var results []Result
	err := r.Update(ctx, func(tx store.Tx) error {
		results = results[:0]
		// The refs, for the conflict check, listed in the transaction
		// (#41): a push that commits a conflicting ref after the listing
		// conflicts with this one, which is re-run and lists again.
		var have map[string]bool
		if creates(updates) {
			var err error
			if have, err = r.refNames(ctx, tx); err != nil {
				return err
			}
		}
		cur, err := r.count(ctx, tx, r.genKey())
		if err != nil {
			return err
		}
		if cur != gen {
			for _, u := range updates {
				results = append(results, Result{u.Name, "fetch first"})
			}
			return errNothing
		}
		var acl *ACL
		if check != nil {
			if acl, err = r.readACL(ctx, tx); err != nil {
				return err
			}
		}
		applied := 0
		for _, u := range updates {
			if check != nil {
				if reason := check(ctx, tx, acl, u); reason != "" {
					results = append(results, Result{u.Name, reason})
					continue
				}
			}
			res, err := r.applyRef(ctx, tx, pack, u, have)
			if err != nil {
				return err
			}
			results = append(results, res)
			if res.Err == "" {
				applied++
				if u.New == "" {
					delete(have, u.Name)
				} else if have != nil {
					have[u.Name] = true
				}
			}
		}
		if applied == 0 {
			return errNothing
		}
		if pack != nil {
			pack.Time = r.now().UnixNano()
			v, _ := json.Marshal(pack)
			if err := r.put(tx, []byte(r.packPrefix()+pack.ID), v); err != nil {
				return err
			}
		}
		n, err := r.count(ctx, tx, r.pushesKey())
		if err != nil {
			return err
		}
		if err := r.putCount(tx, r.pushesKey(), n+1); err != nil {
			return err
		}
		return r.setHead(ctx, tx, updates)
	})
	if err == errNothing {
		err = nil
	}
	return results, err
}

func (r *Repo) applyRef(ctx context.Context, tx store.Tx, pack *PackEntry, u RefUpdate, have map[string]bool) (Result, error) {
	key := r.refKey(u.Name)
	at, cur, found, err := r.findRef(ctx, tx, u.Name)
	if err != nil {
		return Result{}, err
	}

	var curOID string
	if found {
		var e RefEntry
		if err := json.Unmarshal(cur, &e); err != nil {
			return Result{}, fmt.Errorf("repo: %s: %w", key, err)
		}
		curOID = e.OID
	}
	if u.Force && u.Lease && curOID != u.Old {
		return Result{u.Name, "stale info"}, nil
	}
	if !u.Force && curOID != u.Old {
		return Result{u.Name, "fetch first"}, nil
	}
	if !found && u.New != "" {
		if other, err := r.refConflict(ctx, tx, u.Name, have); err != nil {
			return Result{}, err
		} else if other != "" {
			return Result{u.Name, "ref conflicts with " + other}, nil
		}
	}
	if u.New == "" {
		if !found {
			return Result{u.Name, "no such ref"}, nil
		}
		return Result{Name: u.Name}, tx.Delete(at)
	}
	e := RefEntry{OID: u.New, Update: u.Signed}
	if e.Update == nil && r.Signer != nil {
		packID := ""
		if pack != nil {
			packID = pack.SHA256
		}
		s, err := r.Signer.Sign(Update{
			Repo: r.Name, Ref: u.Name, Old: curOID, New: u.New,
			Pack: packID, Time: r.now().Unix(),
		})
		if err != nil {
			return Result{}, err
		}
		e.Update = s
	}
	if r.Codec != nil {
		e.Name = u.Name
	}
	// A ref still under an older key's name moves to the current one in
	// this write: it never exists under both.
	if found && string(at) != string(key) {
		if err := tx.Delete(at); err != nil {
			return Result{}, err
		}
	}
	v, _ := json.Marshal(e)
	return Result{Name: u.Name}, r.put(tx, key, v)
}

// errNothing aborts a transaction in which every ref was refused.
var errNothing = errors.New("repo: nothing to commit")

// ErrStale is a repack whose snapshot no longer describes the repository: a
// pack it merged is gone (another repack), or, when pruning, a push landed
// or another prune ran. Nothing was changed; repack again.
var ErrStale = errors.New("repo: the repository changed during the repack")

// ReplacePacks swaps the live packs merged (all listed in base) for pack,
// which holds their objects, in one transaction; nil pack when nothing is
// left. The merged packs not reused as pack are retired. prune says pack
// dropped objects no ref in base reaches: then base must still be current
// (no push since, no other prune), and the prune generation is bumped so
// that a push listed before it is refused rather than recorded with a pack
// that may need what was dropped.
func (r *Repo) ReplacePacks(ctx context.Context, base *State, merged []PackEntry, pack *PackEntry, prune bool) error {
	return r.Update(ctx, func(tx store.Tx) error {
		for _, m := range merged {
			if _, found, err := tx.Get(ctx, []byte(r.packPrefix()+m.ID)); err != nil || !found {
				if err == nil {
					err = ErrStale
				}
				return err
			}
		}
		if prune {
			gen, err := r.count(ctx, tx, r.genKey())
			if err != nil {
				return err
			}
			pushes, err := r.count(ctx, tx, r.pushesKey())
			if err != nil {
				return err
			}
			if gen != base.Gen || pushes != base.Pushes {
				return ErrStale
			}
			if err := r.putCount(tx, r.genKey(), gen+1); err != nil {
				return err
			}
		}
		now := r.now()
		for _, m := range merged {
			if pack != nil && m.ID == pack.ID {
				continue
			}
			if err := tx.Delete([]byte(r.packPrefix() + m.ID)); err != nil {
				return err
			}
			v, _ := json.Marshal(Retired{ID: m.ID, Time: now.Unix()})
			if err := r.put(tx, []byte(r.retiredPrefix()+m.ID), v); err != nil {
				return err
			}
		}
		if pack == nil {
			return nil
		}
		pack.Time = now.UnixNano()
		v, _ := json.Marshal(pack)
		return r.put(tx, []byte(r.packPrefix()+pack.ID), v)
	})
}

// Forget removes retired packs' records, once their blobs are deleted,
// cannot be, or are live again (identical content pushed since), in one
// transaction: every KV commit is billed as a whole chunk.
func (r *Repo) Forget(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	return r.Update(ctx, func(tx store.Tx) error {
		for _, id := range ids {
			if err := tx.Delete([]byte(r.retiredPrefix() + id)); err != nil {
				return err
			}
		}
		return nil
	})
}

// setHead keeps HEAD on a live branch: when it is unset or names a branch
// that no longer exists, it moves to main, else master, else the first
// pushed branch, else the first branch left; with no branch left it is
// cleared.
func (r *Repo) setHead(ctx context.Context, tx store.Tx, updates []RefUpdate) error {
	cur, found, err := r.get(ctx, tx, r.headKey())
	if err != nil {
		return err
	}
	if found {
		_, _, alive, err := r.findRef(ctx, tx, string(cur))
		if err != nil || alive {
			return err
		}
	}
	var pushed []string
	for _, u := range updates {
		if strings.HasPrefix(u.Name, "refs/heads/") && u.New != "" {
			pushed = append(pushed, u.Name)
		}
	}
	left, err := r.branchesLeft(ctx, tx, updates)
	if err != nil {
		return err
	}
	var order []string
	for _, from := range [][]string{pushed, left} {
		for _, pref := range []string{"refs/heads/main", "refs/heads/master"} {
			if slices.Contains(from, pref) {
				order = append(order, pref)
			}
		}
		order = append(order, from...)
	}
	for _, b := range order {
		// Read in the transaction: a branch listed outside it may be gone.
		if _, _, alive, err := r.findRef(ctx, tx, b); err != nil {
			return err
		} else if alive {
			return r.put(tx, r.headKey(), []byte(b))
		}
	}
	if found {
		return tx.Delete(r.headKey())
	}
	return nil
}

// branchesLeft lists the branches the repository has once updates apply,
// sorted: scanned in tx when it can, else as of the latest commit with
// updates applied.
func (r *Repo) branchesLeft(ctx context.Context, tx store.Tx, updates []RefUpdate) ([]string, error) {
	var kvs []store.KeyValue
	var err error
	sc, inTx := tx.(store.TxScanner)
	if inTx {
		kvs, err = sc.Scan(ctx, []byte(r.refPrefix()))
	} else {
		kvs, err = r.KV.Scan(ctx, []byte(r.refPrefix()))
	}
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, kv := range kvs {
		name := strings.TrimPrefix(string(kv.Key), r.refPrefix())
		if r.Codec != nil {
			v, err := r.open(kv.Key, kv.Value)
			if err != nil {
				return nil, err
			}
			var e RefEntry
			if err := json.Unmarshal(v, &e); err != nil {
				return nil, err
			}
			name = e.Name
		}
		set[name] = true
	}
	if !inTx {
		for _, u := range updates {
			set[u.Name] = u.New != ""
		}
	}
	var out []string
	for n, ok := range set {
		if ok && strings.HasPrefix(n, "refs/heads/") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Names lists every repository in the stream: those with a HEAD (a branch
// was pushed), an ACL (made through a gateway), or any ref or pack, live
// or retired: a repository of tags only has no HEAD, and in direct mode no
// ACL, but is one (#42).
func Names(ctx context.Context, kv store.KV) ([]string, error) {
	kvs, err := kv.Scan(ctx, []byte("r/"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range kvs {
		name, seg, _ := split(string(e.Key))
		switch seg {
		case "HEAD", "acl", "ref", "pack", "retired":
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

// LivePacks is the live packs of every repository among kvs (a scan of
// "r/").
func LivePacks(kvs []store.KeyValue) map[string]bool {
	live := map[string]bool{}
	for _, e := range kvs {
		if _, seg, rest := split(string(e.Key)); seg == "pack" {
			live[rest] = true
		}
	}
	return live
}

// PackInUse reports whether any repository in the stream lists id as a live
// pack. A blob id can be shared: the store dedups identical content.
func PackInUse(ctx context.Context, kv store.KV, id string) (bool, error) {
	kvs, err := kv.Scan(ctx, []byte("r/"))
	if err != nil {
		return false, err
	}
	for _, e := range kvs {
		if _, seg, rest := split(string(e.Key)); seg == "pack" && rest == id {
			return true, nil
		}
	}
	return false, nil
}

// split parses r/<name>/<seg>[/<rest>]: the name ends at the first reserved
// segment, which ValidName keeps out of names.
func split(key string) (name, seg, rest string) {
	parts := strings.Split(strings.TrimPrefix(key, "r/"), "/")
	for i, p := range parts {
		if i > 0 && reserved[p] {
			return strings.Join(parts[:i], "/"), p, strings.Join(parts[i+1:], "/")
		}
	}
	return "", "", ""
}

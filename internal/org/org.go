// Package org keeps organizations, their members and their repositories in
// 0G's KV (design: docs/design/accounts-orgs-private-repos.md §4).
//
// The registry stream, owned by the 0github operator's account, holds what
// must be global:
//
//	org/<name>                    a Record: the org's account and stream
//	acct/<account id>             the org name an account backs (one each)
//	user/<user>/org/<name>        a Membership: "my organizations"
//	personal/<user>               the user's personal namespace (username)
//	key/<storage key address>     a KeyOwner: whose key it is, for which org
//
// Each organization's own stream, owned (and paid for) by its account, holds
// the rest:
//
//	meta                          a Meta
//	member/<user>                 a Member
//	crypt/current                 the current epoch (decimal)
//	crypt/<epoch>/<key address>   the epoch's content key, wrapped to that key
//	name/<repo name>              a public repository's id
//	name/~<hmac>                  a private repository's id
//	repo/<id>                     a RepoRecord
//	maint                         a Maint: the maintenance key's public half
//	orphan/<id>                   a pack a refused push left behind
//	r/<id>/...                    the repository itself (package repo)
//
// Every change that touches both streams is one transaction across them, so
// the registry is never out of step with the organizations.
package org

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Kind is an organization's: a real one, or a user's personal namespace.
type Kind string

const (
	KindOrg      Kind = "org"
	KindPersonal Kind = "personal"
)

// Role is a member's role in an organization.
type Role string

const (
	Owner  Role = "owner"
	Admin  Role = "admin"
	Member Role = "member"
)

// Rank orders roles: owner > admin > member > none ("").
func (r Role) Rank() int {
	switch r {
	case Owner:
		return 3
	case Admin:
		return 2
	case Member:
		return 1
	}
	return 0
}

// ParseRole reads owner, admin or member.
func ParseRole(s string) (Role, error) {
	switch r := Role(s); r {
	case Owner, Admin, Member:
		return r, nil
	}
	return "", fmt.Errorf("role %q: want owner, admin or member", s)
}

// Visibility is a repository's.
const (
	Public  = "public"
	Private = "private"
)

// Record is an organization in the registry.
type Record struct {
	Name    string         `json:"name"`
	Account string         `json:"account"`
	Stream  store.StreamID `json:"stream"` // zero while the name is only reserved
	Kind    Kind           `json:"kind"`
	Created int64          `json:"created"`
	// Owner is who created it: while the name is only reserved, its one
	// member; then the members are in the stream. A personal namespace's
	// owner is its user.
	Owner string `json:"owner,omitempty"`
	// Made, while the name is only reserved, is a stream an earlier set-up
	// made for it and did not finish setting up: the next one finishes
	// with it rather than make another the account would hold untracked
	// (#56).
	Made store.StreamID `json:"made,omitzero"`
	// MadeAt is when Made was recorded: recorded before the stream is
	// created, so a set-up that never got to create it is told apart from
	// one still under way by its age.
	MadeAt int64 `json:"madeAt,omitempty"`
	// Superseded are streams set-ups recorded (Made) and another set-up
	// replaced: one taken for gone may still be created later, by a
	// set-up that was only slow, and the account would hold it untracked.
	// Kept, also once the name is set up, for reconciliation (#56).
	Superseded []store.StreamID `json:"superseded,omitempty"`
}

// Meta is an organization's own description, in its stream.
type Meta struct {
	Name    string `json:"name"`
	Account string `json:"account"`
	Kind    Kind   `json:"kind"`
	Created int64  `json:"created"`
}

// Key is a member's storage key of the organization's account.
type Key struct {
	Address   string `json:"address"`
	PubKey    string `json:"pubkey"` // uncompressed, hex: content keys are wrapped to it
	Principal string `json:"principal"`
	Linked    int64  `json:"linked"`
	// ID is the key's id at 0G's account service, where it is revoked,
	// and Name what it is called there ("" for keys linked by
	// `0git org link`).
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// MemberRec is a member of an organization. User is their 0github
// identity (repo.UserID): their 0G user id, or, without a 0G account
// service, their wallet address.
type MemberRec struct {
	User  string `json:"user"`
	Role  Role   `json:"role"`
	Keys  []Key  `json:"keys,omitempty"`
	Added int64  `json:"added"`
	By    string `json:"by,omitempty"`
}

// Membership is the registry's index of a user's organizations.
type Membership struct {
	Role Role `json:"role"`
}

// KeyOwner is the registry's index of storage keys.
type KeyOwner struct {
	User string `json:"user"`
	Org  string `json:"org"`
}

// RepoRec is a repository of an organization. A private one's Name is
// sealed into SealedName.
type RepoRec struct {
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	SealedName []byte `json:"sealedName,omitempty"`
	Visibility string `json:"visibility"`
	// Epoch is the content key epoch the repository's KV values are sealed
	// under (private only); its packs name their own.
	Epoch   uint32 `json:"epoch,omitempty"`
	Created int64  `json:"created"`
}

// Errors.
var (
	ErrNoOrg     = errors.New("no such organization")
	ErrTaken     = errors.New("name taken")
	ErrNoMember  = errors.New("not a member")
	ErrForbidden = repo.ErrForbidden
	ErrKeyTaken  = errors.New("storage key linked to someone else")
	ErrPending   = errors.New("storage not set up yet")
	ErrNoRepo    = repo.ErrNoRepo
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// ValidName reports whether s may name an organization, or a repository
// inside one. It is also a valid segment of a 0g:// URL: not one of the
// key segments repo.ValidName reserves (pack, ref, HEAD...), which
// git-remote-0g refuses (#57).
func ValidName(s string) bool {
	return LookupName(s) && repo.ValidName(s)
}

// LookupName reports whether s may name an existing organization or
// repository: ValidName's rule before #57, which names made then (pack,
// ref...) still meet, so that they stay reachable on the web. New names
// must meet ValidName.
func LookupName(s string) bool { return nameRE.MatchString(s) && !strings.HasSuffix(s, ".git") }

func jsonOf(v any) []byte { b, _ := json.Marshal(v); return b }

func getJSON(ctx context.Context, tx store.MultiTx, s store.StreamID, key string, v any) (bool, error) {
	b, found, err := tx.Get(ctx, s, []byte(key))
	if err != nil || !found {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("org: %s: %w", key, err)
	}
	return true, nil
}

// Read reads one key outside a transaction.
func Read(ctx context.Context, m store.Streams, s store.StreamID, key string, v any) (bool, error) {
	b, found, err := m.Read(ctx, s, []byte(key))
	if err != nil || !found {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("org: %s: %w", key, err)
	}
	return true, nil
}

// Registry is the registry stream of a deployment.
type Registry struct {
	Streams store.Streams
	ID      store.StreamID
}

// Lookup reads an organization's record.
func (g Registry) Lookup(ctx context.Context, name string) (*Record, error) {
	var r Record
	found, err := Read(ctx, g.Streams, g.ID, "org/"+name, &r)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrNoOrg, name)
	}
	return &r, nil
}

// ByAccount is the organization a 0G account backs.
func (g Registry) ByAccount(ctx context.Context, account string) (string, error) {
	var name string
	found, err := Read(ctx, g.Streams, g.ID, "acct/"+account, &name)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("%w: no organization for account %s", ErrNoOrg, account)
	}
	return name, nil
}

// KeyOwner reads whose a storage key is.
func (g Registry) KeyOwner(ctx context.Context, addr string) (*KeyOwner, error) {
	var k KeyOwner
	found, err := Read(ctx, g.Streams, g.ID, "key/"+repo.Addr(addr), &k)
	if err != nil || !found {
		return nil, err
	}
	return &k, nil
}

// UserOrgs lists a user's organizations and roles.
func (g Registry) UserOrgs(ctx context.Context, user string) (map[string]Role, error) {
	prefix := "user/" + repo.UserID(user) + "/org/"
	kvs, err := g.Streams.Scan(ctx, g.ID, []byte(prefix))
	if err != nil {
		return nil, err
	}
	out := map[string]Role{}
	for _, kv := range kvs {
		var m Membership
		if err := json.Unmarshal(kv.Value, &m); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(string(kv.Key), prefix)] = m.Role
	}
	return out, nil
}

// Orgs lists every organization.
func (g Registry) Orgs(ctx context.Context) ([]Record, error) {
	kvs, err := g.Streams.Scan(ctx, g.ID, []byte("org/"))
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, kv := range kvs {
		var r Record
		if err := json.Unmarshal(kv.Value, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Create registers a new organization and its first member, an owner, in
// one transaction across the registry and the org's stream. A record with
// no stream reserves the name: it names its owner, and SetUp gives it its
// stream later. Two creations of one name, of two names on one account,
// or of two personal namespaces of one user: one wins.
func (g Registry) Create(ctx context.Context, rec Record, owner MemberRec) error {
	if !ValidName(rec.Name) {
		return fmt.Errorf("org: bad name %q", rec.Name)
	}
	owner.User, owner.Role = repo.UserID(owner.User), Owner
	if owner.User == "" {
		return errors.New("org: the owner needs a user id")
	}
	if rec.Kind == "" {
		rec.Kind = KindOrg
	}
	rec.Owner = owner.User
	return g.Streams.Update(ctx, func(tx store.MultiTx) error {
		var cur Record
		if found, err := getJSON(ctx, tx, g.ID, "org/"+rec.Name, &cur); err != nil || found {
			if err == nil {
				err = fmt.Errorf("%w: %s is taken", ErrTaken, rec.Name)
			}
			return err
		}
		var name string
		if found, err := getJSON(ctx, tx, g.ID, "acct/"+rec.Account, &name); err != nil || found {
			if err == nil {
				err = fmt.Errorf("%w: account %s already backs %s", ErrTaken, rec.Account, name)
			}
			return err
		}
		if rec.Kind == KindPersonal {
			if found, err := getJSON(ctx, tx, g.ID, "personal/"+owner.User, &name); err != nil || found {
				if err == nil {
					err = fmt.Errorf("%w: you already have a username, %s", ErrTaken, name)
				}
				return err
			}
			if err := tx.Put(g.ID, []byte("personal/"+owner.User), jsonOf(rec.Name)); err != nil {
				return err
			}
		}
		if err := tx.Put(g.ID, []byte("org/"+rec.Name), jsonOf(rec)); err != nil {
			return err
		}
		if err := tx.Put(g.ID, []byte("acct/"+rec.Account), jsonOf(rec.Name)); err != nil {
			return err
		}
		if rec.Stream.IsZero() {
			return tx.Put(g.ID, []byte("user/"+owner.User+"/org/"+rec.Name), jsonOf(Membership{Role: Owner}))
		}
		return g.initStream(ctx, tx, rec, owner)
	})
}

// initStream writes a new organization's stream: its meta and its owner.
func (g Registry) initStream(ctx context.Context, tx store.MultiTx, rec Record, owner MemberRec) error {
	if _, found, err := tx.Get(ctx, rec.Stream, []byte("meta")); err != nil || found {
		if err == nil {
			err = fmt.Errorf("%w: stream %s already holds an organization", ErrTaken, rec.Stream)
		}
		return err
	}
	if err := tx.Put(rec.Stream, []byte("meta"), jsonOf(Meta{Name: rec.Name, Account: rec.Account, Kind: rec.Kind, Created: rec.Created})); err != nil {
		return err
	}
	return g.putMember(ctx, tx, rec, owner)
}

// Pending says the record reserves its name: its stream is not set up yet.
func (r Record) Pending() bool { return r.Stream.IsZero() }

// SetUp gives a reserved organization its stream, made by its account, and
// writes its owner there; the record it answers is the organization's now.
func (g Registry) SetUp(ctx context.Context, name string, stream store.StreamID, now int64) (*Record, error) {
	var out Record
	err := g.Streams.Update(ctx, func(tx store.MultiTx) error {
		var rec Record
		if found, err := getJSON(ctx, tx, g.ID, "org/"+name, &rec); err != nil || !found {
			if err == nil {
				err = fmt.Errorf("%w: %s", ErrNoOrg, name)
			}
			return err
		}
		if !rec.Pending() {
			return fmt.Errorf("%w: %s is set up already", ErrTaken, name)
		}
		// The stream must be the one recorded: a set-up whose record
		// was replaced (taken for gone) does not bind its own.
		if !rec.Made.IsZero() && rec.Made != stream {
			return fmt.Errorf("%w: %s is being set up with another stream", ErrMadeChanged, name)
		}
		owner := MemberRec{User: rec.Owner, Role: Owner, Added: now, By: rec.Owner}
		rec.Stream, rec.Made, rec.MadeAt = stream, store.StreamID{}, 0
		// A set-up taken for gone whose replacement then failed (and
		// cleared Made) may finish late with its own stream: it exists
		// and the gateway writes it, so it is the organization's now and
		// no longer a superseded candidate. A bound stream is never in
		// Superseded; the others stay recorded (#104).
		rec.Superseded = slices.DeleteFunc(rec.Superseded, func(s store.StreamID) bool { return s == stream })
		if len(rec.Superseded) == 0 {
			rec.Superseded = nil
		}
		if err := tx.Put(g.ID, []byte("org/"+name), jsonOf(rec)); err != nil {
			return err
		}
		out = rec
		return g.initStream(ctx, tx, rec, owner)
	})
	return &out, err
}

// ErrMadeChanged is a Made whose expected earlier value was not the
// recorded one: another set-up recorded its stream first.
var ErrMadeChanged = errors.New("another set-up is under way")

// Made records stream as the reserved name's, before the set-up creates it
// (its id is known from the creating key), if the recorded one is still
// expect: a set-up cut short anywhere after this is finished with it, and
// of two set-ups at once only one records its stream (#56).
func (g Registry) Made(ctx context.Context, name string, stream, expect store.StreamID, now int64) error {
	return g.Streams.Update(ctx, func(tx store.MultiTx) error {
		var rec Record
		if found, err := getJSON(ctx, tx, g.ID, "org/"+name, &rec); err != nil || !found {
			if err == nil {
				err = fmt.Errorf("%w: %s", ErrNoOrg, name)
			}
			return err
		}
		if !rec.Pending() {
			return fmt.Errorf("%w: %s is set up already", ErrTaken, name)
		}
		if rec.Made != expect {
			return ErrMadeChanged
		}
		if !rec.Made.IsZero() && rec.Made != stream && !slices.Contains(rec.Superseded, rec.Made) {
			rec.Superseded = append(rec.Superseded, rec.Made)
		}
		rec.Made, rec.MadeAt = stream, now
		return tx.Put(g.ID, []byte("org/"+name), jsonOf(rec))
	})
}

// Personal is a user's personal namespace, "" if they have none yet.
func (g Registry) Personal(ctx context.Context, user string) (string, error) {
	var name string
	_, err := Read(ctx, g.Streams, g.ID, "personal/"+repo.UserID(user), &name)
	return name, err
}

// putMember writes a member and the registry's indexes of them and their
// keys, in tx.
func (g Registry) putMember(ctx context.Context, tx store.MultiTx, rec Record, m MemberRec) error {
	for _, k := range m.Keys {
		var ko KeyOwner
		found, err := getJSON(ctx, tx, g.ID, "key/"+k.Address, &ko)
		if err != nil {
			return err
		}
		if found && (ko.User != m.User || ko.Org != rec.Name) {
			return fmt.Errorf("%w: %s", ErrKeyTaken, k.Address)
		}
		if err := tx.Put(g.ID, []byte("key/"+k.Address), jsonOf(KeyOwner{User: m.User, Org: rec.Name})); err != nil {
			return err
		}
	}
	if err := tx.Put(g.ID, []byte("user/"+m.User+"/org/"+rec.Name), jsonOf(Membership{Role: m.Role})); err != nil {
		return err
	}
	return tx.Put(rec.Stream, []byte("member/"+m.User), jsonOf(m))
}

// GetMember reads a member in tx; nil if not one.
func GetMember(ctx context.Context, tx store.MultiTx, rec Record, user string) (*MemberRec, error) {
	var m MemberRec
	found, err := getJSON(ctx, tx, rec.Stream, "member/"+repo.UserID(user), &m)
	if err != nil || !found {
		return nil, err
	}
	return &m, nil
}

// Members lists an organization's members.
func Members(ctx context.Context, m store.Streams, rec Record) ([]MemberRec, error) {
	if rec.Pending() {
		return nil, nil
	}
	kvs, err := m.Scan(ctx, rec.Stream, []byte("member/"))
	if err != nil {
		return nil, err
	}
	return members(kvs)
}

// MembersIn lists an organization's members in tx.
func MembersIn(ctx context.Context, tx store.MultiTx, rec Record) ([]MemberRec, error) {
	if rec.Pending() {
		return nil, nil
	}
	kvs, err := tx.Scan(ctx, rec.Stream, []byte("member/"))
	if err != nil {
		return nil, err
	}
	return members(kvs)
}

func members(kvs []store.KeyValue) ([]MemberRec, error) {
	var out []MemberRec
	for _, kv := range kvs {
		var mr MemberRec
		if err := json.Unmarshal(kv.Value, &mr); err != nil {
			return nil, err
		}
		out = append(out, mr)
	}
	return out, nil
}

// SetMember adds user with role, changes their role, or (role "")
// removes them, on by's authority, checked in the same transaction: owners
// manage everyone, admins manage members; an organization keeps an owner.
// onChange runs in the transaction with the members as they will be, so a
// caller can rewrap content keys atomically (nil for nothing).
func (g Registry) SetMember(ctx context.Context, rec Record, by, wallet string, role Role, now int64,
	onChange func(tx store.MultiTx, removed *MemberRec) error) error {
	if rec.Pending() {
		return fmt.Errorf("%w for %s", ErrPending, rec.Name)
	}
	by, wallet = repo.UserID(by), repo.UserID(wallet)
	if wallet == "" {
		return errors.New("org: bad user")
	}
	return g.Streams.Update(ctx, func(tx store.MultiTx) error {
		actor, err := GetMember(ctx, tx, rec, by)
		if err != nil {
			return err
		}
		if actor == nil || actor.Role.Rank() < Admin.Rank() {
			return fmt.Errorf("%w: %s is not an owner or admin of %s", ErrForbidden, by, rec.Name)
		}
		cur, err := GetMember(ctx, tx, rec, wallet)
		if err != nil {
			return err
		}
		touchesOwner := role == Owner || role == Admin || (cur != nil && cur.Role.Rank() >= Admin.Rank())
		if touchesOwner && actor.Role != Owner {
			return fmt.Errorf("%w: only an owner manages owners and admins", ErrForbidden)
		}
		if cur != nil && cur.Role == Owner && role != Owner {
			owners := 0
			kvs, err := tx.Scan(ctx, rec.Stream, []byte("member/"))
			if err != nil {
				return err
			}
			for _, kv := range kvs {
				var m MemberRec
				if json.Unmarshal(kv.Value, &m) == nil && m.Role == Owner {
					owners++
				}
			}
			if owners <= 1 {
				return fmt.Errorf("%w: %s is the last owner of %s", ErrForbidden, wallet, rec.Name)
			}
		}
		if role == "" {
			if cur == nil {
				return fmt.Errorf("%w: %s", ErrNoMember, wallet)
			}
			for _, k := range cur.Keys {
				if err := tx.Delete(g.ID, []byte("key/"+k.Address)); err != nil {
					return err
				}
			}
			if err := tx.Delete(g.ID, []byte("user/"+wallet+"/org/"+rec.Name)); err != nil {
				return err
			}
			if err := tx.Delete(rec.Stream, []byte("member/"+wallet)); err != nil {
				return err
			}
			if onChange != nil {
				return onChange(tx, cur)
			}
			return nil
		}
		m := MemberRec{User: wallet, Role: role, Added: now, By: by}
		if cur != nil {
			m.Keys, m.Added, m.By = cur.Keys, cur.Added, cur.By
		}
		if err := g.putMember(ctx, tx, rec, m); err != nil {
			return err
		}
		if onChange != nil {
			return onChange(tx, nil)
		}
		return nil
	})
}

// LinkKey records a member's storage key of the organization's account.
// onLink runs in the same transaction (to wrap content keys to it).
func (g Registry) LinkKey(ctx context.Context, rec Record, wallet string, k Key, onLink func(tx store.MultiTx) error) error {
	if rec.Pending() {
		return fmt.Errorf("%w for %s", ErrPending, rec.Name)
	}
	wallet, k.Address = repo.UserID(wallet), repo.Addr(k.Address)
	return g.Streams.Update(ctx, func(tx store.MultiTx) error {
		m, err := GetMember(ctx, tx, rec, wallet)
		if err != nil {
			return err
		}
		if m == nil {
			return fmt.Errorf("%w: %s is not a member of %s", ErrNoMember, wallet, rec.Name)
		}
		m.Keys = slices.DeleteFunc(m.Keys, func(x Key) bool { return x.Address == k.Address })
		m.Keys = append(m.Keys, k)
		if err := g.putMember(ctx, tx, rec, *m); err != nil {
			return err
		}
		if onLink != nil {
			return onLink(tx)
		}
		return nil
	})
}

// Join records user as a member with role, or changes their role, on the
// authority of the organization's 0G account, which the caller checked:
// the person joined it (an accepted invitation), so no member's consent is
// asked here. Their linked keys are kept.
func (g Registry) Join(ctx context.Context, rec Record, user string, role Role, now int64, by string) error {
	if rec.Pending() {
		return fmt.Errorf("%w for %s", ErrPending, rec.Name)
	}
	if user = repo.UserID(user); user == "" {
		return errors.New("org: bad user")
	}
	return g.Streams.Update(ctx, func(tx store.MultiTx) error {
		m := MemberRec{User: user, Role: role, Added: now, By: by}
		cur, err := GetMember(ctx, tx, rec, user)
		if err != nil {
			return err
		}
		if cur != nil {
			m.Keys, m.Added, m.By = cur.Keys, cur.Added, cur.By
		}
		return g.putMember(ctx, tx, rec, m)
	})
}

// UnlinkKey removes a member's storage key: from the member, from the
// registry's index, and its content key wraps. It returns the key; onUnlink
// runs in the same transaction (nil for nothing).
func (g Registry) UnlinkKey(ctx context.Context, rec Record, user, addr string, onUnlink func(tx store.MultiTx, k Key) error) (*Key, error) {
	if rec.Pending() {
		return nil, fmt.Errorf("%w for %s", ErrPending, rec.Name)
	}
	user, addr = repo.UserID(user), repo.Addr(addr)
	var gone *Key
	err := g.Streams.Update(ctx, func(tx store.MultiTx) error {
		gone = nil
		m, err := GetMember(ctx, tx, rec, user)
		if err != nil {
			return err
		}
		if m != nil {
			if i := slices.IndexFunc(m.Keys, func(k Key) bool { return k.Address == addr }); i >= 0 {
				k := m.Keys[i]
				gone = &k
				m.Keys = slices.Delete(m.Keys, i, i+1)
			}
		}
		if gone == nil {
			return fmt.Errorf("%w: no key %s of yours in %s", ErrNoMember, addr, rec.Name)
		}
		if err := tx.Delete(g.ID, []byte("key/"+addr)); err != nil {
			return err
		}
		if err := g.putMember(ctx, tx, rec, *m); err != nil {
			return err
		}
		wraps, err := tx.Scan(ctx, rec.Stream, []byte("crypt/"))
		if err != nil {
			return err
		}
		for _, kv := range wraps {
			if strings.HasSuffix(string(kv.Key), "/"+addr) {
				if err := tx.Delete(rec.Stream, kv.Key); err != nil {
					return err
				}
			}
		}
		if onUnlink != nil {
			return onUnlink(tx, *gone)
		}
		return nil
	})
	return gone, err
}

// --- repositories ---

// RepoName is the key of a repository's name index: public names in clear,
// private ones as HMACs under nameKey.
func RepoName(name string, private bool, hmac func(string) string) string {
	if private {
		return "name/~" + hmac(name)
	}
	return "name/" + name
}

// FindRepo finds a repository by name: in clear, else through hmacs, the
// name HMACs to try (one per known epoch, newest first).
func FindRepo(ctx context.Context, m store.Streams, rec Record, name string, hmacs []func(string) string) (*RepoRec, error) {
	if rec.Pending() {
		return nil, fmt.Errorf("%w: %s/%s", ErrNoRepo, rec.Name, name)
	}
	var id string
	var found bool
	var err error
	// The candidates are read one at a time, and a re-seal or a change of
	// visibility moves the name from one to another in one commit: a pass
	// can miss it at both. A miss is believed only after three passes: a
	// move straddles one pass at most, and the next finds where it went.
	for pass := 0; pass < 3 && err == nil && !found; pass++ {
		found, err = Read(ctx, m, rec.Stream, "name/"+name, &id)
		for _, h := range hmacs {
			if err != nil || found {
				break
			}
			found, err = Read(ctx, m, rec.Stream, "name/~"+h(name), &id)
		}
		if len(hmacs) == 0 {
			break // one candidate: nothing to straddle
		}
	}
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s/%s", ErrNoRepo, rec.Name, name)
	}
	var rr RepoRec
	if found, err := Read(ctx, m, rec.Stream, "repo/"+id, &rr); err != nil || !found {
		if err == nil {
			err = fmt.Errorf("%w: %s/%s", ErrNoRepo, rec.Name, name)
		}
		return nil, err
	}
	return &rr, nil
}

// Repos lists an organization's repository records.
func Repos(ctx context.Context, m store.Streams, rec Record) ([]RepoRec, error) {
	if rec.Pending() {
		return nil, nil
	}
	kvs, err := m.Scan(ctx, rec.Stream, []byte("repo/"))
	if err != nil {
		return nil, err
	}
	var out []RepoRec
	for _, kv := range kvs {
		var rr RepoRec
		if err := json.Unmarshal(kv.Value, &rr); err != nil {
			return nil, err
		}
		out = append(out, rr)
	}
	return out, nil
}

// CreateRepo records a new repository and its ACL in one transaction: the
// name must be free in clear and under every hmac given. init writes the
// repository's own first keys (its ACL) in the same transaction.
func CreateRepo(ctx context.Context, m store.Streams, rec Record, rr RepoRec, nameKey string, hmacs []func(string) string,
	init func(tx store.MultiTx) error) error {
	if rec.Pending() {
		return fmt.Errorf("%w for %s", ErrPending, rec.Name)
	}
	return m.Update(ctx, func(tx store.MultiTx) error {
		keys := []string{"name/" + rr.Name}
		for _, h := range hmacs {
			keys = append(keys, "name/~"+h(rr.Name))
		}
		for _, k := range keys {
			if _, found, err := tx.Get(ctx, rec.Stream, []byte(k)); err != nil || found {
				if err == nil {
					err = fmt.Errorf("%w: %s/%s", repo.ErrExists, rec.Name, rr.Name)
				}
				return err
			}
		}
		if err := tx.Put(rec.Stream, []byte(nameKey), jsonOf(rr.ID)); err != nil {
			return err
		}
		stored := rr
		if rr.Visibility == Private {
			stored.Name = ""
		}
		if err := tx.Put(rec.Stream, []byte("repo/"+rr.ID), jsonOf(stored)); err != nil {
			return err
		}
		return init(tx)
	})
}

// --- maintenance ---

// Maint is an organization's maintenance key: a storage key of a service
// principal of its account, which the gateway holds to store repacked
// packs and delete replaced ones. Only its public half is recorded.
type Maint struct {
	Address   string `json:"address"`
	Principal string `json:"principal"`
	Since     int64  `json:"since"`
}

// GetMaint reads an organization's maintenance key; nil if it has none.
func GetMaint(ctx context.Context, m store.Streams, rec Record) (*Maint, error) {
	if rec.Pending() {
		return nil, nil
	}
	var mt Maint
	found, err := Read(ctx, m, rec.Stream, "maint", &mt)
	if err != nil || !found {
		return nil, err
	}
	return &mt, nil
}

// PutMaint records an organization's maintenance key, in tx.
func PutMaint(tx store.MultiTx, rec Record, mt Maint) error {
	return tx.Put(rec.Stream, []byte("maint"), jsonOf(mt))
}

// Orphan records a pack a refused push left in the organization's account,
// for maintenance to delete, in tx.
func Orphan(tx store.MultiTx, rec Record, id string, at int64) error {
	return tx.Put(rec.Stream, []byte("orphan/"+id), []byte(strconv.FormatInt(at, 10)))
}

// Orphans lists the recorded orphans and when each was recorded.
func Orphans(ctx context.Context, m store.Streams, rec Record) (map[string]int64, error) {
	if rec.Pending() {
		return nil, nil
	}
	kvs, err := m.Scan(ctx, rec.Stream, []byte("orphan/"))
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, kv := range kvs {
		at, _ := strconv.ParseInt(string(kv.Value), 10, 64)
		out[strings.TrimPrefix(string(kv.Key), "orphan/")] = at
	}
	return out, nil
}

// --- content keys ---

// Wrap is a content key of an epoch wrapped to one storage key.
type Wrap struct {
	Epoch   uint32
	Address string
	Wrapped []byte
}

const currentEpochKey = "crypt/current"

// ReadEpoch reads the organization's current epoch outside a transaction.
func ReadEpoch(ctx context.Context, m store.Streams, rec Record) (uint32, bool, error) {
	return parseEpoch(m.Read(ctx, rec.Stream, []byte(currentEpochKey)))
}

// CurrentEpoch reads the organization's current epoch in tx; found false
// before its first private repository.
func CurrentEpoch(ctx context.Context, tx store.MultiTx, rec Record) (uint32, bool, error) {
	return parseEpoch(tx.Get(ctx, rec.Stream, []byte(currentEpochKey)))
}

func parseEpoch(b []byte, found bool, err error) (uint32, bool, error) {
	if err != nil || !found {
		return 0, false, err
	}
	n, err := strconv.ParseUint(string(b), 10, 32)
	return uint32(n), err == nil, err
}

// SetEpoch makes epoch current, in tx.
func SetEpoch(tx store.MultiTx, rec Record, epoch uint32) error {
	return tx.Put(rec.Stream, []byte(currentEpochKey), []byte(strconv.FormatUint(uint64(epoch), 10)))
}

// PutWrap stores a wrapped content key, in tx.
func PutWrap(tx store.MultiTx, rec Record, w Wrap) error {
	return tx.Put(rec.Stream, []byte(fmt.Sprintf("crypt/%d/%s", w.Epoch, repo.Addr(w.Address))), w.Wrapped)
}

// KeyStatus is what one snapshot of an organization's content keys says
// about one key's address.
type KeyStatus struct {
	// Epoch is the current epoch; Found is false before the organization's
	// first private repository.
	Epoch uint32
	Found bool
	// Held is the epochs whose content key is wrapped to the address.
	Held map[uint32]bool
}

// Wrapped reports whether the current epoch's content key is wrapped to
// the address.
func (k KeyStatus) Wrapped() bool { return k.Found && k.Held[k.Epoch] }

// KeyState reads, from one snapshot, the organization's current epoch and
// the epochs whose content key is wrapped to addr. An epoch is made current
// in the same transaction that wraps its key to every key it is for, so a
// current epoch without addr's wrap in one snapshot is not a rotation
// under way: addr was never given that key (#96).
func KeyState(ctx context.Context, m store.Streams, rec Record, addr string) (KeyStatus, error) {
	st := KeyStatus{Held: map[uint32]bool{}}
	if rec.Pending() {
		return st, nil
	}
	kvs, err := m.Scan(ctx, rec.Stream, []byte("crypt/"))
	if err != nil {
		return KeyStatus{}, err
	}
	addr = repo.Addr(addr)
	for _, kv := range kvs {
		if string(kv.Key) == currentEpochKey {
			if st.Epoch, st.Found, err = parseEpoch(kv.Value, true, nil); err != nil {
				return KeyStatus{}, err
			}
			continue
		}
		e, a, ok := strings.Cut(strings.TrimPrefix(string(kv.Key), "crypt/"), "/")
		n, perr := strconv.ParseUint(e, 10, 32)
		if ok && perr == nil && repo.Addr(a) == addr {
			st.Held[uint32(n)] = true
		}
	}
	return st, nil
}

// NameEpochs are the epochs whose name HMACs index the organization's
// private repositories: a private name is indexed under its record's epoch,
// and a re-seal moves both in one commit.
func NameEpochs(ctx context.Context, m store.Streams, rec Record) (map[uint32]bool, error) {
	rrs, err := Repos(ctx, m, rec)
	if err != nil {
		return nil, err
	}
	out := map[uint32]bool{}
	for _, rr := range rrs {
		if rr.Visibility == Private {
			out[rr.Epoch] = true
		}
	}
	return out, nil
}

// Wraps lists every wrapped content key of the organization.
func Wraps(ctx context.Context, m store.Streams, rec Record) ([]Wrap, error) {
	if rec.Pending() {
		return nil, nil
	}
	kvs, err := m.Scan(ctx, rec.Stream, []byte("crypt/"))
	if err != nil {
		return nil, err
	}
	var out []Wrap
	for _, kv := range kvs {
		rest := strings.TrimPrefix(string(kv.Key), "crypt/")
		e, addr, ok := strings.Cut(rest, "/")
		n, err := strconv.ParseUint(e, 10, 32)
		if !ok || err != nil {
			continue
		}
		out = append(out, Wrap{Epoch: uint32(n), Address: addr, Wrapped: kv.Value})
	}
	return out, nil
}

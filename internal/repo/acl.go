package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/0gfoundation/0github/internal/store"
)

// Role is a caller's standing in a repository. Reads are public (0G reads
// are), so there is no read role.
type Role int

const (
	RoleNone Role = iota
	RoleWriter
	RoleAdmin
	RoleOwner
)

func (r Role) String() string {
	return [...]string{"none", "writer", "admin", "owner"}[r]
}

// ParseRole reads "none", "writer" or "admin" (the roles one can grant).
func ParseRole(s string) (Role, error) {
	switch s {
	case "none":
		return RoleNone, nil
	case "writer":
		return RoleWriter, nil
	case "admin":
		return RoleAdmin, nil
	}
	return 0, fmt.Errorf("role %q: want none, writer or admin", s)
}

// ACL is a repository's permissions, by user id (UserID), kept at r/<repo>/acl. The owner is an
// admin by being the owner; admins are writers by being admins.
type ACL struct {
	Owner   string   `json:"owner"`
	Admins  []string `json:"admins,omitempty"`
	Writers []string `json:"writers,omitempty"`
	// Protected refs: exact names, or prefixes ending in "*". Below admin, a
	// protected ref may only fast-forward: no rewrite, no delete.
	Protected []string `json:"protected,omitempty"`
	// NoIssues turns the repository's issues off: no new issues or
	// comments, and the tab is hidden. Existing ones are kept.
	NoIssues bool `json:"noIssues,omitempty"`
}

// Addr normalizes an address to its checksummed form; "" if malformed.
func Addr(a string) string {
	if !common.IsHexAddress(a) {
		return ""
	}
	return common.HexToAddress(a).Hex()
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// UserID normalizes a person's identity: a 0G user id (a UUID, lower
// case), or, where there is no 0G account service, a wallet address
// (checksummed); "" if it is neither.
func UserID(s string) string {
	if a := Addr(s); a != "" {
		return a
	}
	if s = strings.ToLower(s); uuidRE.MatchString(s) {
		return s
	}
	return ""
}

// Role is user's role.
func (a *ACL) Role(addr string) Role {
	addr = UserID(addr)
	switch {
	case a == nil || addr == "":
		return RoleNone
	case addr == a.Owner:
		return RoleOwner
	case slices.Contains(a.Admins, addr):
		return RoleAdmin
	case slices.Contains(a.Writers, addr):
		return RoleWriter
	}
	return RoleNone
}

// IsProtected reports whether ref is protected.
func (a *ACL) IsProtected(ref string) bool {
	if a == nil {
		return false
	}
	for _, p := range a.Protected {
		if p == ref || (strings.HasSuffix(p, "*") && strings.HasPrefix(ref, strings.TrimSuffix(p, "*"))) {
			return true
		}
	}
	return false
}

// Errors of the permission calls.
var (
	ErrForbidden = errors.New("permission denied")
	ErrExists    = errors.New("repository exists")
	ErrNoRepo    = errors.New("no such repository")
)

func (r *Repo) aclKey() []byte { return []byte(r.prefix() + "acl") }
func nsKey(ns string) []byte   { return []byte("ns/" + ns) }
func namespaceOf(name string) string {
	ns, _, _ := strings.Cut(name, "/")
	return ns
}

func (r *Repo) readACL(ctx context.Context, tx store.Tx) (*ACL, error) {
	v, found, err := r.get(ctx, tx, r.aclKey())
	if err != nil || !found {
		return nil, err
	}
	var a ACL
	if err := json.Unmarshal(v, &a); err != nil {
		return nil, fmt.Errorf("repo: %s: %w", r.aclKey(), err)
	}
	return &a, nil
}

// Create makes the repository with caller as its owner. Its namespace (the
// name's first segment) must be caller's, and is claimed for caller if no
// one holds it.
func (r *Repo) Create(ctx context.Context, caller string) error {
	caller = Addr(caller)
	if caller == "" || !strings.Contains(r.Name, "/") {
		return fmt.Errorf("repo: create %q: want <namespace>/<name> and a caller", r.Name)
	}
	return r.KV.Update(ctx, func(tx store.Tx) error {
		v, found, err := tx.Get(ctx, nsKey(namespaceOf(r.Name)))
		if err != nil {
			return err
		}
		if found && Addr(string(v)) != caller {
			return fmt.Errorf("%w: namespace %s belongs to %s", ErrForbidden, namespaceOf(r.Name), v)
		}
		if !found {
			if err := tx.Put(nsKey(namespaceOf(r.Name)), []byte(caller)); err != nil {
				return err
			}
		}
		if acl, err := r.readACL(ctx, tx); err != nil || acl != nil {
			if err == nil {
				err = ErrExists
			}
			return err
		}
		v, _ = json.Marshal(ACL{Owner: caller})
		return r.put(tx, r.aclKey(), v)
	})
}

// SetRole gives addr the role (RoleNone removes it). The owner grants and
// revokes admins; admins grant and revoke writers. The owner's own role
// cannot change here.
func (r *Repo) SetRole(ctx context.Context, caller, addr string, role Role) error {
	return r.editACL(ctx, caller, func(acl *ACL, by Role) error { return SetRoleIn(acl, by, addr, role) })
}

// SetRoleIn applies SetRole's rules to acl, by being the caller's role.
func SetRoleIn(acl *ACL, by Role, addr string, role Role) error {
	addr = UserID(addr)
	if addr == "" || role > RoleAdmin {
		return fmt.Errorf("repo: bad user or role")
	}
	cur := acl.Role(addr)
	if cur == RoleOwner {
		return fmt.Errorf("%w: the owner's role does not change", ErrForbidden)
	}
	if (cur == RoleAdmin || role == RoleAdmin) && by != RoleOwner {
		return fmt.Errorf("%w: only the owner grants or revokes admins", ErrForbidden)
	}
	acl.Admins = slices.DeleteFunc(acl.Admins, func(s string) bool { return s == addr })
	acl.Writers = slices.DeleteFunc(acl.Writers, func(s string) bool { return s == addr })
	switch role {
	case RoleAdmin:
		acl.Admins = append(acl.Admins, addr)
	case RoleWriter:
		acl.Writers = append(acl.Writers, addr)
	}
	return nil
}

// Protect protects (or unprotects) a ref pattern; admins only.
func (r *Repo) Protect(ctx context.Context, caller, pattern string, on bool) error {
	return r.editACL(ctx, caller, func(acl *ACL, _ Role) error { return ProtectIn(acl, pattern, on) })
}

// ProtectIn applies Protect to acl.
func ProtectIn(acl *ACL, pattern string, on bool) error {
	if !strings.HasPrefix(pattern, "refs/") {
		return fmt.Errorf("repo: protect %q: want a full ref name or prefix*", pattern)
	}
	acl.Protected = slices.DeleteFunc(acl.Protected, func(s string) bool { return s == pattern })
	if on {
		acl.Protected = append(acl.Protected, pattern)
	}
	return nil
}

// WriteACL writes acl in tx.
func (r *Repo) WriteACL(tx store.Tx, acl *ACL) error {
	v, _ := json.Marshal(acl)
	return r.put(tx, r.aclKey(), v)
}

func (r *Repo) editACL(ctx context.Context, caller string, fn func(*ACL, Role) error) error {
	return r.KV.Update(ctx, func(tx store.Tx) error {
		acl, err := r.readACL(ctx, tx)
		if err != nil {
			return err
		}
		if acl == nil {
			return ErrNoRepo
		}
		by := acl.Role(caller)
		if by < RoleAdmin {
			return fmt.Errorf("%w: %s is %s, not an admin", ErrForbidden, UserID(caller), by)
		}
		if err := fn(acl, by); err != nil {
			return err
		}
		v, _ := json.Marshal(acl)
		return r.put(tx, r.aclKey(), v)
	})
}

// Init writes a new repository's ACL in tx, the transaction that also
// records it in its organization: ErrExists if it has one.
func (r *Repo) Init(ctx context.Context, tx store.Tx, acl ACL) error {
	cur, err := r.readACL(ctx, tx)
	if err != nil {
		return err
	}
	if cur != nil {
		return ErrExists
	}
	acl.Owner = UserID(acl.Owner)
	v, _ := json.Marshal(acl)
	return r.put(tx, r.aclKey(), v)
}

// ReadACL reads the ACL in tx; nil if none.
func (r *Repo) ReadACL(ctx context.Context, tx store.Tx) (*ACL, error) { return r.readACL(ctx, tx) }

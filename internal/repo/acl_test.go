package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

func addrs(n int) []string {
	var out []string
	for range n {
		k, _ := crypto.GenerateKey()
		out = append(out, crypto.PubkeyToAddress(k.PublicKey).Hex())
	}
	return out
}

func TestACLRules(t *testing.T) {
	ctx := context.Background()
	s, _ := local.Open(t.TempDir())
	who := addrs(4)
	owner, admin, writer, stranger := who[0], who[1], who[2], who[3]
	r := &Repo{Name: "acme/app", KV: s.Default(), Blobs: s}

	if err := r.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(ctx, owner); !errors.Is(err, ErrExists) {
		t.Fatalf("create twice: %v", err)
	}
	// The namespace is the owner's now.
	if err := (&Repo{Name: "acme/other", KV: s.Default()}).Create(ctx, stranger); !errors.Is(err, ErrForbidden) {
		t.Fatalf("create in another's namespace: %v", err)
	}
	if err := (&Repo{Name: "single", KV: s.Default()}).Create(ctx, owner); err == nil {
		t.Fatal("created a repository outside a namespace")
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	denied := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("want permission denied, got %v", err)
		}
	}
	denied(r.SetRole(ctx, stranger, stranger, RoleWriter))
	must(r.SetRole(ctx, owner, admin, RoleAdmin))
	must(r.SetRole(ctx, admin, writer, RoleWriter))    // admins grant writers
	denied(r.SetRole(ctx, admin, stranger, RoleAdmin)) // but not admins
	denied(r.SetRole(ctx, writer, stranger, RoleWriter))
	denied(r.SetRole(ctx, owner, owner, RoleNone))
	must(r.Protect(ctx, admin, "refs/heads/main", true))
	denied(r.Protect(ctx, writer, "refs/heads/dev", true))

	st, _ := r.Load(ctx)
	acl := st.ACL
	for addr, want := range map[string]Role{owner: RoleOwner, admin: RoleAdmin, writer: RoleWriter, stranger: RoleNone} {
		if got := acl.Role(addr); got != want {
			t.Errorf("role of %s = %v, want %v", addr, got, want)
		}
	}
	if !acl.IsProtected("refs/heads/main") || acl.IsProtected("refs/heads/dev") {
		t.Errorf("protected: %v", acl.Protected)
	}

	must(r.Protect(ctx, owner, "refs/tags/*", true))
	st, _ = r.Load(ctx)
	if !st.ACL.IsProtected("refs/tags/v1") {
		t.Error("prefix pattern not applied")
	}
	must(r.SetRole(ctx, owner, admin, RoleNone))
	st, _ = r.Load(ctx)
	if st.ACL.Role(admin) != RoleNone {
		t.Error("revoked admin keeps a role")
	}
}

func TestPushCheckedSeesRevocation(t *testing.T) {
	ctx := context.Background()
	s, _ := local.Open(t.TempDir())
	who := addrs(2)
	r := &Repo{Name: "acme/app", KV: s.Default(), Blobs: s}
	r.Create(ctx, who[0])
	r.SetRole(ctx, who[0], who[1], RoleWriter)
	check := func(_ context.Context, _ store.Tx, acl *ACL, u RefUpdate) string {
		if acl.Role(who[1]) < RoleWriter {
			return "permission denied"
		}
		return ""
	}
	res, _ := r.PushChecked(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", New: a}}, check)
	if res[0].Err != "" {
		t.Fatalf("writer push: %v", res)
	}
	r.SetRole(ctx, who[0], who[1], RoleNone)
	res, _ = r.PushChecked(ctx, 0, nil, []RefUpdate{{Name: "refs/heads/main", Old: a, New: b}}, check)
	if res[0].Err != "permission denied" {
		t.Fatalf("revoked writer push: %v", res)
	}
}

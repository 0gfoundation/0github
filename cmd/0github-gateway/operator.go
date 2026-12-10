package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/register"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
)

const operatorUsage = `usage: 0github-gateway operator -email <address> [-code <code>] [-org <name>] [-service <name>] -kv-key <path> -gateway-key <path>

Sets up the site operator's own 0G org account, apart from anyone's personal
account: it owns the registry stream and pays for registry writes. Run it
twice: with -email alone it mails a code; with -email and -code it signs in,
makes the org account (you are its owner; a second run finds it), and
registers the two operator keys in it, creating each key file (mode 600) if
it does not exist, under a service principal of the account (-service,
default "gateway"; made if missing), so the site does not depend on your
own membership; -service "" uses your own principal instead:

  -kv-key       the zg_kv instance's key (storage_key_file in kv.toml)
  -gateway-key  the gateway's key (GIT_0G_KEY_FILE)

It prints the account and the principal to give the gateway as -principal.
Top up the account (the web UI's Account & billing lists it) before starting.`

// runOperator is the operator subcommand.
func runOperator(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, operatorUsage) }
	email := fs.String("email", "", "your 0G sign-in email; you become the org account's owner")
	code := fs.String("code", "", "the code mailed by the first run")
	org := fs.String("org", "0github-operator", "the org account's name")
	service := fs.String("service", "gateway", "the service principal the keys act as (made if missing); \"\": your own principal")
	kvKey := fs.String("kv-key", "", "the zg_kv instance's key file")
	gwKey := fs.String("gateway-key", "", "the gateway's key file")
	accountService := fs.String("account-service", "", "0G's account service (default: GIT_0G_ACCOUNT_SERVICE, or the testnet's)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *email == "" || *kvKey == "" || *gwKey == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	svc := config.AccountService(&gitx.Git{Stderr: stderr}, *accountService)
	if svc == "" {
		fmt.Fprintln(stderr, "0github-gateway: operator: no account service")
		return 2
	}
	c := &account.Client{Base: svc}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if *code == "" {
		if err := c.EmailStart(ctx, *email); err != nil {
			fmt.Fprintf(stderr, "0github-gateway: operator: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "A code is on its way to %s: run this again with -code <code>.\n", *email)
		return 0
	}
	if err := setUpOperator(ctx, c, *email, *code, *org, *service, *kvKey, *gwKey, stdout); err != nil {
		fmt.Fprintf(stderr, "0github-gateway: operator: %v\n", err)
		return 1
	}
	return 0
}

func setUpOperator(ctx context.Context, c *account.Client, email, code, name, service, kvKey, gwKey string, out io.Writer) error {
	in, err := c.EmailVerify(ctx, email, code)
	if err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	a, err := operatorAccount(ctx, c, in.Session, email, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "0G org account %q: %s (you are its %s)\n", a.Name, a.ID, a.Role)
	principal := a.PrincipalID
	if service != "" {
		if principal, err = servicePrincipal(ctx, c, in.Session, a.ID, service); err != nil {
			return fmt.Errorf("service principal %q: %w", service, err)
		}
		fmt.Fprintf(out, "service principal %q: %s\n", service, principal)
	}
	for _, k := range []struct{ path, what string }{{kvKey, "zg_kv key"}, {gwKey, "gateway key"}} {
		addr, err := registerOperatorKey(ctx, c, in.Session, a.ID, principal, k.path, "0github "+k.what)
		if err != nil {
			return fmt.Errorf("%s %s: %w", k.what, k.path, err)
		}
		fmt.Fprintf(out, "%s %s: %s, registered\n", k.what, k.path, addr)
	}
	fmt.Fprintf(out, "principal %s: give it to the gateway as -principal\n", principal)
	fmt.Fprintln(out, "Top up the account before starting the gateway: it pays for the registry.")
	return nil
}

// operatorAccount is the org account named name that the session's user
// owns, made if there is none.
func operatorAccount(ctx context.Context, c *account.Client, session, email, name string) (*account.Account, error) {
	accts, err := c.Accounts(ctx, session)
	if err != nil {
		return nil, err
	}
	for _, a := range accts {
		if a.Kind == "org" && a.Name == name {
			if a.Role != "owner" || a.Status != "active" {
				return nil, fmt.Errorf("you are %s of the %s 0G account %q: the operator's must be active and yours", a.Role, a.Status, name)
			}
			return &a, nil
		}
	}
	idem := sha256.Sum256([]byte("0github operator\n" + strings.ToLower(email) + "\n" + name))
	return c.CreateOrg(ctx, session, name, hex.EncodeToString(idem[:16]))
}

// registerOperatorKey registers the key at path in the account, under the
// session user's principal there, making the key first if the file does
// not exist. A key already registered is left as it is.
func registerOperatorKey(ctx context.Context, c *account.Client, session, accountID, principal, path, name string) (string, error) {
	var k *ecdsa.PrivateKey
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if k, err = crypto.GenerateKey(); err != nil {
			return "", err
		}
		if err := register.WriteKeyFile(path, k); err != nil {
			return "", err
		}
	} else if k, err = config.LoadKey(path); err != nil {
		return "", err
	}
	addr := crypto.PubkeyToAddress(k.PublicKey).Hex()
	nonce, err := c.KeyNonce(ctx, session)
	if err != nil {
		return "", err
	}
	sig, err := repo.SignText(k, account.KeyMessage(accountID, principal, nonce))
	if err != nil {
		return "", err
	}
	_, err = c.RegisterKey(ctx, session, accountID, account.NewKey{Principal: principal, Name: name,
		Products: []string{"storage"}, Address: addr, Nonce: nonce, Signature: sig})
	if account.Code(err) == "key_taken" {
		return addr + " (already registered: check it is this account's)", nil
	}
	return addr, err
}

// servicePrincipal is the account's service principal named name, made if
// there is none.
func servicePrincipal(ctx context.Context, c *account.Client, session, accountID, name string) (string, error) {
	svcs, err := c.Services(ctx, session, accountID)
	if err != nil {
		return "", err
	}
	for _, sv := range svcs {
		if sv.Name == name {
			return sv.ID, nil
		}
	}
	idem := sha256.Sum256([]byte("0github operator service\n" + accountID + "\n" + name))
	sv, err := c.CreateService(ctx, session, accountID, name, hex.EncodeToString(idem[:16]))
	if err != nil {
		return "", err
	}
	return sv.ID, nil
}

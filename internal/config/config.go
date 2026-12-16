// Package config opens the backend git-remote-0g and 0git share, from the
// environment or, failing that, git config:
//
//	GIT_0G_STREAM    [zerog.stream]    KV stream id, 32 hex digits (direct mode)
//	GIT_0G_KEY_FILE  [zerog.keyFile]   storage key (hex): its account owns and
//	                                   pays for uploads; it signs requests
//	GIT_0G_KV        [zerog.kv]        zg_kv address (default 127.0.0.1:7600)
//	GIT_0G_RELAYER   [zerog.relayer]   relayer URL (default: the testnet's)
//	GIT_0G_CHAIN_ID  [zerog.chainId]   signing chain id (default 16602)
//	GIT_0G_PAYOUTS   [zerog.payouts]   StoragePayouts address, the signing domain (default: the testnet's)
//
//	GIT_0G_GATEWAY   [zerog.gateway]   a gateway URL: talk to it, not to 0G
//	GIT_0G_WALLET_KEY_FILE [zerog.walletKeyFile]  your wallet key (hex), for
//	                                   0git's organization commands
//
// Through a gateway, the storage key is per organization, since a storage
// key belongs to one 0G account: zerog.<org>.keyFile, else zerog.keyFile
// (GIT_0G_KEY_FILE overrides both).
//
// GIT_0G_LOCAL_DIR=<dir> swaps 0G for a local directory store, for tests.
package config

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/register"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
	"github.com/0gfoundation/0github/internal/store/zerog"
)

// Backend is an opened store and the caller's identity.
type Backend struct {
	// KV is the configured stream (GIT_0G_STREAM), for direct mode; nil
	// when none is configured.
	KV      store.KV
	Streams store.Streams
	Blobs   store.Blobs
	Ledger  store.Ledger
	Admin   store.Admin // as the caller's key
	Key     *ecdsa.PrivateKey
	Signer  *repo.Signer // nil without a key
	close   func() error
}

// Close releases the backend's connections.
func (b *Backend) Close() error {
	if b.close != nil {
		return b.close()
	}
	return nil
}

// Repo is the named repository on this backend.
func (b *Backend) Repo(name string) *repo.Repo {
	return &repo.Repo{Name: name, KV: b.KV, Blobs: b.Blobs, Signer: b.Signer}
}

// ParseURL reads a repository name from 0g://<name>.
func ParseURL(url string) (string, error) {
	name, ok := strings.CutPrefix(url, "0g://")
	name = strings.TrimSuffix(strings.Trim(name, "/"), ".git")
	if !ok || !repo.ValidSyntax(name) {
		return "", fmt.Errorf("bad URL %q: want 0g://<name>[/<name>...]", url)
	}
	return name, nil
}

// DirectName checks that name, from ParseURL, may name a repository in
// direct mode (its own keys in a KV stream); a gateway checks its own.
func DirectName(name string) error {
	if !repo.ValidName(name) {
		return fmt.Errorf("repository %q: in direct mode no segment of a name may be HEAD, ref, pack, retired, gen, pushes or acl", name)
	}
	return nil
}

// Setting reads a setting from the environment, else from git config.
func Setting(g *gitx.Git, env, key string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return g.Config(key)
}

// Gateway is the configured gateway URL, "" for none.
func Gateway(g *gitx.Git) string { return Setting(g, "GIT_0G_GATEWAY", "zerog.gateway") }

// StorageKey is the caller's storage key of an organization's account (nil
// for none): zerog.<org>.keyFile, else zerog.keyFile.
func StorageKey(g *gitx.Git, orgName string) (*ecdsa.PrivateKey, error) {
	path := os.Getenv("GIT_0G_KEY_FILE")
	if path == "" && orgName != "" {
		path = g.Config("zerog." + orgName + ".keyFile")
	}
	if path == "" {
		path = g.Config("zerog.keyFile")
	}
	return LoadKey(path)
}

// WalletKey is the caller's wallet key, their 0github identity (nil for
// none).
func WalletKey(g *gitx.Git) (*ecdsa.PrivateKey, error) {
	return LoadKey(Setting(g, "GIT_0G_WALLET_KEY_FILE", "zerog.walletKeyFile"))
}

// Open opens the configured backend; g reads git config.
func Open(g *gitx.Git) (*Backend, error) {
	key, err := LoadKey(Setting(g, "GIT_0G_KEY_FILE", "zerog.keyFile"))
	if err != nil {
		return nil, err
	}
	return OpenKey(g, key)
}

// OpenKey opens the configured backend as key (nil: reads only).
func OpenKey(g *gitx.Git, key *ecdsa.PrivateKey) (*Backend, error) {
	setting := func(env, key string) string { return Setting(g, env, key) }
	b := &Backend{Key: key}
	if key != nil {
		b.Signer = repo.NewSigner(key)
	}
	var stream *store.StreamID
	if v := setting("GIT_0G_STREAM", "zerog.stream"); v != "" {
		id, err := store.ParseStreamID(v)
		if err != nil {
			return nil, err
		}
		stream = &id
	}

	if dir := os.Getenv("GIT_0G_LOCAL_DIR"); dir != "" {
		s, err := local.Open(dir)
		if err != nil {
			return nil, err
		}
		s = s.As(key)
		b.Streams, b.Blobs, b.Ledger, b.Admin = s, s, s, s
		b.KV = s.Default()
		if stream != nil {
			b.KV = store.On(s, *stream)
		}
		return b, nil
	}

	chainID := uint64(zerog.TestnetChainID)
	if v := setting("GIT_0G_CHAIN_ID", "zerog.chainId"); v != "" {
		var err error
		if chainID, err = strconv.ParseUint(v, 10, 64); err != nil {
			return nil, fmt.Errorf("chain id %q: %w", v, err)
		}
	}
	s, err := zerog.Open(zerog.Config{
		Relayer: or(setting("GIT_0G_RELAYER", "zerog.relayer"), zerog.TestnetRelayer),
		ChainID: chainID,
		Payouts: or(setting("GIT_0G_PAYOUTS", "zerog.payouts"), zerog.TestnetPayouts),
		Key:     key,
		KV:      or(setting("GIT_0G_KV", "zerog.kv"), zerog.DefaultKV),
	})
	if err != nil {
		return nil, err
	}
	b.Streams, b.Blobs, b.Ledger, b.Admin, b.close = s, s, s, s, s.Close
	if stream != nil {
		b.KV = store.On(s, *stream)
	}
	return b, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// DefaultAccountService is the testnet's 0G account service.
const DefaultAccountService = "https://galileo-account-server.0g.ai"

// AccountService is the 0G account service a gateway signs people in
// through: flag, else GIT_0G_ACCOUNT_SERVICE, else the testnet's, but none
// with the local backend unless named; "" when "off".
func AccountService(g *gitx.Git, flag string) string {
	v := or(flag, Setting(g, "GIT_0G_ACCOUNT_SERVICE", "zerog.accountService"))
	if v == "" && os.Getenv("GIT_0G_LOCAL_DIR") == "" {
		v = DefaultAccountService
	}
	if v == "off" {
		return ""
	}
	return strings.TrimSuffix(v, "/")
}

// Registrar registers a storage key for a principal of an account with a
// management key: at 0G's account service (GIT_0G_ACCOUNT_SERVICE, default
// the testnet's), or in the local store's stand-in for it.
func Registrar(g *gitx.Git) func(ctx context.Context, mgmtKey, account, principal string, key *ecdsa.PrivateKey) error {
	if dir := os.Getenv("GIT_0G_LOCAL_DIR"); dir != "" {
		return func(_ context.Context, mgmtKey, account, principal string, key *ecdsa.PrivateKey) error {
			if mgmtKey == "" {
				return fmt.Errorf("no management key")
			}
			s, err := local.Open(dir)
			if err != nil {
				return err
			}
			return s.RegisterKey(crypto.PubkeyToAddress(key.PublicKey).Hex(), account, principal)
		}
	}
	service := or(Setting(g, "GIT_0G_ACCOUNT_SERVICE", "zerog.accountService"), DefaultAccountService)
	return func(ctx context.Context, mgmtKey, account, principal string, key *ecdsa.PrivateKey) error {
		_, err := register.Key(ctx, register.Config{AccountService: service, Account: account, Principal: principal, Name: "0github maintenance"},
			register.SignIn{MgmtKey: mgmtKey}, key)
		return err
	}
}

// LoadKey reads a hex private key file; "" means no key (read-only).
func LoadKey(path string) (*ecdsa.PrivateKey, error) {
	if path == "" {
		return nil, nil
	}
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = home + path[1:]
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has mode %v: chmod 600 it", path, st.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return nil, err
	}
	k, err := crypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(string(b)), "0x"))
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	return k, nil
}

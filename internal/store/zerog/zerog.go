// Package zerog implements the store interfaces on 0G Storage v2: packs are
// files uploaded through the relayer, owned and paid for by the uploading
// key's account; the KV is a zg_kv instance's streams; and the Ledger asks
// the layout service and the relayer.
package zerog

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/relayclient"
	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/transfer"
	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-common/datahash"
	kvv1 "github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-common/proto/gen/kvv1"
	layoutv1 "github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-common/proto/gen/layoutv1"
	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-common/relayauth"
	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-common/relaywire"
	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-kv/sdk"

	"github.com/0gfoundation/0github/internal/store"
)

// Testnet defaults (0g-storage-client/README.md, "Testnet").
const (
	TestnetRelayer       = "https://galileo-storage-v2-relayer.0g.ai"
	TestnetChainID       = 16602
	TestnetPayouts       = "0xcc1C3838D7E0DD987780fff7f28EAC7c70C5489b"
	TestnetLayout        = "galileo-storage-v2-layout.0g.ai:443"
	TestnetLayoutService = "0x829827341a449f9B23356fC5627747C756C20616"
	DefaultKV            = "127.0.0.1:7600"
)

// Config names the deployment and the caller.
type Config struct {
	Relayer string
	ChainID uint64
	// Payouts is the StoragePayouts contract, the domain requests are
	// signed for.
	Payouts string
	// Layout is the layout service's host:port, and LayoutService its
	// on-chain identity, which the TLS dial verifies.
	Layout        string
	LayoutService string
	// Key is the caller's storage key: its account owns and pays for what it
	// uploads. Nil allows reads only.
	Key *ecdsa.PrivateKey
	// KV is a zg_kv instance's gRPC address, "" for none. Its own key, not
	// Key, commits; its principal must be a writer of the streams written.
	KV string
}

// Store is a connected 0G backend.
type Store struct {
	cfg    Config
	domain relayauth.Domain
	relay  *relayclient.Client
	conn   *grpc.ClientConn // the zg_kv instance; nil without one
	kv     *sdk.Client
	web    *http.Client

	mu        sync.Mutex
	layout    *grpc.ClientConn // anonymous, for reads
	chunkSize int64
}

var (
	_ store.Blobs     = (*Store)(nil)
	_ store.Publisher = (*Store)(nil)
	_ store.Streams   = (*Store)(nil)
	_ store.Ledger    = (*Store)(nil)
	_ store.Admin     = (*Store)(nil)
)

// Open connects to the relayer and, if configured, the KV instance. Dials
// are lazy: nothing is contacted until the first call.
func Open(c Config) (*Store, error) {
	if !common.IsHexAddress(c.Payouts) {
		return nil, fmt.Errorf("zerog: StoragePayouts %q is not an address", c.Payouts)
	}
	if c.Layout == "" {
		c.Layout = TestnetLayout
	}
	if c.LayoutService == "" {
		c.LayoutService = TestnetLayoutService
	}
	domain := relayauth.Domain{ChainID: c.ChainID, VerifyingContract: common.HexToAddress(c.Payouts)}
	relay, err := relayclient.New(c.Relayer, c.Key, domain, relayclient.Options{})
	if err != nil {
		return nil, err
	}
	s := &Store{cfg: c, domain: domain, relay: relay, web: &http.Client{Timeout: time.Minute}}
	if c.KV != "" {
		if s.conn, err = grpc.NewClient(c.KV, grpc.WithTransportCredentials(insecure.NewCredentials())); err != nil {
			return nil, fmt.Errorf("zerog: kv instance %s: %w", c.KV, err)
		}
		if s.kv, err = sdk.New(s.conn); err != nil {
			return nil, fmt.Errorf("zerog: kv instance %s: %w", c.KV, err)
		}
	}
	return s, nil
}

// Close releases the connections.
func (s *Store) Close() error {
	var err error
	if s.conn != nil {
		err = s.conn.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.layout != nil {
		s.layout.Close()
	}
	return err
}

// ParseStream reads a stream id: 32 hex digits, 0x optional.
func ParseStream(v string) ([16]byte, error) {
	id, err := store.ParseStreamID(v)
	return id, err
}

func dataHash(id string) ([]byte, error) {
	h, err := hex.DecodeString(strings.TrimPrefix(id, "0x"))
	if err != nil || len(h) != datahash.Size {
		return nil, fmt.Errorf("zerog: bad data hash %q", id)
	}
	return h, nil
}

// --- blobs ---

// Put uploads the file through the relayer, and publishes it; its id is the
// data hash. Since 0G Storage v0.4.0 a file is private to the account that
// stores it: published, the gateway (whose key is another account's) and
// readers without a key can download it, billed to the storing account.
// Every blob 0github stores is a pack, sealed when its repository is
// private, so publishing one shows its bytes to no one who could not read
// them from the storage providers already.
func (s *Store) Put(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	_, m, err := s.relay.UploadFile(ctx, f, st.Size())
	if err != nil {
		return "", fmt.Errorf("zerog: upload %s: %w", path, err)
	}
	id := strings.TrimPrefix(m.DataHash, "0x")
	// Not deleted when publishing fails: the same content may be another
	// upload's of the account. Storing it again publishes it.
	if err := s.Publish(ctx, id); err != nil {
		return "", err
	}
	return id, nil
}

// Publish makes the caller's account's file with this data hash readable by
// anyone, billed to the account. Publishing a public file again is a no-op.
func (s *Store) Publish(ctx context.Context, id string) error {
	h, err := dataHash(id)
	if err != nil {
		return err
	}
	if _, err := s.relay.SetPublic(ctx, h, true); err != nil {
		if errors.Is(err, transfer.ErrNoSuchFile) {
			return fmt.Errorf("%w: %s", store.ErrNotFound, id)
		}
		return fmt.Errorf("zerog: publish %s: %w", id, err)
	}
	return nil
}

// ID is the file's data hash, at the layout's chunk size.
func (s *Store) ID(ctx context.Context, path string) (string, error) {
	s.mu.Lock()
	cs := s.chunkSize
	s.mu.Unlock()
	if cs == 0 {
		var err error
		if cs, _, err = s.relay.Limits(ctx); err != nil {
			return "", fmt.Errorf("zerog: chunk size: %w", err)
		}
		s.mu.Lock()
		s.chunkSize = cs
		s.mu.Unlock()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	r, err := datahash.Compute(f, st.Size(), cs)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(r.DataHash[:]), nil
}

// Get downloads the file with this data hash, a hot download through the
// relayer, which checks the bytes against it. The key reads its own
// account's files and published ones; without a key, published ones only.
// A file it may not read is ErrNotFound, as 0G answers.
func (s *Store) Get(ctx context.Context, id string, w io.Writer) error {
	h, err := dataHash(id)
	if err != nil {
		return err
	}
	f, err := s.relay.Hot().Open(ctx, h)
	if err == nil {
		err = f.ReadRange(ctx, 0, f.Size(), w)
	}
	if errors.Is(err, transfer.ErrNoSuchFile) {
		return fmt.Errorf("%w: %s (not stored, or private to another 0G account: an account member publishes it with 0git repo publish)", store.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("zerog: download %s: %w", id, err)
	}
	return nil
}

// Delete deletes the caller's account's file with this data hash: any key of
// the account may. Another account's file is ErrNotFound.
func (s *Store) Delete(ctx context.Context, id string) error {
	h, err := dataHash(id)
	if err != nil {
		return err
	}
	_, err = s.relay.Delete(ctx, h)
	if errors.Is(err, transfer.ErrNoSuchFile) {
		return fmt.Errorf("%w: %s", store.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("zerog: delete %s: %w", id, err)
	}
	return nil
}

// --- the KV ---

func (s *Store) needKV() error {
	if s.kv == nil {
		return errors.New("zerog: no KV instance configured")
	}
	return nil
}

// Read reads one key at the layout's latest commit.
func (s *Store) Read(ctx context.Context, id store.StreamID, key []byte) ([]byte, bool, error) {
	if err := s.needKV(); err != nil {
		return nil, false, err
	}
	v, err := s.kv.Get(ctx, id, key, sdk.Fresh())
	if err != nil {
		return nil, false, err
	}
	return v.Value, v.Found, nil
}

// Scan reads the prefix at the layout's latest commit.
func (s *Store) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	if err := s.needKV(); err != nil {
		return nil, err
	}
	it := s.kv.Scan(ctx, id, sdk.ScanOptions{Prefix: prefix, Fresh: true})
	var out []store.KeyValue
	for it.Next() {
		e := it.Entry()
		v := e.Value
		if !e.Inline {
			var err error
			if v, err = it.Value(); err != nil {
				return nil, err
			}
		}
		out = append(out, store.KeyValue{Key: append([]byte{}, e.Key...), Value: v})
	}
	return out, it.Err()
}

// Update runs fn under sdk.RunTxn, which re-runs it on a conflict. An
// unknown outcome is resolved once, never re-run.
func (s *Store) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	if err := s.needKV(); err != nil {
		return err
	}
	_, err := s.kv.RunTxn(ctx, func(t *sdk.Txn) error { return fn(&tx{t: t}) })
	var unknown *sdk.UnknownOutcomeError
	if errors.As(err, &unknown) {
		_, err = unknown.Resolve(ctx)
	}
	return err
}

type tx struct{ t *sdk.Txn }

func (t *tx) Get(ctx context.Context, id store.StreamID, key []byte) ([]byte, bool, error) {
	v, err := t.t.Get(ctx, id, key)
	if err != nil {
		return nil, false, err
	}
	return v.Value, v.Found, nil
}
func (t *tx) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	it := t.t.Scan(ctx, id, sdk.ScanOptions{Prefix: prefix})
	var out []store.KeyValue
	for it.Next() {
		e := it.Entry()
		v := e.Value
		if !e.Inline {
			var err error
			if v, err = it.Value(); err != nil {
				return nil, err
			}
		}
		out = append(out, store.KeyValue{Key: append([]byte{}, e.Key...), Value: v})
	}
	return out, it.Err()
}

func (t *tx) Put(id store.StreamID, key, value []byte) error { return t.t.Put(id, key, value) }
func (t *tx) Delete(id store.StreamID, key []byte) error     { return t.t.Delete(id, key) }

// --- the ledger ---

// dialLayout is a connection to the layout service: as the caller's key
// when user is set, else anonymous (reads only), cached.
func (s *Store) dialLayout(user bool) (*grpc.ClientConn, error) {
	opts := transfer.Options{LayoutServiceAddress: s.cfg.LayoutService}
	if !user {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.layout != nil {
			return s.layout, nil
		}
		conn, err := transfer.DialLayout(s.cfg.Layout, opts)
		if err == nil {
			s.layout = conn
		}
		return conn, err
	}
	if s.cfg.Key == nil {
		return nil, errors.New("zerog: a storage key is needed")
	}
	opts.UserKey = hex.EncodeToString(crypto.FromECDSA(s.cfg.Key))
	return transfer.DialLayout(s.cfg.Layout, opts)
}

func streamInfo(in *kvv1.StreamInfo) *store.StreamInfo {
	var id store.StreamID
	copy(id[:], in.GetStream())
	return &store.StreamInfo{ID: id, Owner: in.GetOwnerAccount(), Creator: in.GetCreatorPrincipal(),
		Admins: in.GetAdmins(), Writers: in.GetWriters()}
}

// Stream asks the layout for a stream's owner and members.
func (s *Store) Stream(ctx context.Context, id store.StreamID) (*store.StreamInfo, error) {
	conn, err := s.dialLayout(false)
	if err != nil {
		return nil, err
	}
	in, err := kvv1.NewKVServiceClient(conn).GetStream(ctx, &kvv1.GetStreamRequest{Stream: id[:]})
	if status.Code(err) == codes.NotFound {
		return nil, fmt.Errorf("%w: stream %s", store.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("zerog: stream %s: %w", id, err)
	}
	return streamInfo(in), nil
}

// Uploaders asks the layout for the available files with this data hash,
// and the key that uploaded each.
func (s *Store) Uploaders(ctx context.Context, id string) ([]string, error) {
	h, err := dataHash(id)
	if err != nil {
		return nil, err
	}
	conn, err := s.dialLayout(false)
	if err != nil {
		return nil, err
	}
	lc := layoutv1.NewLayoutServiceClient(conn)
	byHash, err := lc.GetFileByHash(ctx, &layoutv1.GetFileByHashRequest{DataHash: h})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("zerog: file %s: %w", id, err)
	}
	var out []string
	for _, c := range byHash.GetCopies() {
		f, err := lc.GetFile(ctx, &layoutv1.GetFileRequest{FileId: c.GetFileId()})
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("zerog: file %d: %w", c.GetFileId(), err)
		}
		if common.IsHexAddress(f.GetUser()) {
			out = append(out, common.HexToAddress(f.GetUser()).Hex())
		}
	}
	return out, nil
}

// Standing replays a key's standing proof at the relayer.
func (s *Store) Standing(ctx context.Context, p store.StandingProof) (store.KeyInfo, error) {
	sig, err := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
	if err != nil {
		return store.KeyInfo{}, errors.New("zerog: malformed standing proof")
	}
	addr, err := relayauth.Recover(s.domain, relayauth.Statement{Kind: relayauth.Standing, SignedAt: p.SignedAt}, sig)
	if err != nil {
		return store.KeyInfo{}, fmt.Errorf("zerog: standing proof: %w", err)
	}
	u, err := url.JoinPath(s.cfg.Relayer, "v1/standing")
	if err != nil {
		return store.KeyInfo{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return store.KeyInfo{}, err
	}
	req.Header.Set("X-0G-Signature", p.Signature)
	req.Header.Set("X-0G-Signed-At", strconv.FormatUint(p.SignedAt, 10))
	resp, err := s.web.Do(req)
	if err != nil {
		return store.KeyInfo{}, fmt.Errorf("zerog: standing: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return store.KeyInfo{}, fmt.Errorf("zerog: standing of %s: %d %s", addr.Hex(), resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var st relaywire.Standing
	if err := json.Unmarshal(body, &st); err != nil || st.AccountID == "" || st.PrincipalID == "" {
		return store.KeyInfo{}, fmt.Errorf("zerog: standing of %s: malformed answer", addr.Hex())
	}
	return store.KeyInfo{Address: addr.Hex(), Account: st.AccountID, Principal: st.PrincipalID}, nil
}

// --- the caller's own stream calls ---

// Whoami is the caller's key's own account and principal.
func (s *Store) Whoami(ctx context.Context) (store.KeyInfo, error) {
	st, err := s.relay.Standing(ctx)
	if err != nil {
		return store.KeyInfo{}, err
	}
	return store.KeyInfo{Address: crypto.PubkeyToAddress(s.cfg.Key.PublicKey).Hex(), Account: st.AccountID, Principal: st.PrincipalID}, nil
}

func (s *Store) callerAddr() string { return crypto.PubkeyToAddress(s.cfg.Key.PublicKey).Hex() }

// CreateStream creates the caller's stream named name, at the layout, as the
// caller's key: no KV instance of the caller's is needed.
func (s *Store) CreateStream(ctx context.Context, name string) (store.StreamID, error) {
	var id store.StreamID
	if s.cfg.Key == nil {
		return id, errors.New("zerog: a storage key is needed")
	}
	id = store.StreamIDFor(s.callerAddr(), name)
	conn, err := s.dialLayout(true)
	if err != nil {
		return id, err
	}
	defer conn.Close()
	kc := kvv1.NewKVServiceClient(conn)
	_, err = kc.CreateStream(ctx, &kvv1.CreateStreamRequest{Caller: s.callerAddr(), Name: name})
	if status.Code(err) == codes.AlreadyExists {
		err = nil
	}
	if err != nil {
		return id, fmt.Errorf("zerog: create stream %q: %w", name, err)
	}
	return id, nil
}

// GrantWriter makes principal a writer of the stream, as the caller's key.
func (s *Store) GrantWriter(ctx context.Context, id store.StreamID, principal string) error {
	conn, err := s.dialLayout(true)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = kvv1.NewKVServiceClient(conn).GrantWriter(ctx, &kvv1.MemberRequest{Caller: s.callerAddr(), Stream: id[:], PrincipalId: principal})
	if err != nil {
		return fmt.Errorf("zerog: grant writer on %s: %w", id, err)
	}
	return nil
}

// Prove signs a standing proof for the caller's key.
func (s *Store) Prove() (store.StandingProof, error) {
	if s.cfg.Key == nil {
		return store.StandingProof{}, errors.New("zerog: a storage key is needed")
	}
	at := uint64(time.Now().Unix())
	sig, err := relayauth.Sign(s.domain, relayauth.Statement{Kind: relayauth.Standing, SignedAt: at}, s.cfg.Key)
	if err != nil {
		return store.StandingProof{}, err
	}
	return store.StandingProof{SignedAt: at, Signature: "0x" + hex.EncodeToString(sig)}, nil
}

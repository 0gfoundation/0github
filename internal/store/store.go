// Package store defines what 0github needs from a backend: a
// content-addressed blob store for packfiles, a transactional key-value store
// of many streams for everything else, and the account checks that tie the
// two to 0G Storage's accounts.
//
// On 0G Storage v2, Blobs are files uploaded through a relayer and paid for
// by the uploading key's account; Streams are streams of the transactional
// KV store, reached through a zg_kv instance; and Ledger answers from the
// layout service and the relayer. The local backend (package local)
// implements the same contract on a directory, for tests.
package store

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// ErrNotFound is a blob, stream or key the store does not hold for this
// caller: absent, already deleted, or (on 0G) another account's.
var ErrNotFound = errors.New("store: not found")

// Blobs stores immutable byte strings under an id the store derives from
// their content.
type Blobs interface {
	// Put stores the file at path and returns its id. On 0G the caller's
	// key's account owns and pays for it. Putting the same content twice
	// may return the same id.
	Put(ctx context.Context, path string) (id string, err error)
	// ID is the id Put would give the file at path, without storing it.
	ID(ctx context.Context, path string) (string, error)
	// Get writes the blob with this id to w. Nothing is written when it
	// fails before the first byte; a failure mid-way may leave a partial
	// write, so callers write to a temporary file.
	Get(ctx context.Context, id string, w io.Writer) error
	// Delete removes the blob. ErrNotFound when the caller's account holds
	// no blob with this id.
	Delete(ctx context.Context, id string) error
}

// Publisher is a Blobs whose blobs are private to the account that stored
// them until published (0G Storage since v0.4.0). Publish makes the
// caller's account's blob readable by anyone, billed to the account:
// ErrNotFound when the account holds no blob with this id.
type Publisher interface {
	Publish(ctx context.Context, id string) error
}

// KeyValue is one entry of a Scan.
type KeyValue struct {
	Key   []byte
	Value []byte
}

// KV is one stream of a key-value store with serializable transactions.
type KV interface {
	// Read reads one key as of the latest commit, outside a transaction.
	Read(ctx context.Context, key []byte) (value []byte, found bool, err error)
	// Scan returns every live key with this prefix, in key order, as of the
	// latest commit.
	Scan(ctx context.Context, prefix []byte) ([]KeyValue, error)
	// Update runs fn in a transaction and commits it. A conflict with a
	// concurrent transaction re-runs fn, so fn must be free of side effects
	// outside tx. An error from fn aborts without committing and is returned
	// as is.
	Update(ctx context.Context, fn func(tx Tx) error) error
}

// Tx is a transaction's view of one stream: reads at its snapshot, buffered
// writes.
type Tx interface {
	Get(ctx context.Context, key []byte) (value []byte, found bool, err error)
	Put(key, value []byte) error
	Delete(key []byte) error
}

// StreamID names a KV stream: on 0G, the first 16 bytes of
// keccak256(creating key's address ‖ name).
type StreamID [16]byte

// StreamIDFor is the id of the stream the key at address creates as name,
// known before it is created.
func StreamIDFor(address, name string) StreamID {
	var id StreamID
	copy(id[:], crypto.Keccak256(common.HexToAddress(address).Bytes(), []byte(name)))
	return id
}

func (s StreamID) String() string { return hex.EncodeToString(s[:]) }

// IsZero reports whether s is unset.
func (s StreamID) IsZero() bool { return s == StreamID{} }

// ParseStreamID reads 32 hex digits, 0x optional.
func ParseStreamID(v string) (StreamID, error) {
	var id StreamID
	b, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(v), "0x"))
	if err != nil || len(b) != len(id) {
		return id, fmt.Errorf("stream id %q: want 32 hex digits", v)
	}
	copy(id[:], b)
	return id, nil
}

// MarshalText and UnmarshalText make a StreamID hex in JSON.
func (s StreamID) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
func (s *StreamID) UnmarshalText(b []byte) error {
	id, err := ParseStreamID(string(b))
	*s = id
	return err
}

// Streams is a KV store of many streams, whose transactions may read and
// write several of them at once: one commit, billed to each stream's owning
// account in proportion to what it wrote there.
type Streams interface {
	// Read reads one key of stream s as of the latest commit.
	Read(ctx context.Context, s StreamID, key []byte) (value []byte, found bool, err error)
	Scan(ctx context.Context, s StreamID, prefix []byte) ([]KeyValue, error)
	Update(ctx context.Context, fn func(tx MultiTx) error) error
}

// MultiTx is a transaction across streams.
type MultiTx interface {
	Get(ctx context.Context, s StreamID, key []byte) (value []byte, found bool, err error)
	// Scan reads the keys with prefix at the transaction's snapshot, with
	// its own writes; a later commit to the stream conflicts with it.
	Scan(ctx context.Context, s StreamID, prefix []byte) ([]KeyValue, error)
	Put(s StreamID, key, value []byte) error
	Delete(s StreamID, key []byte) error
}

// On is stream s of m, as a KV.
func On(m Streams, s StreamID) KV { return onStream{m, s} }

type onStream struct {
	m Streams
	s StreamID
}

func (o onStream) Read(ctx context.Context, key []byte) ([]byte, bool, error) {
	return o.m.Read(ctx, o.s, key)
}

func (o onStream) Scan(ctx context.Context, prefix []byte) ([]KeyValue, error) {
	return o.m.Scan(ctx, o.s, prefix)
}

func (o onStream) Update(ctx context.Context, fn func(Tx) error) error {
	return o.m.Update(ctx, func(t MultiTx) error { return fn(TxOn(t, o.s)) })
}

// TxOn is stream s of a transaction across streams.
func TxOn(t MultiTx, s StreamID) Tx { return txOn{t, s} }

type txOn struct {
	t MultiTx
	s StreamID
}

func (t txOn) Get(ctx context.Context, key []byte) ([]byte, bool, error) {
	return t.t.Get(ctx, t.s, key)
}
func (t txOn) Put(key, value []byte) error { return t.t.Put(t.s, key, value) }

// Scan reads the keys with prefix in the transaction (TxScanner).
func (t txOn) Scan(ctx context.Context, prefix []byte) ([]KeyValue, error) {
	return t.t.Scan(ctx, t.s, prefix)
}

// TxScanner is a Tx that can also scan, at its snapshot and with its own
// writes.
type TxScanner interface {
	Scan(ctx context.Context, prefix []byte) ([]KeyValue, error)
}

func (t txOn) Delete(key []byte) error { return t.t.Delete(t.s, key) }

// StreamInfo is a stream's ownership and membership.
type StreamInfo struct {
	ID StreamID
	// Owner is the account that owns the stream and pays for its records.
	Owner string
	// Creator is the principal whose key created it.
	Creator string
	// Admins and Writers are principal ids, of any account.
	Admins  []string
	Writers []string
}

// KeyInfo is what 0G's account service says of a storage key.
type KeyInfo struct {
	Address   string // the key's address, checksummed
	Account   string // the account it belongs to: its files are that account's
	Principal string // the principal it acts as in that account
}

// StandingProof is a storage key's signed request for its own standing,
// which a third party (the gateway) may replay within 15 minutes to learn
// the key's account and principal from 0G.
type StandingProof struct {
	SignedAt  uint64 `json:"signedAt"`
	Signature string `json:"signature"`
}

// Ledger answers, from 0G's own records, the questions the gateway must
// not take a client's word for.
type Ledger interface {
	// Stream is a stream's owner and members; ErrNotFound if none.
	Stream(ctx context.Context, s StreamID) (*StreamInfo, error)
	// Holds is whether the 0G account holds an available, published copy
	// of the file with this blob id. 0G shows which key uploaded a file
	// only to that key's own account, so a third party checks the account.
	Holds(ctx context.Context, id, account string) (bool, error)
	// Standing replays a key's standing proof: which key signed it, and its
	// account and principal.
	Standing(ctx context.Context, p StandingProof) (KeyInfo, error)
}

// Admin is the stream calls a key makes as itself: an org owner creating the
// org's stream and making the gateway a writer of it.
type Admin interface {
	// Whoami is the calling key's own account and principal.
	Whoami(ctx context.Context) (KeyInfo, error)
	// CreateStream creates the caller's stream named name, owned by the
	// caller's account; the caller's principal is its first admin. It
	// returns the existing stream's id when the caller made it already.
	CreateStream(ctx context.Context, name string) (StreamID, error)
	// GrantWriter makes principal a writer of s; the caller is its admin.
	GrantWriter(ctx context.Context, s StreamID, principal string) error
	// Prove signs a standing proof for the caller's key.
	Prove() (StandingProof, error)
}

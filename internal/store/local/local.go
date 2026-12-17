// Package local implements the store interfaces on a directory, for tests
// and offline use. Transactions are serialized with an exclusive flock on
// the directory, so they are serializable across processes on one host.
//
// It also stands in for 0G's account service and layout: keys registered
// with RegisterKey belong to an account and act as a principal; streams have
// owners, admins and writers; blobs remember which keys uploaded them, and
// only a key of the uploader's account deletes them.
package local

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/store"
)

// Store is a directory holding blobs/<sha256>, kv.json and layout.json. Its
// key, set with As, is the caller: it owns what it uploads.
type Store struct {
	dir string
	key *ecdsa.PrivateKey
	// putPlaced, for tests, runs once Put has placed a blob's file, before
	// its upload is recorded.
	putPlaced func()
}

var (
	_ store.Blobs   = (*Store)(nil)
	_ store.Streams = (*Store)(nil)
	_ store.Ledger  = (*Store)(nil)
	_ store.Admin   = (*Store)(nil)
)

// Open opens (creating if needed) the store at dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// As is the store with key as the caller.
func (s *Store) As(key *ecdsa.PrivateKey) *Store {
	c := *s
	c.key = key
	return &c
}

// Default is the stream a single-stream deployment uses: the zero id.
func (s *Store) Default() store.KV { return store.On(s, store.StreamID{}) }

func (s *Store) caller() string {
	if s.key == nil {
		return ""
	}
	return crypto.PubkeyToAddress(s.key.PublicKey).Hex()
}

// --- the stand-in for 0G's account service and layout ---

type keyRec struct {
	Account   string `json:"account"`
	Principal string `json:"principal"`
}

type streamRec struct {
	Name    string   `json:"name"`
	Owner   string   `json:"owner"`
	Creator string   `json:"creator"`
	Admins  []string `json:"admins"`
	Writers []string `json:"writers"`
}

type layoutData struct {
	Keys    map[string]keyRec     `json:"keys"`    // by address
	Streams map[string]*streamRec `json:"streams"` // by id hex
	Uploads map[string][]string   `json:"uploads"` // blob id → uploader addresses
}

func (s *Store) layout(fn func(*layoutData) (bool, error)) error {
	return s.layoutUndo(fn, nil)
}

// layoutUndo is layout, and runs undo (still under the lock) if fn's
// changes are not written.
func (s *Store) layoutUndo(fn func(*layoutData) (bool, error), undo func()) error {
	return s.lockedUndo("layout.json", func(b []byte) ([]byte, error) {
		d := &layoutData{}
		if b != nil {
			if err := json.Unmarshal(b, d); err != nil {
				return nil, err
			}
		}
		keys := map[string]keyRec{}
		for a, k := range d.Keys { // checksummed, whoever wrote the file
			keys[common.HexToAddress(a).Hex()] = k
		}
		d.Keys = keys
		if d.Streams == nil {
			d.Streams = map[string]*streamRec{}
		}
		if d.Uploads == nil {
			d.Uploads = map[string][]string{}
		}
		write, err := fn(d)
		if err != nil || !write {
			return nil, err
		}
		return json.MarshalIndent(d, "", "  ")
	}, undo)
}

// RegisterKey records addr as a key of account, acting as principal: what
// registering a storage key at 0G's account service does.
func (s *Store) RegisterKey(addr, account, principal string) error {
	if !common.IsHexAddress(addr) {
		return fmt.Errorf("local: %q is not an address", addr)
	}
	return s.layout(func(d *layoutData) (bool, error) {
		d.Keys[common.HexToAddress(addr).Hex()] = keyRec{account, principal}
		return true, nil
	})
}

func (d *layoutData) whoami(addr string) (store.KeyInfo, error) {
	k, ok := d.Keys[addr]
	if !ok {
		return store.KeyInfo{}, fmt.Errorf("local: key %s is not registered (key_unknown)", addr)
	}
	return store.KeyInfo{Address: addr, Account: k.Account, Principal: k.Principal}, nil
}

// Whoami is the caller's key's account and principal.
func (s *Store) Whoami(ctx context.Context) (store.KeyInfo, error) {
	var ki store.KeyInfo
	err := s.layout(func(d *layoutData) (bool, error) {
		var err error
		ki, err = d.whoami(s.caller())
		return false, err
	})
	return ki, err
}

// CreateStream creates the caller's stream named name.
func (s *Store) CreateStream(ctx context.Context, name string) (store.StreamID, error) {
	var id store.StreamID
	caller := s.caller()
	id = store.StreamIDFor(caller, name)
	err := s.layout(func(d *layoutData) (bool, error) {
		me, err := d.whoami(caller)
		if err != nil {
			return false, err
		}
		if _, ok := d.Streams[id.String()]; ok {
			return false, nil
		}
		d.Streams[id.String()] = &streamRec{Name: name, Owner: me.Account, Creator: me.Principal, Admins: []string{me.Principal}}
		return true, nil
	})
	return id, err
}

// GrantWriter makes principal a writer of id; the caller is its admin.
func (s *Store) GrantWriter(ctx context.Context, id store.StreamID, principal string) error {
	return s.layout(func(d *layoutData) (bool, error) {
		me, err := d.whoami(s.caller())
		if err != nil {
			return false, err
		}
		st, ok := d.Streams[id.String()]
		if !ok {
			return false, fmt.Errorf("%w: stream %s", store.ErrNotFound, id)
		}
		if !slices.Contains(st.Admins, me.Principal) {
			return false, fmt.Errorf("local: %s is not an admin of stream %s", me.Principal, id)
		}
		if !slices.Contains(st.Writers, principal) {
			st.Writers = append(st.Writers, principal)
		}
		return true, nil
	})
}

// Stream is a stream's owner and members.
func (s *Store) Stream(ctx context.Context, id store.StreamID) (*store.StreamInfo, error) {
	var out *store.StreamInfo
	err := s.layout(func(d *layoutData) (bool, error) {
		st, ok := d.Streams[id.String()]
		if !ok {
			return false, fmt.Errorf("%w: stream %s", store.ErrNotFound, id)
		}
		out = &store.StreamInfo{ID: id, Owner: st.Owner, Creator: st.Creator,
			Admins: slices.Clone(st.Admins), Writers: slices.Clone(st.Writers)}
		return false, nil
	})
	return out, err
}

// Holds is whether a key of account uploaded the blob, which is still
// there.
func (s *Store) Holds(ctx context.Context, id, account string) (bool, error) {
	if account == "" {
		return false, nil
	}
	up, err := s.Uploaders(ctx, id)
	if err != nil {
		return false, err
	}
	var held bool
	err = s.layout(func(d *layoutData) (bool, error) {
		for _, a := range up {
			if k, ok := d.Keys[a]; ok && k.Account == account {
				held = true
			}
		}
		return false, nil
	})
	return held, err
}

// Uploaders are the keys that uploaded the blob.
func (s *Store) Uploaders(ctx context.Context, id string) ([]string, error) {
	if _, err := os.Stat(s.blobPath(id)); err != nil {
		return nil, nil
	}
	var out []string
	err := s.layout(func(d *layoutData) (bool, error) {
		out = slices.Clone(d.Uploads[id])
		return false, nil
	})
	return out, err
}

// standingMessage is what a local standing proof signs.
func standingMessage(signedAt uint64) []byte {
	return []byte("0G local standing " + strconv.FormatUint(signedAt, 10))
}

// Prove signs a standing proof for the caller's key.
func (s *Store) Prove() (store.StandingProof, error) {
	if s.key == nil {
		return store.StandingProof{}, errors.New("local: no key")
	}
	at := uint64(time.Now().Unix())
	sig, err := crypto.Sign(accounts.TextHash(standingMessage(at)), s.key)
	if err != nil {
		return store.StandingProof{}, err
	}
	return store.StandingProof{SignedAt: at, Signature: "0x" + hex.EncodeToString(sig)}, nil
}

// Standing checks a proof made within 15 minutes and answers its key.
func (s *Store) Standing(ctx context.Context, p store.StandingProof) (store.KeyInfo, error) {
	if d := time.Since(time.Unix(int64(p.SignedAt), 0)); d > 15*time.Minute || d < -15*time.Minute {
		return store.KeyInfo{}, errors.New("local: standing proof expired")
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
	if err != nil || len(sig) != 65 {
		return store.KeyInfo{}, errors.New("local: malformed standing proof")
	}
	pub, err := crypto.SigToPub(accounts.TextHash(standingMessage(p.SignedAt)), sig)
	if err != nil {
		return store.KeyInfo{}, err
	}
	var ki store.KeyInfo
	err = s.layout(func(d *layoutData) (bool, error) {
		ki, err = d.whoami(crypto.PubkeyToAddress(*pub).Hex())
		return false, err
	})
	return ki, err
}

// --- blobs ---

// ID is the file's SHA-256.
func (s *Store) ID(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Put copies the file into blobs/, named by its SHA-256, and records the
// caller as an uploader.
func (s *Store) Put(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	tmp, err := os.CreateTemp(filepath.Join(s.dir, "blobs"), ".put-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), f); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	id := hex.EncodeToString(h.Sum(nil))
	// The file goes in under the same lock as its upload record, as Delete
	// takes it out: a Delete between the two could otherwise remove the
	// file this Put records (#49).
	caller := s.caller()
	placed := false // the file is new: this Put put it there
	err = s.layoutUndo(func(d *layoutData) (bool, error) {
		_, err := os.Stat(s.blobPath(id))
		existed := err == nil
		if err := os.Rename(tmp.Name(), s.blobPath(id)); err != nil {
			return false, err
		}
		placed = !existed
		if s.putPlaced != nil {
			s.putPlaced()
		}
		if caller == "" || slices.Contains(d.Uploads[id], caller) {
			return false, nil
		}
		d.Uploads[id] = append(d.Uploads[id], caller)
		return true, nil
	}, func() {
		// The record was not written: a file new with it would be
		// readable with no uploader to delete it (review of #49). One
		// there before is another upload's, and stays.
		if placed {
			os.Remove(s.blobPath(id))
		}
	})
	return id, err
}

// Get copies blobs/<id> to w.
func (s *Store) Get(ctx context.Context, id string, w io.Writer) error {
	if !validID(id) {
		return fmt.Errorf("local: bad blob id %q", id)
	}
	f, err := os.Open(s.blobPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: blob %s", store.ErrNotFound, id)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// Delete removes the caller's account's copy of blobs/<id>: as on 0G, any
// key of the uploading account deletes it. Without a caller key it removes
// the blob outright.
func (s *Store) Delete(ctx context.Context, id string) error {
	if !validID(id) {
		return fmt.Errorf("local: bad blob id %q", id)
	}
	caller := s.caller()
	// The record and the file go under one lock, as Put's (#49). The file
	// is moved aside there, and removed only once the record is written:
	// if writing it fails, the file is put back, and the two still agree.
	var tomb string
	err := s.layout(func(d *layoutData) (bool, error) {
		changed := false
		if caller != "" {
			// A registered key deletes its account's copy; an unregistered
			// one (direct mode, with no accounts) only its own upload.
			me, _ := d.whoami(caller)
			before := len(d.Uploads[id])
			d.Uploads[id] = slices.DeleteFunc(d.Uploads[id], func(a string) bool {
				k, ok := d.Keys[a]
				return a == caller || (ok && me.Account != "" && k.Account == me.Account)
			})
			if len(d.Uploads[id]) == before {
				return false, fmt.Errorf("%w: blob %s", store.ErrNotFound, id)
			}
			changed = true
			if len(d.Uploads[id]) > 0 {
				return true, nil
			}
		}
		// The last copy, or a delete without a key (the blob outright):
		// no uploader is left recorded, to come back with a later upload.
		if _, had := d.Uploads[id]; had {
			delete(d.Uploads, id)
			changed = true
		}
		tomb = filepath.Join(s.dir, "blobs", ".del-"+id+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
		err := os.Rename(s.blobPath(id), tomb)
		if errors.Is(err, os.ErrNotExist) {
			tomb = ""
			if changed {
				return true, nil
			}
			return false, fmt.Errorf("%w: blob %s", store.ErrNotFound, id)
		}
		if err != nil {
			tomb = ""
			return false, err
		}
		return changed, nil
	})
	if tomb != "" {
		if err != nil {
			os.Rename(tomb, s.blobPath(id)) // the record stands: so does the file
		} else {
			os.Remove(tomb)
		}
	}
	return err
}

func validID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && len(id) == 64
}

func (s *Store) blobPath(id string) string { return filepath.Join(s.dir, "blobs", id) }

// --- the KV ---

// locked runs fn on the named file's content (nil if absent) under the
// directory's lock, and writes what it returns, unless nil.
func (s *Store) locked(name string, fn func([]byte) ([]byte, error)) error {
	return s.lockedUndo(name, fn, nil)
}

// lockedUndo is locked, and runs undo (if set, still under the lock) when
// fn's output is not written: fn or the write failed.
func (s *Store) lockedUndo(name string, fn func([]byte) ([]byte, error), undo func()) (err error) {
	lock, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if undo != nil {
		defer func() { // before the unlock above
			if err != nil {
				undo()
			}
		}()
	}

	path := filepath.Join(s.dir, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		b, err = nil, nil
	}
	if err != nil {
		return err
	}
	out, err := fn(b)
	if err != nil || out == nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// kvData is kv.json: stream id hex → key → value (keys are printable here).
type kvData map[string]map[string][]byte

func (s *Store) kv(fn func(kvData) (bool, error)) error {
	return s.locked("kv.json", func(b []byte) ([]byte, error) {
		d := kvData{}
		if b != nil {
			if err := json.Unmarshal(b, &d); err != nil {
				return nil, fmt.Errorf("local: kv.json: %w", err)
			}
		}
		write, err := fn(d)
		if err != nil || !write {
			return nil, err
		}
		return json.MarshalIndent(d, "", "  ")
	})
}

// Read reads one key of the stream.
func (s *Store) Read(ctx context.Context, id store.StreamID, key []byte) ([]byte, bool, error) {
	var v []byte
	var found bool
	err := s.kv(func(d kvData) (bool, error) {
		v, found = d[id.String()][string(key)]
		return false, nil
	})
	return v, found, err
}

// Scan returns the stream's keys with prefix, in order.
func (s *Store) Scan(ctx context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	var out []store.KeyValue
	err := s.kv(func(d kvData) (bool, error) {
		for k, v := range d[id.String()] {
			if strings.HasPrefix(k, string(prefix)) {
				out = append(out, store.KeyValue{Key: []byte(k), Value: v})
			}
		}
		return false, nil
	})
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Key, out[j].Key) < 0 })
	return out, err
}

// Update runs fn under the lock; the lock makes it trivially serializable.
// A transaction that fails writes nothing.
func (s *Store) Update(ctx context.Context, fn func(store.MultiTx) error) error {
	return s.kv(func(d kvData) (bool, error) {
		t := &tx{base: d, writes: map[string]map[string]*[]byte{}}
		if err := fn(t); err != nil {
			return false, err
		}
		for sid, ws := range t.writes {
			for k, v := range ws {
				if d[sid] == nil {
					d[sid] = map[string][]byte{}
				}
				if v == nil {
					delete(d[sid], k)
				} else {
					d[sid][k] = *v
				}
			}
		}
		return true, nil
	})
}

type tx struct {
	base   kvData
	writes map[string]map[string]*[]byte // nil value: deleted
}

func (t *tx) Get(_ context.Context, id store.StreamID, key []byte) ([]byte, bool, error) {
	if v, ok := t.writes[id.String()][string(key)]; ok {
		if v == nil {
			return nil, false, nil
		}
		return *v, true, nil
	}
	v, ok := t.base[id.String()][string(key)]
	return v, ok, nil
}

func (t *tx) Scan(_ context.Context, id store.StreamID, prefix []byte) ([]store.KeyValue, error) {
	merged := map[string][]byte{}
	for k, v := range t.base[id.String()] {
		merged[k] = v
	}
	for k, v := range t.writes[id.String()] {
		if v == nil {
			delete(merged, k)
		} else {
			merged[k] = *v
		}
	}
	var out []store.KeyValue
	for k, v := range merged {
		if strings.HasPrefix(k, string(prefix)) {
			out = append(out, store.KeyValue{Key: []byte(k), Value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Key, out[j].Key) < 0 })
	return out, nil
}

func (t *tx) set(id store.StreamID, key []byte, v *[]byte) {
	if t.writes[id.String()] == nil {
		t.writes[id.String()] = map[string]*[]byte{}
	}
	t.writes[id.String()][string(key)] = v
}

func (t *tx) Put(id store.StreamID, key, value []byte) error {
	v := append([]byte{}, value...)
	t.set(id, key, &v)
	return nil
}

func (t *tx) Delete(id store.StreamID, key []byte) error { t.set(id, key, nil); return nil }

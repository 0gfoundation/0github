package org

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"sort"

	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/seal"
)

// Keyring is the content keys one storage key can unwrap, by epoch.
type Keyring struct {
	keys map[uint32][]byte
}

// OpenKeyring unwraps the wraps addressed to priv's address.
func OpenKeyring(wraps []Wrap, addr string, priv *ecdsa.PrivateKey) (*Keyring, error) {
	k := &Keyring{keys: map[uint32][]byte{}}
	addr = repo.Addr(addr)
	for _, w := range wraps {
		if repo.Addr(w.Address) != addr {
			continue
		}
		c, err := seal.Unwrap(priv, w.Wrapped)
		if err != nil {
			return nil, fmt.Errorf("org: content key of epoch %d: %w", w.Epoch, err)
		}
		k.keys[w.Epoch] = c
	}
	return k, nil
}

// NewKeyring is a keyring of the given content keys.
func NewKeyring(keys map[uint32][]byte) *Keyring { return &Keyring{keys: keys} }

// Epochs are the keyring's epochs, newest first.
func (k *Keyring) Epochs() []uint32 {
	var out []uint32
	for e := range k.keys {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out
}

// Content is an epoch's content key.
func (k *Keyring) Content(epoch uint32) ([]byte, error) {
	c, ok := k.keys[epoch]
	if !ok {
		return nil, fmt.Errorf("org: no content key of epoch %d", epoch)
	}
	return c, nil
}

// RepoKey is a repository's key of an epoch.
func (k *Keyring) RepoKey(epoch uint32, id string) ([]byte, error) {
	c, err := k.Content(epoch)
	if err != nil {
		return nil, err
	}
	return seal.RepoKey(c, id)
}

// NameHMACs are the private-name HMACs of every epoch, newest first.
func (k *Keyring) NameHMACs() []func(string) string {
	var out []func(string) string
	for _, e := range k.Epochs() {
		c := k.keys[e]
		out = append(out, func(name string) string { return seal.Name(c, name) })
	}
	return out
}

// NameHMAC is the private-name HMAC of an epoch.
func (k *Keyring) NameHMAC(epoch uint32) (func(string) string, error) {
	c, err := k.Content(epoch)
	if err != nil {
		return nil, err
	}
	return func(name string) string { return seal.Name(c, name) }, nil
}

// Codec is the codec of a private repository's KV values; nil for a
// public one.
func (k *Keyring) Codec(rr RepoRec) (repo.Codec, error) {
	if rr.Visibility != Private {
		return nil, nil
	}
	key, err := k.RepoKey(rr.Epoch, rr.ID)
	if err != nil {
		return nil, err
	}
	return codec{key}, nil
}

// EpochCodec seals a private repository's KV values under the current
// epoch's key, tagged with the epoch, and opens values sealed under any
// epoch the keyring holds: tagged ones with their epoch's key, untagged ones
// (sealed before tags) with each key, newest first. A repository whose
// values are partly re-sealed after a removal reads whole (#87).
type EpochCodec struct {
	ring   *Keyring
	id     string
	cur    uint32
	curKey []byte
}

// EpochCodec is rr's codec, sealing under the keyring's current epoch.
func (k *Keyring) EpochCodec(rr RepoRec) (*EpochCodec, error) {
	epochs := k.Epochs()
	if len(epochs) == 0 {
		return nil, errors.New("org: no content key")
	}
	key, err := k.RepoKey(epochs[0], rr.ID)
	if err != nil {
		return nil, err
	}
	return &EpochCodec{ring: k, id: rr.ID, cur: epochs[0], curKey: key}, nil
}

// Epoch is the epoch the codec seals under.
func (c *EpochCodec) Epoch() uint32 { return c.cur }

func (c *EpochCodec) Seal(key string, v []byte) ([]byte, error) {
	return seal.ValueTagged(c.curKey, c.cur, key, v)
}

func (c *EpochCodec) Open(key string, v []byte) ([]byte, error) {
	out, _, err := c.open(key, v)
	return out, err
}

// Current reports whether the value at key is sealed under the current
// epoch (and opens).
func (c *EpochCodec) Current(key string, v []byte) bool {
	_, e, err := c.open(key, v)
	return err == nil && e == c.cur
}

// open opens v, and says under which epoch it was sealed.
func (c *EpochCodec) open(key string, v []byte) ([]byte, uint32, error) {
	if e, inner, ok := seal.ValueEpoch(v); ok {
		if k, err := c.ring.RepoKey(e, c.id); err == nil {
			if out, err := seal.OpenValue(k, key, inner); err == nil {
				return out, e, nil
			}
		}
	}
	var last error
	for _, e := range c.ring.Epochs() {
		k, err := c.ring.RepoKey(e, c.id)
		if err != nil {
			last = err
			continue
		}
		out, err := seal.OpenValue(k, key, v)
		if err == nil {
			return out, e, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("org: no key opens it")
	}
	return nil, 0, last
}

// Name is ref's key segment under the current epoch.
func (c *EpochCodec) Name(ref string) string { return seal.Name(c.curKey, ref) }

// Names are ref's key segments under every epoch held, the current one
// first: a ref not rewritten since a removal is still under an older one.
func (c *EpochCodec) Names(ref string) []string {
	var out []string
	for _, e := range c.ring.Epochs() {
		if k, err := c.ring.RepoKey(e, c.id); err == nil {
			out = append(out, seal.Name(k, ref))
		}
	}
	return out
}

// SealName seals a private repository's name into its record.
func (k *Keyring) SealName(rr *RepoRec, name string) error {
	key, err := k.RepoKey(rr.Epoch, rr.ID)
	if err != nil {
		return err
	}
	rr.SealedName, err = seal.Value(key, "repo/"+rr.ID+"/name", []byte(name))
	return err
}

// OpenName opens a private repository's sealed name.
func (k *Keyring) OpenName(rr RepoRec) (string, error) {
	if rr.Visibility != Private {
		return rr.Name, nil
	}
	key, err := k.RepoKey(rr.Epoch, rr.ID)
	if err != nil {
		return "", err
	}
	b, err := seal.OpenValue(key, "repo/"+rr.ID+"/name", rr.SealedName)
	return string(b), err
}

type codec struct{ key []byte }

func (c codec) Seal(key string, v []byte) ([]byte, error) { return seal.Value(c.key, key, v) }
func (c codec) Open(key string, v []byte) ([]byte, error) { return seal.OpenValue(c.key, key, v) }
func (c codec) Name(ref string) string                    { return seal.Name(c.key, ref) }

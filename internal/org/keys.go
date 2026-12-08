package org

import (
	"crypto/ecdsa"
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

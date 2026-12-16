// Package seal is the cryptography of private repositories (design §6).
//
// An organization has a content key per epoch, 32 random bytes, wrapped to
// each member's storage key with ECIES on secp256k1. A repository's key is
// derived from the content key and the repository's id. Packs are encrypted
// in 64 KiB segments with AES-256-GCM in the STREAM construction (segments
// cannot be cut, dropped or reordered); KV values are sealed with the key
// name as associated data, so a value cannot be moved to another key; names
// are replaced by HMACs.
package seal

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/crypto/ecies"
)

// KeySize is the size of every symmetric key.
const KeySize = 32

// NewKey draws a content key.
func NewKey() ([]byte, error) {
	k := make([]byte, KeySize)
	_, err := rand.Read(k)
	return k, err
}

// Wrap encrypts key to pub.
func Wrap(pub *ecdsa.PublicKey, key []byte) ([]byte, error) {
	return ecies.Encrypt(rand.Reader, ecies.ImportECDSAPublic(pub), key, nil, nil)
}

// Unwrap decrypts a wrapped key with priv.
func Unwrap(priv *ecdsa.PrivateKey, wrapped []byte) ([]byte, error) {
	k, err := ecies.ImportECDSA(priv).Decrypt(wrapped, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("seal: unwrap: %w", err)
	}
	if len(k) != KeySize {
		return nil, errors.New("seal: unwrapped key has the wrong size")
	}
	return k, nil
}

// RepoKey derives a repository's key from the org's content key.
func RepoKey(content []byte, repoID string) ([]byte, error) {
	return hkdf.Key(sha256.New, content, nil, "0github repo "+repoID, KeySize)
}

// Name is the HMAC standing for a private name: 32 hex digits.
func Name(key []byte, name string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("0github name\x00" + name))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Value seals v under key, bound to ad (the KV key it is stored under).
func Value(key []byte, ad string, v []byte) ([]byte, error) {
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, v, []byte(ad)), nil
}

// tagMagic starts a value sealed with ValueTagged: the epoch of the key
// follows, so a reader holding several epochs' keys knows which opens it.
var tagMagic = []byte{0x00, 'g', 'V', '1'}

// ValueTagged is Value, prefixed with the epoch of key: values sealed
// under several epochs then open without trying each key.
func ValueTagged(key []byte, epoch uint32, ad string, v []byte) ([]byte, error) {
	sealed, err := Value(key, ad, v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(tagMagic)+4+len(sealed))
	out = append(out, tagMagic...)
	out = binary.BigEndian.AppendUint32(out, epoch)
	return append(out, sealed...), nil
}

// ValueEpoch reads the epoch a ValueTagged value names, and the sealed
// value after it; ok is false for a value sealed with Value alone.
func ValueEpoch(sealed []byte) (epoch uint32, inner []byte, ok bool) {
	if len(sealed) < len(tagMagic)+4 || string(sealed[:len(tagMagic)]) != string(tagMagic) {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(sealed[len(tagMagic):]), sealed[len(tagMagic)+4:], true
}

// OpenValue opens what Value sealed under the same key and ad.
func OpenValue(key []byte, ad string, sealed []byte) ([]byte, error) {
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < a.NonceSize()+a.Overhead() {
		return nil, errors.New("seal: value too short")
	}
	v, err := a.Open(nil, sealed[:a.NonceSize()], sealed[a.NonceSize():], []byte(ad))
	if err != nil {
		return nil, fmt.Errorf("seal: value under %s: %w", ad, err)
	}
	return v, nil
}

// A sealed file is
//
//	magic "0GHE1" ‖ epoch (uint32, big-endian) ‖ nonce prefix (7 bytes) ‖ segments
//
// each segment SegmentSize bytes of plaintext (the last may be shorter, or
// empty) sealed with AES-256-GCM, the nonce being the prefix, the segment's
// counter (uint32) and a last-segment flag byte, and the header the
// associated data.
const (
	magic       = "0GHE1"
	headerSize  = len(magic) + 4 + 7
	SegmentSize = 64 << 10
)

// IsSealed reports whether b starts like a sealed file.
func IsSealed(b []byte) bool { return len(b) >= len(magic) && string(b[:len(magic)]) == magic }

// Epoch reads a sealed file's epoch from its header.
func Epoch(r io.Reader) (uint32, error) {
	h := make([]byte, headerSize)
	if _, err := io.ReadFull(r, h); err != nil || !IsSealed(h) {
		return 0, errors.New("seal: not a sealed file")
	}
	return binary.BigEndian.Uint32(h[len(magic):]), nil
}

func nonce(prefix []byte, n uint32, last bool) []byte {
	b := make([]byte, 12)
	copy(b, prefix)
	binary.BigEndian.PutUint32(b[7:], n)
	if last {
		b[11] = 1
	}
	return b
}

// Encrypt seals r to w under key, naming epoch.
func Encrypt(key []byte, epoch uint32, r io.Reader, w io.Writer) error {
	a, err := gcm(key)
	if err != nil {
		return err
	}
	header := make([]byte, headerSize)
	copy(header, magic)
	binary.BigEndian.PutUint32(header[len(magic):], epoch)
	if _, err := rand.Read(header[len(magic)+4:]); err != nil {
		return err
	}
	prefix := header[len(magic)+4:]
	if _, err := w.Write(header); err != nil {
		return err
	}
	br := bufio.NewReaderSize(r, SegmentSize+1)
	buf := make([]byte, SegmentSize)
	for n := uint32(0); ; n++ {
		if n == ^uint32(0) {
			return errors.New("seal: file too large")
		}
		k, err := io.ReadFull(br, buf)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return err
		}
		_, peek := br.Peek(1)
		last := peek != nil
		if _, err := w.Write(a.Seal(nil, nonce(prefix, n, last), buf[:k], header)); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}

// Decrypt opens a sealed file from r to w, with keyOf giving the key of the
// epoch its header names. A file cut short, extended or reordered fails.
func Decrypt(keyOf func(epoch uint32) ([]byte, error), r io.Reader, w io.Writer) error {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(r, header); err != nil || !IsSealed(header) {
		return errors.New("seal: not a sealed file")
	}
	key, err := keyOf(binary.BigEndian.Uint32(header[len(magic):]))
	if err != nil {
		return err
	}
	a, err := gcm(key)
	if err != nil {
		return err
	}
	prefix := header[len(magic)+4:]
	br := bufio.NewReaderSize(r, SegmentSize+a.Overhead()+1)
	buf := make([]byte, SegmentSize+a.Overhead())
	for n := uint32(0); ; n++ {
		k, err := io.ReadFull(br, buf)
		if err != nil && err != io.ErrUnexpectedEOF {
			if err == io.EOF {
				return errors.New("seal: sealed file is truncated")
			}
			return err
		}
		_, peek := br.Peek(1)
		last := peek != nil
		p, err := a.Open(nil, nonce(prefix, n, last), buf[:k], header)
		if err != nil {
			return fmt.Errorf("seal: segment %d: %w", n, err)
		}
		if _, err := w.Write(p); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}

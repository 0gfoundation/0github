package repo

import (
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
)

// Update is the statement a pusher signs for one ref change. The KV
// instance's operator commits it, but anyone reading the stream can check
// who authorised each ref value.
type Update struct {
	Repo string `json:"repo"`
	Ref  string `json:"ref"`
	Old  string `json:"old"`
	New  string `json:"new"`
	Pack string `json:"pack,omitempty"` // SHA-256 of the pushed pack, if any
	Time int64  `json:"time"`
}

// Message is the text signed with EIP-191 personal_sign, so a wallet can
// sign it as is.
func (u Update) Message() string {
	return fmt.Sprintf("0github ref update\nrepo: %s\nref: %s\nold: %s\nnew: %s\npack: %s\ntime: %d",
		u.Repo, u.Ref, u.Old, u.New, u.Pack, u.Time)
}

// SignedUpdate is an Update with its signer and signature.
type SignedUpdate struct {
	Update
	Signer    string `json:"signer"`
	Signature string `json:"sig"`
}

// Signer signs ref updates with a secp256k1 key.
type Signer struct{ key *ecdsa.PrivateKey }

// NewSigner wraps key.
func NewSigner(key *ecdsa.PrivateKey) *Signer { return &Signer{key: key} }

// Address is the signer's checksummed address.
func (s *Signer) Address() string { return crypto.PubkeyToAddress(s.key.PublicKey).Hex() }

// Sign signs u.
func (s *Signer) Sign(u Update) (*SignedUpdate, error) {
	sig, err := SignText(s.key, u.Message())
	if err != nil {
		return nil, err
	}
	return &SignedUpdate{Update: u, Signer: s.Address(), Signature: sig}, nil
}

// Verify checks that s was signed by s.Signer and sets ref to oid.
func (s *SignedUpdate) Verify(repo, ref, oid string) error {
	if s.Repo != repo || s.Ref != ref || s.New != oid {
		return fmt.Errorf("signed update is for %s %s=%s, not %s %s=%s", s.Repo, s.Ref, s.New, repo, ref, oid)
	}
	got, err := RecoverText(s.Message(), s.Signature)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, s.Signer) {
		return fmt.Errorf("signed by %s, claims %s", got, s.Signer)
	}
	return nil
}

// Key is the signer's private key.
func (s *Signer) Key() *ecdsa.PrivateKey { return s.key }

// SignText signs msg with EIP-191 personal_sign: what a wallet's
// personal_sign of msg returns.
func SignText(key *ecdsa.PrivateKey, msg string) (string, error) {
	sig, err := crypto.Sign(accounts.TextHash([]byte(msg)), key)
	if err != nil {
		return "", err
	}
	sig[64] += 27
	return "0x" + hex.EncodeToString(sig), nil
}

// RecoverText is the checksummed address that signed msg with SignText.
func RecoverText(msg, sig string) (string, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(sig, "0x"))
	if err != nil || len(b) != 65 {
		return "", fmt.Errorf("malformed signature")
	}
	b = append([]byte{}, b...)
	if b[64] >= 27 {
		b[64] -= 27
	}
	pub, err := crypto.SigToPub(accounts.TextHash([]byte(msg)), b)
	if err != nil {
		return "", err
	}
	return crypto.PubkeyToAddress(*pub).Hex(), nil
}

// RecoverTextPub is the public key that signed msg with SignText.
func RecoverTextPub(msg, sig string) (*ecdsa.PublicKey, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(sig, "0x"))
	if err != nil || len(b) != 65 {
		return nil, fmt.Errorf("malformed signature")
	}
	b = append([]byte{}, b...)
	if b[64] >= 27 {
		b[64] -= 27
	}
	return crypto.SigToPub(accounts.TextHash([]byte(msg)), b)
}

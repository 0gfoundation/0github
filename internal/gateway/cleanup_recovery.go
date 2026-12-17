package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// RecoverableDeletes lists pack IDs with recognized interrupted claims,
// including those with no remaining orphan or retired record.
func (s *Server) RecoverableDeletes(ctx context.Context, orgName string) ([]string, error) {
	rec, err := s.recoveryOrg(ctx, orgName)
	if err != nil {
		return nil, err
	}
	marks, err := s.Streams.Scan(ctx, rec.Stream, []byte(deletingPrefix))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, mark := range marks {
		id, ok := strings.CutPrefix(string(mark.Key), deletingPrefix)
		if ok && lowerHex(id, sha256.Size) && interruptedDelete(mark.Value) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// RecoverDelete inspects one interrupted deletion when expected is empty.
// With the returned fingerprint, it releases exactly that claim. The site
// operator must first stop the old cleaners and establish that no old
// delete can still run or land. There is no storage delete in this command.
func (s *Server) RecoverDelete(ctx context.Context, orgName, id, expected string) (string, error) {
	if !lowerHex(id, sha256.Size) {
		return "", fmt.Errorf("pack ID must be 64 lowercase hex digits")
	}
	if expected != "" && !lowerHex(expected, sha256.Size) {
		return "", fmt.Errorf("expected claim fingerprint must be 64 lowercase hex digits")
	}
	rec, err := s.recoveryOrg(ctx, orgName)
	if err != nil {
		return "", err
	}
	key := []byte(deletingPrefix + id)
	fingerprint := func(mark []byte, found bool) (string, error) {
		if !found {
			return "", fmt.Errorf("pack %s has no deletion claim", id)
		}
		if !interruptedDelete(mark) {
			return "", fmt.Errorf("pack %s has no recognized started or legacy deletion claim", id)
		}
		sum := sha256.Sum256([]byte(rec.Stream.String() + "/" + id + "/" + string(mark)))
		return hex.EncodeToString(sum[:]), nil
	}
	if expected == "" {
		mark, found, err := s.Streams.Read(ctx, rec.Stream, key)
		if err != nil {
			return "", err
		}
		return fingerprint(mark, found)
	}
	return "", s.Streams.Update(ctx, func(tx store.MultiTx) error {
		mark, found, err := tx.Get(ctx, rec.Stream, key)
		if err != nil {
			return err
		}
		got, err := fingerprint(mark, found)
		if err != nil {
			return err
		}
		if got != expected {
			return fmt.Errorf("deletion claim for pack %s changed; inspect it again", id)
		}
		kvs, err := tx.Scan(ctx, rec.Stream, []byte("r/"))
		if err != nil {
			return err
		}
		if repo.LivePacks(kvs)[id] {
			return fmt.Errorf("pack %s is live in a repository of %s", id, orgName)
		}
		// Keep an existing orphan record. An interrupted forget may have
		// already removed the retired entry, so ensure the pack has a record
		// for a later cleanup.
		now := s.now()
		if _, found, err := tx.Get(ctx, rec.Stream, []byte("orphan/"+id)); err != nil {
			return err
		} else if !found {
			if err := org.Orphan(tx, *rec, id, now.Unix()); err != nil {
				return err
			}
		}
		// A publisher may have checked its upload before the old delete.
		if err := tx.Put(rec.Stream, []byte(deletedPrefix+id), deletedFence(now)); err != nil {
			return err
		}
		return tx.Delete(rec.Stream, key)
	})
}

func (s *Server) recoveryOrg(ctx context.Context, orgName string) (*org.Record, error) {
	if !org.LookupName(orgName) {
		return nil, fmt.Errorf("invalid organization name %q", orgName)
	}
	rec, err := s.registry().Lookup(ctx, orgName)
	if err != nil {
		return nil, err
	}
	if rec.Pending() {
		return nil, fmt.Errorf("%s: %w", orgName, org.ErrPending)
	}
	return rec, nil
}

func interruptedDelete(mark []byte) bool {
	d := claimOf(mark)
	if d.phase == deletionStarted || d.phase == deletionStartedWithOrphan {
		if !bytes.Equal(mark, d.value()) {
			return false
		}
		token := d.attempt
		if signer, claim, admin := strings.Cut(token, ":"); admin {
			if signer == "" || repo.Addr(signer) != signer {
				return false
			}
			token = claim
		}
		return lowerHex(token, deletionAttemptBytes)
	}
	// v0.1.6 used seconds and a bare attempt token, without a phase.
	at, token, _ := strings.Cut(string(mark), "-")
	n, err := strconv.ParseInt(at, 10, 64)
	return err == nil && at == strconv.FormatInt(n, 10) && lowerHex(token, deletionAttemptBytes)
}

func lowerHex(s string, size int) bool {
	if len(s) != 2*size || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

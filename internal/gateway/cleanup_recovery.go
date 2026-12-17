package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	return s.interruptedDeletes(ctx, rec)
}

func (s *Server) interruptedDeletes(ctx context.Context, rec *org.Record) ([]string, error) {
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
// operator must first stop the cleaners and establish that no authorized
// delete (including a maintenance retry) can still run or land. There is
// no storage delete in this command.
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
	switch d.phase {
	case deletionRetryable, deletionRetrySpent:
		return lowerHex(d.attempt, deletionAttemptBytes) && bytes.Equal(mark, d.value())
	case deletionStarted, deletionStartedWithOrphan:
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

// Queue only a maintenance call that returned an error, never one whose
// caller may still be using its authorization. The storage outcome can
// still be unknown, so neither retry phase allows a normal acknowledgement.
func (s *Server) queueDeleteRetry(ctx context.Context, rec *org.Record, id, attempt string) error {
	key := []byte(deletingPrefix + id)
	err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
		v, found, err := tx.Get(ctx, rec.Stream, key)
		if err != nil || !found {
			return err
		}
		d := claimOf(v)
		if d.attempt != attempt {
			return nil
		}
		switch d.phase {
		case deletionStarted:
			d.phase = deletionRetryable
		case deletionStartedWithOrphan:
			d.phase = deletionRetrySpent // keep the reupload, without granting a retry
		default:
			return nil
		}
		return tx.Put(rec.Stream, key, d.value())
	})
	if err != nil {
		return fmt.Errorf("queuing one retry of deletion %.12s: %w", id, err)
	}
	return nil
}

// Retry once, on a later pass, without ever releasing the claim. Consume
// the retry before touching storage: a competing retry or recovery using
// the previous mark cannot win too, and /forget cannot release either
// retry phase. If the gateway stops here, recovery still requires
// quiescence, just as for an interrupted first deletion.
func (s *Server) retryDeletes(ctx context.Context, rec *org.Record, agent Agent) error {
	marks, err := s.Streams.Scan(ctx, rec.Stream, []byte(deletingPrefix))
	if err != nil {
		return fmt.Errorf("listing deletion retries: %w", err)
	}
	var errs []error
	for _, mark := range marks {
		d := claimOf(mark.Value)
		id := strings.TrimPrefix(string(mark.Key), deletingPrefix)
		if d.phase != deletionRetryable || !interruptedDelete(mark.Value) || !lowerHex(id, sha256.Size) {
			continue
		}
		d.phase = deletionRetrySpent
		var retry bool
		err := s.Streams.Update(ctx, func(tx store.MultiTx) error {
			retry = false
			v, found, err := tx.Get(ctx, rec.Stream, mark.Key)
			if err != nil || !found || !bytes.Equal(v, mark.Value) {
				return err
			}
			kvs, err := tx.Scan(ctx, rec.Stream, []byte("r/"))
			if err != nil {
				return err
			}
			if repo.LivePacks(kvs)[id] {
				return fmt.Errorf("pack %s is live in a repository", id)
			}
			retry = true
			return tx.Put(rec.Stream, mark.Key, d.value())
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("starting retry of deletion %.12s: %w", id, err))
		} else if retry {
			if err := agent.Delete(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
				errs = append(errs, fmt.Errorf("retrying deletion %.12s (left claimed): %w", id, err))
			} else {
				s.logf("sweep %s: storage retry for %.12s complete; claim left for recover-delete", rec.Name, id)
			}
		}
	}
	return errors.Join(errs...)
}

func lowerHex(s string, size int) bool {
	if len(s) != 2*size || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

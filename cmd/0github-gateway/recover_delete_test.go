package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/store"
	"github.com/0gfoundation/0github/internal/store/local"
)

func TestRecoverDeleteCommand(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	reg, stream := store.StreamID{1}, store.StreamID{2}
	t.Setenv("GIT_0G_LOCAL_DIR", dir)
	t.Setenv("GIT_0G_STREAM", reg.String())
	s, err := local.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := json.Marshal(org.Record{Name: "alice", Stream: stream})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	started := strings.Repeat("b", 64)
	startedOrphan := strings.Repeat("c", 64)
	key := []byte("deleting/" + id)
	if err := s.Update(ctx, func(tx store.MultiTx) error {
		if err := tx.Put(reg, []byte("org/alice"), rec); err != nil {
			return err
		}
		for pack, mark := range map[string]string{
			id:                      "1700000000-0123456789abcdef",
			started:                 "1700000000000000000ns-0123456789abcdef-started",
			startedOrphan:           "1700000000000000000ns-0123456789abcdef-started_orphan",
			strings.Repeat("d", 64): "1700000000000000000ns-0123456789abcdef-reserved",
			strings.Repeat("e", 64): "1700000000-malformed",
			"not-a-pack":            "1700000000-0123456789abcdef",
		} {
			if err := tx.Put(stream, []byte("deleting/"+pack), []byte(mark)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scope := []string{"-registry", reg.String(), "-org", "alice"}
	var out bytes.Buffer
	// All the claims lack orphan/retired metadata. Discovery needs only KV.
	if err := runRecoverDelete(scope, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join([]string{id, started, startedOrphan, ""}, "\n"); out.String() != want {
		t.Fatalf("listed %q, want %q", out.String(), want)
	}
	out.Reset()
	args := append(scope, "-pack", id)
	if err := runRecoverDelete(args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	fingerprint := strings.TrimSpace(out.String())
	if err := runRecoverDelete(append(scope, "-expect", fingerprint, "-quiesced"), io.Discard, io.Discard); err == nil {
		t.Fatal("recovery did not require a single -pack")
	}
	args = append(args, "-expect", fingerprint)
	if err := runRecoverDelete(args, io.Discard, io.Discard); err == nil {
		t.Fatal("recovery did not require -quiesced")
	}
	if _, found, err := s.Read(ctx, stream, key); err != nil || !found {
		t.Fatalf("claim missing before confirmed recovery: %v", err)
	}
	if err := runRecoverDelete(append(args, "-quiesced"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.Read(ctx, stream, key); err != nil || found {
		t.Fatalf("claim still present: %v", err)
	}
}

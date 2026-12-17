package gateway

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Issue #100: preparing the same pack again while a download of it is under
// way leaves the download whole; the renewal refreshes the preparation's
// lifetime, and it still downloads and commits after.
func TestRenewalKeepsDownloadWhole(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.alice.Create(ctx, "public")
	r.pushes(r.alice, 2)
	first, err := r.alice.Repack(ctx, false)
	if err != nil || first.Prepared == nil {
		t.Fatalf("prepare: %+v %v", first, err)
	}
	id := first.Prepared.ID
	tg, _ := r.gw.resolve(ctx, "alice", "app")
	dir := r.gw.preparedPath(tg, id)
	want, err := os.ReadFile(filepath.Join(dir, "pack"))
	if err != nil || int64(len(want)) != first.Prepared.Size || len(want) == 0 {
		t.Fatalf("prepared pack: %d bytes, %v", len(want), err)
	}
	old := time.Now().Add(-preparedTTL - time.Hour) // the first preparation aged
	os.Chtimes(dir, old, old)

	// The download opens the pack, then waits; the renewal, about to write
	// the pack, lets it go and waits for it to finish.
	opened, resume, downloaded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r.gw.preparedServing = func() {
		close(opened)
		<-resume
	}
	var got bytes.Buffer
	var derr error
	go func() {
		defer close(downloaded)
		derr = r.alice.do(ctx, "GET", r.alice.repoPath("/repack/"+id), nil, "", false, nil, &got)
	}()
	<-opened
	r.gw.preparedWriting = func(name string) {
		if name == "pack" {
			close(resume)
			<-downloaded
		}
	}
	again, err := r.alice.Repack(ctx, false)
	r.gw.preparedWriting, r.gw.preparedServing = nil, nil
	if err != nil || again.Prepared == nil || again.Prepared.ID != id {
		t.Fatalf("prepared again: %+v %v", again, err)
	}
	<-downloaded
	if derr != nil || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("download during the renewal: %d of %d bytes, %v", got.Len(), len(want), derr)
	}

	// Renewed: not swept, and it downloads and commits.
	r.gw.sweepPrepared(ctx)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a renewed preparation expired: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	f := filepath.Join(t.TempDir(), "merged.pack")
	out, _ := os.Create(f)
	err = r.alice.do(ctx, "GET", r.alice.repoPath("/repack/"+id), nil, "", false, nil, out)
	out.Close()
	if b, _ := os.ReadFile(f); err != nil || !bytes.Equal(b, want) {
		t.Fatalf("download after the renewal: %v", err)
	}
	if sid, err := r.s.As(r.aliceS).Put(ctx, f); err != nil || sid != id {
		t.Fatalf("store: %s %v", sid, err)
	}
	if _, err := commitPrepared(r, id, false); err != nil {
		t.Fatalf("commit after the renewal: %v", err)
	}
	wantPacks(t, r, id)
}

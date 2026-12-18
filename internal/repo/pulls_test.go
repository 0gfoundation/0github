package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/0gfoundation/0github/internal/store"
)

func TestPullRecordAndCounts(t *testing.T) {
	ctx := context.Background()
	r := newRepo(t)
	if _, err := r.OpenIssue(ctx, a, "an issue", "", allow); err != nil {
		t.Fatal(err)
	}
	pr := PullInfo{Base: "refs/heads/main", Head: "refs/heads/feature", BaseOID: a, HeadOID: b}
	n, err := r.OpenPull(ctx, a, "a pull", "body", pr, allow)
	if err != nil || n != 2 {
		t.Fatalf("open: %d %v", n, err)
	}
	// One open pull request per pair; another base is another pair.
	var exists *PullExistsError
	if _, err := r.OpenPull(ctx, a, "again", "", pr, allow); !errors.As(err, &exists) || exists.N != 2 {
		t.Fatalf("second open for the pair: %v", err)
	}
	other := pr
	other.Base = "refs/heads/dev"
	if n, err := r.OpenPull(ctx, a, "to dev", "", other, allow); err != nil || n != 3 {
		t.Fatalf("open to another base: %d %v", n, err)
	}
	for _, bad := range []PullInfo{{Base: "refs/heads/main", Head: "refs/heads/main"}, {Base: "refs/tags/v1", Head: "refs/heads/x"}, {Base: "main", Head: "refs/heads/x"}} {
		if _, err := r.OpenPull(ctx, a, "bad", "", bad, allow); err == nil {
			t.Errorf("opened %+v", bad)
		}
	}
	ix, _ := r.IssueCounts(ctx)
	if ix.Open != 1 || ix.OpenPulls != 2 || ix.Last != 3 {
		t.Fatalf("counts: %+v", ix)
	}
	rec, _ := r.OpenPullsByHead(ctx)
	if len(rec["refs/heads/feature"]) != 2 {
		t.Fatalf("record: %+v", rec)
	}

	setState := func(n int, state string) error {
		return r.UpdateIssue(ctx, n, func(_ store.Tx, is *Issue) ([]IssueEvent, error) {
			is.State = state
			return nil, nil
		})
	}
	// Closing takes it out of the record and the count; then a new one
	// for the pair may open, and the old one may not reopen beside it.
	if err := setState(2, IssueClosed); err != nil {
		t.Fatal(err)
	}
	ix, _ = r.IssueCounts(ctx)
	rec, _ = r.OpenPullsByHead(ctx)
	if ix.Open != 1 || ix.OpenPulls != 1 || len(rec["refs/heads/feature"]) != 1 {
		t.Fatalf("after close: %+v %+v", ix, rec)
	}
	n4, err := r.OpenPull(ctx, a, "again", "", pr, allow)
	if err != nil {
		t.Fatal(err)
	}
	if err := setState(2, IssueOpen); !errors.As(err, &exists) || exists.N != n4 {
		t.Fatalf("reopen beside another: %v", err)
	}
	if err := setState(n4, IssueClosed); err != nil {
		t.Fatal(err)
	}
	if err := setState(2, IssueOpen); err != nil {
		t.Fatal(err)
	}
	// An issue stays an issue.
	err = r.UpdateIssue(ctx, 1, func(_ store.Tx, is *Issue) ([]IssueEvent, error) {
		is.PR = &pr
		return nil, nil
	})
	if err == nil {
		t.Fatal("an issue became a pull request")
	}
	is, _, _ := r.Issue(ctx, 2)
	if !is.IsPull() || is.IsMerged() || is.PR.HeadOID != b {
		t.Fatalf("read back: %+v", is)
	}
}

package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/0gfoundation/0github/internal/store"
)

// Pull requests are issues with a PR part (docs/design/pull-requests.md):
// they share the issues' numbers, records, timeline and sealing. Besides
// the issues' keys, one record lists the open pull requests by head
// branch, so that a push finds the pull requests a moved branch affects
// without reading every issue:
//
//	i/<repo>/pulls   {"<head ref>": [{"n": 12, "base": "<base ref>"}, ...]}

// Timeline kinds of pull requests.
const (
	EventMerged       = "merged"        // Body: the merge commit
	EventHeadPushed   = "head_pushed"   // Body: "<old>..<new>"; Forced when head was rewritten
	EventHeadDeleted  = "head_deleted"  //
	EventHeadRestored = "head_restored" // Body: the commit it came back at
)

// PullInfo is what makes an issue a pull request: the branch whose
// commits it proposes (Head) and the branch they would go into (Base),
// both full ref names of branches of the same repository.
type PullInfo struct {
	Base string `json:"base"`
	Head string `json:"head"`
	// The commits the branches held when the pull request was last
	// written: a closed or merged pull request's commits are shown from
	// these after its branches moved or went.
	BaseOID string `json:"baseOid"`
	HeadOID string `json:"headOid"`
	// HeadGone is set while the head branch is deleted.
	HeadGone bool   `json:"headGone,omitempty"`
	Merged   int64  `json:"merged,omitempty"`   // unix seconds
	MergedBy string `json:"mergedBy,omitempty"` // user id, or the signing key's address
	MergeOID string `json:"mergeOid,omitempty"` // base's value once head was in it
}

// IsPull reports whether the issue is a pull request.
func (is *Issue) IsPull() bool { return is.PR != nil }

// IsMerged reports whether the issue is a merged pull request.
func (is *Issue) IsMerged() bool { return is.PR != nil && is.PR.Merged != 0 }

// PullEntry is one open pull request of a head branch.
type PullEntry struct {
	N    int    `json:"n"`
	Base string `json:"base"`
}

// OpenPulls lists the open pull requests by head branch.
type OpenPulls map[string][]PullEntry

// PullExistsError refuses a second open pull request for one pair of
// branches.
type PullExistsError struct{ N int }

func (e *PullExistsError) Error() string {
	return fmt.Sprintf("pull request #%d is already open for these branches", e.N)
}

func (r *Repo) pullsKey() []byte { return []byte(r.issuePrefix() + "pulls") }

// OpenPullsByHead reads the open pull requests' record, outside a
// transaction.
func (r *Repo) OpenPullsByHead(ctx context.Context) (OpenPulls, error) {
	out := OpenPulls{}
	v, found, err := r.read(ctx, r.pullsKey())
	if err != nil || !found {
		return out, err
	}
	return out, json.Unmarshal(v, &out)
}

// CheckPullRefs checks a pull request's branches as names.
func CheckPullRefs(base, head string) error {
	for _, ref := range []string{base, head} {
		if !strings.HasPrefix(ref, "refs/heads/") || ref == "refs/heads/" {
			return errors.New("a pull request goes from one branch to another")
		}
	}
	if base == head {
		return errors.New("a pull request needs two different branches")
	}
	return nil
}

// OpenPull numbers and stores a new pull request by author, once allow
// (run in the transaction, to check permissions and the branches) agrees.
// It refuses with *PullExistsError while another pull request for the
// same branches is open.
func (r *Repo) OpenPull(ctx context.Context, author, title, body string, pr PullInfo, allow func(tx store.Tx) error) (int, error) {
	title = strings.TrimSpace(title)
	if err := CheckIssueText(title, true); err != nil {
		return 0, err
	}
	if err := CheckIssueText(body, false); err != nil {
		return 0, err
	}
	if err := CheckPullRefs(pr.Base, pr.Head); err != nil {
		return 0, err
	}
	pr.HeadGone, pr.Merged, pr.MergedBy, pr.MergeOID = false, 0, "", ""
	var n int
	err := r.Update(ctx, func(tx store.Tx) error {
		if err := allow(tx); err != nil {
			return err
		}
		var ix IssueIndex
		if _, err := r.getJSON(ctx, tx, r.indexKey(), &ix); err != nil {
			return err
		}
		ix.Last++
		ix.OpenPulls++
		n = ix.Last
		if err := r.listPull(ctx, tx, n, pr, true); err != nil {
			return err
		}
		now := r.now().Unix()
		p := pr
		is := Issue{N: n, Title: title, Body: body, Author: UserID(author), Created: now, Updated: now, State: IssueOpen, PR: &p}
		if err := r.putJSON(tx, r.indexKey(), ix); err != nil {
			return err
		}
		return r.putJSON(tx, r.issueKey(n), is)
	})
	return n, err
}

// listPull adds pull request n to the open pull requests' record (open),
// or takes it out. Adding refuses while another one for the same pair is
// listed.
func (r *Repo) listPull(ctx context.Context, tx store.Tx, n int, pr PullInfo, open bool) error {
	rec := OpenPulls{}
	if _, err := r.getJSON(ctx, tx, r.pullsKey(), &rec); err != nil {
		return err
	}
	es := slices.DeleteFunc(rec[pr.Head], func(e PullEntry) bool { return e.N == n })
	if open {
		for _, e := range es {
			if e.Base == pr.Base {
				return &PullExistsError{N: e.N}
			}
		}
		es = append(es, PullEntry{N: n, Base: pr.Base})
	}
	if len(es) == 0 {
		delete(rec, pr.Head)
	} else {
		rec[pr.Head] = es
	}
	return r.putJSON(tx, r.pullsKey(), rec)
}

// RefsIn reads refs by full name in tx: those that exist, by name. A
// transaction that reads a pull request's branches this way commits only
// if they still hold these values, so what it writes about them cannot be
// stale.
func (r *Repo) RefsIn(ctx context.Context, tx store.Tx, names ...string) (map[string]RefEntry, error) {
	out := map[string]RefEntry{}
	for _, name := range names {
		_, v, found, err := r.findRef(ctx, tx, name)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		var e RefEntry
		if err := json.Unmarshal(v, &e); err != nil {
			return nil, fmt.Errorf("repo: ref %s: %w", name, err)
		}
		e.Name = ""
		out[name] = e
	}
	return out, nil
}

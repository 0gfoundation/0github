package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/0gfoundation/0github/internal/store"
)

// Issues are kept beside a repository's state, under their own prefix so
// that loading the repository (every page, every push) does not read them:
//
//	i/<repo>/index         {last, open}
//	i/<repo>/n/<n>         an issue
//	i/<repo>/c/<n>/<seq>   its timeline: comments and events
//
// In a private repository every value is sealed with the repository's key
// like its refs; the numbers in the keys stay visible.

// Limits on what one write may store.
const (
	MaxIssueTitle = 256      // characters
	MaxIssueBody  = 64 << 10 // bytes
)

// Issue states and timeline kinds.
const (
	IssueOpen   = "open"
	IssueClosed = "closed"

	EventComment  = "comment"
	EventClosed   = "closed"
	EventReopened = "reopened"
	EventLocked   = "locked"
	EventUnlocked = "unlocked"
	EventRetitled = "retitled"
)

// ErrNoIssue is an issue number the repository does not have.
var ErrNoIssue = errors.New("no such issue")

// Issue is one issue of a repository.
type Issue struct {
	N        int    `json:"n"`
	Title    string `json:"title"`
	Body     string `json:"body,omitempty"`
	Author   string `json:"author"`
	Created  int64  `json:"created"`
	Edited   int64  `json:"edited,omitempty"`
	Updated  int64  `json:"updated"` // last activity
	State    string `json:"state"`
	Closed   int64  `json:"closed,omitempty"`
	ClosedBy string `json:"closedBy,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
	Comments int    `json:"comments"` // comments, not events
	Seq      int    `json:"seq"`      // the last timeline entry's number
	// Rev counts every write to the issue or its timeline (an edited
	// comment too): a read that sees the same Rev before and after reading
	// the timeline read one revision of both (#61).
	Rev int `json:"rev,omitempty"`
	// PR is set on a pull request (pulls.go).
	PR *PullInfo `json:"pr,omitempty"`
}

// IsOpen reports whether the issue is open.
func (is *Issue) IsOpen() bool { return is.State == IssueOpen }

// IssueEvent is one entry of an issue's timeline.
type IssueEvent struct {
	Seq       int    `json:"seq"`
	Kind      string `json:"kind"`
	Author    string `json:"author"`
	Body      string `json:"body,omitempty"`   // a comment's text; a retitle's old title; see pulls.go
	Forced    bool   `json:"forced,omitempty"` // a head_pushed that rewrote the branch
	Created   int64  `json:"created"`
	Edited    int64  `json:"edited,omitempty"`
	Removed   bool   `json:"removed,omitempty"`
	RemovedBy string `json:"removedBy,omitempty"`
}

// IssueIndex counts a repository's issues.
type IssueIndex struct {
	Last      int `json:"last"` // the highest number given, issues and pull requests alike
	Open      int `json:"open"` // open issues, not pull requests
	OpenPulls int `json:"openPulls,omitempty"`
}

func (r *Repo) issuePrefix() string {
	if r.Key != "" {
		return "i/" + r.Key + "/"
	}
	return "i/" + r.Name + "/"
}

// IssuePrefix is where the repository's issues are kept.
func (r *Repo) IssuePrefix() string { return r.issuePrefix() }

func (r *Repo) indexKey() []byte           { return []byte(r.issuePrefix() + "index") }
func (r *Repo) issueKey(n int) []byte      { return []byte(r.issuePrefix() + "n/" + strconv.Itoa(n)) }
func (r *Repo) eventPrefix(n int) string   { return r.issuePrefix() + "c/" + strconv.Itoa(n) + "/" }
func (r *Repo) eventKey(n, seq int) []byte { return []byte(r.eventPrefix(n) + strconv.Itoa(seq)) }

// CheckIssueText checks a title (when title is true) or a body.
func CheckIssueText(s string, title bool) error {
	if !utf8.ValidString(s) {
		return errors.New("text must be UTF-8")
	}
	if title {
		switch {
		case strings.TrimSpace(s) == "":
			return errors.New("give the issue a title")
		case utf8.RuneCountInString(s) > MaxIssueTitle:
			return fmt.Errorf("the title is longer than %d characters", MaxIssueTitle)
		case strings.ContainsAny(s, "\r\n"):
			return errors.New("the title must be one line")
		}
		return nil
	}
	if len(s) > MaxIssueBody {
		return fmt.Errorf("the text is longer than %d KB", MaxIssueBody>>10)
	}
	return nil
}

// read reads key's value outside a transaction, opened: one key, not a
// prefix (issue 1's key is a prefix of issue 10's).
func (r *Repo) read(ctx context.Context, key []byte) ([]byte, bool, error) {
	v, found, err := r.KV.Read(ctx, key)
	if err != nil || !found {
		return nil, false, err
	}
	v, err = r.open(key, v)
	return v, err == nil, err
}

// IssueCounts reads the index; zero when there are no issues.
func (r *Repo) IssueCounts(ctx context.Context) (IssueIndex, error) {
	var ix IssueIndex
	v, found, err := r.read(ctx, r.indexKey())
	if err != nil || !found {
		return ix, err
	}
	return ix, json.Unmarshal(v, &ix)
}

// Issues lists every issue, newest first.
func (r *Repo) Issues(ctx context.Context) ([]Issue, error) {
	kvs, err := r.KV.Scan(ctx, []byte(r.issuePrefix()+"n/"))
	if err != nil {
		return nil, err
	}
	var out []Issue
	for _, kv := range kvs {
		v, err := r.open(kv.Key, kv.Value)
		if err != nil {
			return nil, err
		}
		var is Issue
		if err := json.Unmarshal(v, &is); err != nil {
			return nil, fmt.Errorf("repo: %s: %w", kv.Key, err)
		}
		out = append(out, is)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N > out[j].N })
	return out, nil
}

// ErrIssueBusy is an issue that kept changing while it was read.
var ErrIssueBusy = errors.New("the issue changed while it was read: try again")

// Issue reads issue n and its timeline, oldest first, as of one revision.
// The two are read apart (a read-only transaction would still commit on
// 0G), so the issue is read again after the timeline: a write in between
// bumped its Rev, and both are read again; after a few tries, ErrIssueBusy
// rather than a mix (#61).
func (r *Repo) Issue(ctx context.Context, n int) (*Issue, []IssueEvent, error) {
	for range 4 {
		is, evs, err := r.issueOnce(ctx, n)
		if err != nil {
			return nil, nil, err
		}
		again, err := r.issueRecord(ctx, n)
		if err != nil {
			return nil, nil, err
		}
		last := 0
		if len(evs) > 0 {
			last = evs[len(evs)-1].Seq
		}
		if again.Rev == is.Rev && again.Seq == is.Seq && last == is.Seq {
			return is, evs, nil
		}
	}
	return nil, nil, ErrIssueBusy
}

// IssueRecord reads issue n's record alone, without its timeline.
func (r *Repo) IssueRecord(ctx context.Context, n int) (*Issue, error) { return r.issueRecord(ctx, n) }

// issueRecord reads issue n's record alone.
func (r *Repo) issueRecord(ctx context.Context, n int) (*Issue, error) {
	v, found, err := r.read(ctx, r.issueKey(n))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNoIssue
	}
	var is Issue
	return &is, json.Unmarshal(v, &is)
}

func (r *Repo) issueOnce(ctx context.Context, n int) (*Issue, []IssueEvent, error) {
	v, found, err := r.read(ctx, r.issueKey(n))
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, ErrNoIssue
	}
	var is Issue
	if err := json.Unmarshal(v, &is); err != nil {
		return nil, nil, err
	}
	kvs, err := r.KV.Scan(ctx, []byte(r.eventPrefix(n)))
	if err != nil {
		return nil, nil, err
	}
	var evs []IssueEvent
	for _, kv := range kvs {
		v, err := r.open(kv.Key, kv.Value)
		if err != nil {
			return nil, nil, err
		}
		var e IssueEvent
		if err := json.Unmarshal(v, &e); err != nil {
			return nil, nil, fmt.Errorf("repo: %s: %w", kv.Key, err)
		}
		evs = append(evs, e)
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].Seq < evs[j].Seq })
	return &is, evs, nil
}

func (r *Repo) getJSON(ctx context.Context, tx store.Tx, key []byte, v any) (bool, error) {
	b, found, err := r.get(ctx, tx, key)
	if err != nil || !found {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

func (r *Repo) putJSON(tx store.Tx, key []byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.put(tx, key, b)
}

// OpenIssue numbers and stores a new issue by author, once allow (run in
// the transaction, to check permissions) agrees.
func (r *Repo) OpenIssue(ctx context.Context, author, title, body string, allow func(tx store.Tx) error) (int, error) {
	title = strings.TrimSpace(title)
	if err := CheckIssueText(title, true); err != nil {
		return 0, err
	}
	if err := CheckIssueText(body, false); err != nil {
		return 0, err
	}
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
		ix.Open++
		n = ix.Last
		now := r.now().Unix()
		is := Issue{N: n, Title: title, Body: body, Author: UserID(author), Created: now, Updated: now, State: IssueOpen}
		if err := r.putJSON(tx, r.indexKey(), ix); err != nil {
			return err
		}
		return r.putJSON(tx, r.issueKey(n), is)
	})
	return n, err
}

// UpdateIssue changes issue n in one transaction: fn may change it and
// returns the timeline entries to add (their Seq and Created are filled
// in). The open counts follow the state, and so does the open pull
// requests' record: reopening a pull request refuses with
// *PullExistsError while another is open for its branches.
func (r *Repo) UpdateIssue(ctx context.Context, n int, fn func(tx store.Tx, is *Issue) ([]IssueEvent, error)) error {
	return r.Update(ctx, func(tx store.Tx) error {
		var is Issue
		found, err := r.getJSON(ctx, tx, r.issueKey(n), &is)
		if err != nil {
			return err
		}
		if !found {
			return ErrNoIssue
		}
		was, wasPull := is.State, is.PR != nil
		evs, err := fn(tx, &is)
		if err != nil {
			return err
		}
		if err := CheckIssueText(is.Title, true); err != nil {
			return err
		}
		if err := CheckIssueText(is.Body, false); err != nil {
			return err
		}
		now := r.now().Unix()
		for _, e := range evs {
			if e.Kind == EventComment {
				if err := CheckIssueText(e.Body, false); err != nil {
					return err
				}
				is.Comments++
			}
			is.Seq++
			e.Seq, e.Created, e.Author = is.Seq, now, UserID(e.Author)
			if err := r.putJSON(tx, r.eventKey(n, e.Seq), e); err != nil {
				return err
			}
		}
		is.Updated, is.Rev = now, is.Rev+1
		if wasPull != (is.PR != nil) {
			return errors.New("repo: an issue cannot become a pull request, nor the reverse")
		}
		if was != is.State {
			var ix IssueIndex
			if _, err := r.getJSON(ctx, tx, r.indexKey(), &ix); err != nil {
				return err
			}
			count := &ix.Open
			if is.PR != nil {
				count = &ix.OpenPulls
				if err := r.listPull(ctx, tx, n, *is.PR, is.IsOpen()); err != nil {
					return err
				}
			}
			if is.IsOpen() {
				*count++
			} else {
				*count = max(*count-1, 0)
			}
			if err := r.putJSON(tx, r.indexKey(), ix); err != nil {
				return err
			}
		}
		return r.putJSON(tx, r.issueKey(n), is)
	})
}

// UpdateEvent changes timeline entry seq of issue n with fn, which also
// sees the issue (read only).
func (r *Repo) UpdateEvent(ctx context.Context, n, seq int, fn func(tx store.Tx, is *Issue, e *IssueEvent) error) error {
	return r.Update(ctx, func(tx store.Tx) error {
		var is Issue
		found, err := r.getJSON(ctx, tx, r.issueKey(n), &is)
		if err != nil {
			return err
		}
		if !found {
			return ErrNoIssue
		}
		var e IssueEvent
		found, err = r.getJSON(ctx, tx, r.eventKey(n, seq), &e)
		if err != nil {
			return err
		}
		if !found || e.Kind != EventComment {
			return errors.New("no such comment")
		}
		if err := fn(tx, &is, &e); err != nil {
			return err
		}
		if err := CheckIssueText(e.Body, false); err != nil {
			return err
		}
		is.Rev++ // a reader of the issue sees its timeline changed (#61)
		if err := r.putJSON(tx, r.issueKey(n), is); err != nil {
			return err
		}
		return r.putJSON(tx, r.eventKey(n, seq), e)
	})
}

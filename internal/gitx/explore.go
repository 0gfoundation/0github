package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// This file holds the browser's heavier read-only views: comparing two
// revisions, blame, searching a tree and archives. Each may run long on a
// large repository, so each takes a context that bounds it. As in
// browse.go, revisions must already be validated: callers pass commit
// ids, so none can be taken for an option.

// ErrTooLarge is returned when output would pass the caller's limit.
var ErrTooLarge = errors.New("output too large")

// bytesCtx is Bytes, bounded by ctx: git is killed when ctx ends.
func (g *Git) bytesCtx(ctx context.Context, limit int64, args ...string) ([]byte, bool, error) {
	var out bytes.Buffer
	truncated, err := g.streamCtx(ctx, &out, limit, args...)
	if err != nil {
		return nil, false, err
	}
	return out.Bytes(), truncated, nil
}

// streamCtx copies at most limit bytes of git's stdout to w, and reports
// whether there was more. git is killed when ctx ends or the limit is
// passed.
func (g *Git) streamCtx(ctx context.Context, w io.Writer, limit int64, args ...string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var errb bytes.Buffer
	c := g.cmd(args...)
	c.Stderr = &errb
	out, err := c.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := c.Start(); err != nil {
		return false, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.Process.Kill()
		case <-done:
		}
	}()
	n, cerr := io.Copy(w, io.LimitReader(out, limit))
	truncated := false
	if cerr == nil && n == limit {
		var one [1]byte
		if k, _ := out.Read(one[:]); k > 0 {
			truncated = true
		}
	}
	if truncated || cerr != nil {
		c.Process.Kill()
	}
	io.Copy(io.Discard, out)
	werr := c.Wait()
	close(done)
	switch {
	case ctx.Err() != nil && !truncated:
		return false, ctx.Err()
	case cerr != nil:
		return false, cerr
	case truncated:
		return true, nil
	case werr != nil:
		return false, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), werr, strings.TrimSpace(errb.String()))
	}
	return false, nil
}

// MergeBase is the best common ancestor of commits a and b, "" if they
// share no history.
func (g *Git) MergeBase(a, b string) (string, error) {
	out, err := g.Output("merge-base", a, b)
	if err != nil {
		// merge-base exits 1, with no output, when there is none.
		if strings.Contains(err.Error(), "exit status 1") {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

// LogRange lists up to n commits reachable from head but not from base,
// newest first.
func (g *Git) LogRange(base, head string, n int) ([]Commit, error) {
	b, _, err := g.Bytes(8<<20, "log", "--format="+logFormat, "-n", strconv.Itoa(n), base+".."+head, "--")
	if err != nil {
		return nil, err
	}
	return parseCommits(b), nil
}

// CountRange counts the commits reachable from head but not from base.
func (g *Git) CountRange(base, head string) int {
	s, err := g.Output("rev-list", "--count", base+".."+head, "--")
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(s)
	return n
}

// BlameLine is one line of a file with the commit that last changed it.
type BlameLine struct {
	OID    string
	Author string
	Time   time.Time
	Text   string
	// First is set on the first line of a run of lines from one commit.
	First   bool
	Subject string
}

// Blame lists the lines of rev:path with the commit each last came from.
// The path is literal. It fails with ErrTooLarge when the blame passes
// limit bytes.
func (g *Git) Blame(ctx context.Context, rev, path string, limit int64) ([]BlameLine, error) {
	b, truncated, err := g.bytesCtx(ctx, limit, "--literal-pathspecs", "blame", "--porcelain", rev, "--", path)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, ErrTooLarge
	}
	return parseBlame(b), nil
}

type blameCommit struct {
	author, subject string
	time            time.Time
}

// parseBlame reads blame --porcelain: each line is a header "<oid>
// <orig> <final> [<count>]", the commit's fields the first time it is
// seen, then the line itself after a tab.
func parseBlame(b []byte) []BlameLine {
	commits := map[string]*blameCommit{}
	var out []BlameLine
	var cur *blameCommit
	var oid string
	for _, l := range strings.Split(string(b), "\n") {
		if text, ok := strings.CutPrefix(l, "\t"); ok {
			bl := BlameLine{OID: oid, Text: text}
			if cur != nil {
				bl.Author, bl.Time, bl.Subject = cur.author, cur.time, cur.subject
			}
			bl.First = len(out) == 0 || out[len(out)-1].OID != oid
			out = append(out, bl)
			continue
		}
		f := strings.Fields(l)
		if len(f) >= 3 && SHARE.MatchString(f[0]) {
			oid = f[0]
			if cur = commits[oid]; cur == nil {
				cur = &blameCommit{}
				commits[oid] = cur
			}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, _ := strings.Cut(l, " ")
		switch key {
		case "author":
			cur.author = val
		case "author-time":
			if t, err := strconv.ParseInt(val, 10, 64); err == nil {
				cur.time = time.Unix(t, 0)
			}
		case "summary":
			cur.subject = val
		}
	}
	return out
}

// GrepMatch is one line of a file that matched a search.
type GrepMatch struct {
	Path string
	Line int
	Text string
}

// Grep searches the text files of rev's tree for query, a literal string
// matched without regard to case. It returns up to max matches, and
// whether there were more. Lines are cut to 300 bytes.
func (g *Git) Grep(ctx context.Context, rev, query string, max int) ([]GrepMatch, bool, error) {
	b, truncated, err := g.bytesCtx(ctx, 4<<20, "grep", "-I", "-n", "-z", "-F", "-i", "--no-color", "-e", query, rev, "--")
	if err != nil {
		// grep exits 1 when nothing matched.
		if strings.Contains(err.Error(), "exit status 1") {
			return nil, false, nil
		}
		return nil, false, err
	}
	prefix := rev + ":"
	var out []GrepMatch
	for _, rec := range strings.Split(string(b), "\n") {
		// -z: <rev>:<path>\0<line>\0<text>
		f := strings.SplitN(rec, "\x00", 3)
		if len(f) != 3 {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		if len(out) == max {
			return out, true, nil
		}
		text := f[2]
		if len(text) > 300 {
			text = text[:300]
		}
		out = append(out, GrepMatch{Path: strings.TrimPrefix(f[0], prefix), Line: n, Text: text})
	}
	return out, truncated, nil
}

// Archive writes rev's tree to w as a zip or tar.gz archive (format "zip"
// or "tar.gz"), its files under prefix. It fails with ErrTooLarge,
// having written limit bytes, when the archive is larger.
func (g *Git) Archive(ctx context.Context, w io.Writer, rev, format, prefix string, limit int64) error {
	args := []string{"archive", "--format=" + format, "--prefix=" + prefix, rev}
	truncated, err := g.streamCtx(ctx, w, limit, args...)
	if err != nil {
		return err
	}
	if truncated {
		return ErrTooLarge
	}
	return nil
}

// MergeStatus is what merging head into base would do.
type MergeStatus struct {
	Known     bool     // false when this git cannot tell (before 2.38)
	Clean     bool     // merges without conflicts
	Conflicts []string // the files that conflict, when not clean
}

// MergeCheck merges head into base without touching any ref or the
// repository's objects: git merge-tree --write-tree (git 2.38 and later)
// writes the merged tree's new objects into a throwaway object directory
// that borrows the repository's as an alternate.
func (g *Git) MergeCheck(ctx context.Context, base, head string) (MergeStatus, error) {
	if !CanMergeTree() {
		return MergeStatus{}, nil
	}
	objects, err := g.ObjectDir()
	if err != nil {
		return MergeStatus{}, err
	}
	if !filepath.IsAbs(objects) {
		dir, err := g.GitDir()
		if err != nil {
			return MergeStatus{}, err
		}
		objects = filepath.Join(dir, objects)
	}
	scratch, err := os.MkdirTemp("", "0github-merge-*")
	if err != nil {
		return MergeStatus{}, err
	}
	defer os.RemoveAll(scratch)
	c := g.cmd("merge-tree", "--write-tree", "--name-only", "--no-messages", base, head)
	if c.Env == nil {
		c.Env = os.Environ()
	}
	c.Env = append(c.Env, "GIT_OBJECT_DIRECTORY="+scratch, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Start(); err != nil {
		return MergeStatus{}, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-ctx.Done():
		c.Process.Kill()
		<-done
		return MergeStatus{}, ctx.Err()
	case err = <-done:
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return MergeStatus{}, err
		}
		code = ee.ExitCode()
	}
	switch code {
	case 0:
		return MergeStatus{Known: true, Clean: true}, nil
	case 1:
		st := MergeStatus{Known: true}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		for _, l := range lines[1:] { // the first line is the tree
			if l == "" {
				break
			}
			if !slices.Contains(st.Conflicts, l) {
				st.Conflicts = append(st.Conflicts, l)
			}
		}
		return st, nil
	}
	return MergeStatus{}, fmt.Errorf("git merge-tree: exit %d: %s", code, strings.TrimSpace(errb.String()))
}

var mergeTree struct {
	once sync.Once
	ok   bool
}

// CanMergeTree reports whether the installed git has merge-tree
// --write-tree (2.38 and later).
func CanMergeTree() bool {
	mergeTree.once.Do(func() {
		out, err := exec.Command("git", "version").Output()
		if err != nil {
			return
		}
		mergeTree.ok = gitAtLeast(string(out), 2, 38)
	})
	return mergeTree.ok
}

// gitAtLeast reports whether `git version` output v names major.minor or
// later.
func gitAtLeast(v string, major, minor int) bool {
	f := strings.Fields(v)
	if len(f) < 3 {
		return false
	}
	parts := strings.SplitN(f[2], ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mi, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return ma > major || (ma == major && mi >= minor)
}

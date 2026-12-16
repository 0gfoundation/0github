package gitx

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// This file is the read-only plumbing a repository browser needs. Revisions
// passed in must already be validated (a full object id, or a ref the
// repository holds): they reach git as arguments.

// SHARE matches a full object id.
var SHARE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Bytes runs git and returns at most limit bytes of its stdout, and whether
// there was more.
func (g *Git) Bytes(limit int64, args ...string) ([]byte, bool, error) {
	var errb bytes.Buffer
	c := g.cmd(args...)
	c.Stderr = &errb
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := c.Start(); err != nil {
		return nil, false, err
	}
	b, rerr := io.ReadAll(io.LimitReader(out, limit+1))
	truncated := int64(len(b)) > limit
	if truncated {
		b = b[:limit]
	}
	io.Copy(io.Discard, out) // let git finish rather than die of SIGPIPE
	werr := c.Wait()
	if rerr != nil {
		return nil, false, rerr
	}
	if werr != nil {
		return nil, false, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), werr, strings.TrimSpace(errb.String()))
	}
	return b, truncated, nil
}

// TreeEntry is one entry of a tree.
type TreeEntry struct {
	Mode string
	Type string // "blob", "tree" or "commit" (a submodule)
	OID  string
	Size int64 // -1 for trees and submodules
	Name string
}

// ObjectType is the type of rev:path ("blob", "tree", ...), "" if absent.
func (g *Git) ObjectType(spec string) string {
	t, err := g.Output("cat-file", "-t", spec)
	if err != nil {
		return ""
	}
	return t
}

// LsTree lists the tree at rev:path ("" for the root), trees first.
func (g *Git) LsTree(rev, path string) ([]TreeEntry, error) {
	b, _, err := g.Bytes(16<<20, "ls-tree", "-l", "-z", rev+":"+path)
	if err != nil {
		return nil, err
	}
	var trees, blobs []TreeEntry
	for _, rec := range strings.Split(string(b), "\x00") {
		if rec == "" {
			continue
		}
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			continue
		}
		e := TreeEntry{Mode: f[0], Type: f[1], OID: f[2], Size: -1, Name: name}
		if n, err := strconv.ParseInt(f[3], 10, 64); err == nil {
			e.Size = n
		}
		if e.Type == "tree" {
			trees = append(trees, e)
		} else {
			blobs = append(blobs, e)
		}
	}
	return append(trees, blobs...), nil
}

// ReadBlob reads the blob at rev:path, and its size. A blob larger than
// limit is not read at all (nil bytes): reading only its start would
// still have git inflate all of it, at every view (#73).
func (g *Git) ReadBlob(rev, path string, limit int64) ([]byte, int64, error) {
	spec := rev + ":" + path
	s, err := g.Output("cat-file", "-s", spec)
	if err != nil {
		return nil, 0, err
	}
	size, _ := strconv.ParseInt(s, 10, 64)
	if size > limit {
		return nil, size, nil
	}
	b, _, err := g.Bytes(limit, "cat-file", "blob", spec)
	return b, size, err
}

// Commit is a commit's metadata.
type Commit struct {
	OID, Author, Email, Subject, Body string
	Parents                           []string
	Time                              time.Time
}

const logFormat = "%H%x00%P%x00%an%x00%ae%x00%at%x00%s%x00%b%x1e"

func parseCommits(b []byte) []Commit {
	var out []Commit
	for _, rec := range strings.Split(string(b), "\x1e") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x00")
		if len(f) != 7 {
			continue
		}
		at, _ := strconv.ParseInt(f[4], 10, 64)
		out = append(out, Commit{
			OID: f[0], Parents: strings.Fields(f[1]), Author: f[2], Email: f[3],
			Time: time.Unix(at, 0), Subject: f[5], Body: strings.TrimSpace(f[6]),
		})
	}
	return out
}

// Log lists up to n commits from rev, touching path if set, skipping skip.
func (g *Git) Log(rev, path string, n, skip int) ([]Commit, error) {
	args := []string{"log", "--format=" + logFormat, "-n", strconv.Itoa(n), "--skip", strconv.Itoa(skip), rev, "--"}
	if path != "" {
		args = append(args, path)
	}
	b, _, err := g.Bytes(8<<20, args...)
	if err != nil {
		return nil, err
	}
	return parseCommits(b), nil
}

// CommitInfo reads one commit.
func (g *Git) CommitInfo(oid string) (Commit, error) {
	b, _, err := g.Bytes(1<<20, "log", "-1", "--format="+logFormat, oid, "--")
	if err != nil {
		return Commit{}, err
	}
	cs := parseCommits(b)
	if len(cs) != 1 {
		return Commit{}, fmt.Errorf("no commit %s", oid)
	}
	return cs[0], nil
}

// Diff is a commit's patch against its first parent (or the empty tree),
// at most limit bytes.
func (g *Git) Diff(oid string, limit int64) ([]byte, bool, error) {
	return g.Bytes(limit, "diff-tree", "-p", "--root", "-M", "--no-color", "--stat", "--format=", oid)
}

// CommitCount counts the commits reachable from rev.
func (g *Git) CommitCount(rev string) int {
	s, err := g.Output("rev-list", "--count", rev, "--")
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(s)
	return n
}

// Peel is the commit a ref value (a commit or an annotated tag) points at.
func (g *Git) Peel(oid string) (string, error) {
	return g.Output("rev-parse", "--verify", "--end-of-options", oid+"^{commit}")
}

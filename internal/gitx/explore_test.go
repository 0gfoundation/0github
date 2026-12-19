package gitx

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCompareBlameGrepArchive(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, nil, "init", "-q", "-b", "main")
	write := func(name, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
	write("a.txt", "one\ntwo\n")
	write("bin", "x\x00Needle")
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "first")
	base := run(t, dir, nil, "rev-parse", "HEAD")
	write("a.txt", "one\nTwo needle\nthree\n")
	write("-e.txt", "needle in a file named like an option\n")
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "second")
	head := run(t, dir, nil, "rev-parse", "HEAD")
	g := &Git{Dir: filepath.Join(dir, ".git"), Isolated: true}
	ctx := context.Background()

	if mb, err := g.MergeBase(base, head); err != nil || mb != base {
		t.Fatalf("merge-base: %q %v", mb, err)
	}
	if cs, err := g.LogRange(base, head, 10); err != nil || len(cs) != 1 || cs[0].OID != head {
		t.Fatalf("log range: %v %v", cs, err)
	}
	if n := g.CountRange(head, base); n != 0 {
		t.Fatalf("count range: %d", n)
	}

	lines, err := g.Blame(ctx, head, "a.txt", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || lines[0].OID != base || lines[1].OID != head || lines[2].OID != head ||
		!lines[0].First || !lines[1].First || lines[2].First || lines[1].Text != "Two needle" || lines[1].Subject != "second" {
		t.Fatalf("blame: %+v", lines)
	}
	if _, err := g.Blame(ctx, head, "a.txt", 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("blame over the limit: %v", err)
	}

	ms, more, err := g.Grep(ctx, head, "NEEDLE", 10)
	if err != nil || more {
		t.Fatal(err, more)
	}
	// The binary file is skipped; the case is ignored.
	if len(ms) != 2 || ms[0].Path != "-e.txt" || ms[1].Path != "a.txt" || ms[1].Line != 2 || ms[1].Text != "Two needle" {
		t.Fatalf("grep: %+v", ms)
	}
	if ms, more, _ := g.Grep(ctx, head, "needle", 1); len(ms) != 1 || !more {
		t.Fatalf("grep max: %+v %v", ms, more)
	}
	if ms, _, err := g.Grep(ctx, head, "-v", 10); err != nil || len(ms) != 0 {
		t.Fatalf("grep for an option-like query: %+v %v", ms, err)
	}

	var buf bytes.Buffer
	if err := g.Archive(ctx, &buf, head, "zip", "r/", 1<<20); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "r/,r/-e.txt,r/a.txt,r/bin" {
		t.Fatalf("zip: %v", names)
	}
	buf.Reset()
	if err := g.Archive(ctx, &buf, head, "tar.gz", "r/", 100); !errors.Is(err, ErrTooLarge) || buf.Len() != 100 {
		t.Fatalf("archive over the limit: %v %d", err, buf.Len())
	}
	cctx, cancel := context.WithTimeout(ctx, time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := g.Blame(cctx, head, "a.txt", 1<<20); err == nil {
		t.Fatal("blame ran past its context")
	}
}

func TestMergeBaseUnrelated(t *testing.T) {
	dir, oids := repoWith(t, 1)
	run(t, dir, nil, "checkout", "-q", "--orphan", "other")
	run(t, dir, nil, "commit", "-qm", "other root")
	other := run(t, dir, nil, "rev-parse", "HEAD")
	g := &Git{Dir: filepath.Join(dir, ".git")}
	if mb, err := g.MergeBase(oids[0], other); err != nil || mb != "" {
		t.Fatalf("merge-base of unrelated histories: %q %v", mb, err)
	}
}

func TestGitAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"git version 2.34.1\n": false, "git version 2.38.0": true, "git version 2.43.0": true,
		"git version 3.0.0": true, "git version 2.39.3 (Apple Git-146)": true, "nonsense": false,
	} {
		if gitAtLeast(v, 2, 38) != want {
			t.Errorf("%q: want %v", v, want)
		}
	}
}

func TestMergeCheck(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, nil, "init", "-q", "-b", "main")
	write := func(name, body string) { os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644) }
	write("a.txt", "one\n")
	write("b.txt", "b\n")
	write("说明.txt", "1\n")
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "base")
	run(t, dir, nil, "checkout", "-q", "-b", "clean")
	write("b.txt", "b changed\n")
	run(t, dir, nil, "commit", "-qam", "clean")
	clean := run(t, dir, nil, "rev-parse", "HEAD")
	run(t, dir, nil, "checkout", "-q", "-b", "clash", "main")
	write("a.txt", "theirs\n")
	write("说明.txt", "2\n")
	run(t, dir, nil, "commit", "-qam", "clash")
	clash := run(t, dir, nil, "rev-parse", "HEAD")
	run(t, dir, nil, "checkout", "-q", "main")
	write("a.txt", "ours\n")
	write("说明.txt", "3\n")
	run(t, dir, nil, "commit", "-qam", "main moves")
	main := run(t, dir, nil, "rev-parse", "HEAD")
	g := &Git{Dir: filepath.Join(dir, ".git"), Isolated: true}
	countObjects := func() string { return run(t, dir, nil, "count-objects") }
	before := countObjects()
	ctx := context.Background()
	st, err := g.MergeCheck(ctx, main, clean)
	if err != nil {
		t.Fatal(err)
	}
	if !CanMergeTree() {
		if st.Known {
			t.Fatal("an old git claims to know")
		}
		t.Skip("git before 2.38: merge-tree --write-tree is missing")
	}
	if !st.Known || !st.Clean {
		t.Fatalf("clean merge: %+v", st)
	}
	st, err = g.MergeCheck(ctx, main, clash)
	if err != nil || !st.Known || st.Clean || len(st.Conflicts) != 2 || st.Conflicts[0] != "a.txt" || st.Conflicts[1] != "说明.txt" {
		t.Fatalf("conflict: %+v %v", st, err)
	}
	if after := countObjects(); after != before {
		t.Fatalf("the check wrote objects into the repository: %s → %s", before, after)
	}
}

// A path may hold a newline; a long line is cut around its match.
func TestGrepPathsAndExcerpts(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, nil, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "one\nsecond.txt"), []byte("a needle\n"), 0o644)
	long := strings.Repeat("é", 200) + "NEEDLE" + strings.Repeat("x", 400)
	os.WriteFile(filepath.Join(dir, "long.txt"), []byte(long+"\n"), 0o644)
	run(t, dir, nil, "add", "-A")
	run(t, dir, nil, "commit", "-qm", "first")
	head := run(t, dir, nil, "rev-parse", "HEAD")
	g := &Git{Dir: filepath.Join(dir, ".git"), Isolated: true}
	ms, _, err := g.Grep(context.Background(), head, "needle", 10)
	if err != nil || len(ms) != 2 {
		t.Fatalf("grep: %+v %v", ms, err)
	}
	if ms[0].Path != "long.txt" || ms[1].Path != "one\nsecond.txt" || ms[1].Line != 1 {
		t.Fatalf("paths: %q %q", ms[0].Path, ms[1].Path)
	}
	x := ms[0].Text
	if !strings.Contains(x, "NEEDLE") || !utf8.ValidString(x) || len(x) > 300+2*len("…") ||
		!strings.HasPrefix(x, "…") || !strings.HasSuffix(x, "…") {
		t.Fatalf("excerpt: %q", x)
	}
}

func TestExcerpt(t *testing.T) {
	for _, c := range []struct{ text, q, want string }{
		{"short", "x", "short"},
		{"abcdefghij", "ij", "…cdefghij"},
		{"abcdefghij", "ab", "abcdefgh…"},
		{"abcdefghij", "zz", "abcdefgh…"},
		{"ééééé", "z", "éééé…"},
	} {
		if got := Excerpt(c.text, c.q, 8); got != c.want {
			t.Errorf("Excerpt(%q, %q) = %q, want %q", c.text, c.q, got, c.want)
		}
	} // A long match is kept whole, whatever the limit (#128 review).
	for _, q := range []string{strings.Repeat("q", 201), strings.Repeat("说", 86), strings.Repeat("Ab", 200)} {
		text := strings.Repeat("é", 300) + strings.ToUpper(q) + strings.Repeat("x", 500)
		got := Excerpt(text, q, 300)
		if !strings.Contains(got, strings.ToUpper(q)) || !utf8.ValidString(got) || len(got) > len(q)+300+2*len("…")+4 {
			t.Errorf("Excerpt with a %d-byte match: %d bytes, match kept %v", len(q), len(got), strings.Contains(got, strings.ToUpper(q)))
		}
	}
}

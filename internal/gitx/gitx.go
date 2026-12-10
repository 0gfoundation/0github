// Package gitx runs the git plumbing the helper needs, in the repository
// git started the helper for (GIT_DIR in the environment).
package gitx

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Git runs git subcommands.
type Git struct {
	Stderr io.Writer // progress and errors; nil discards
	// Dir, when set, is the git directory every command runs in (GIT_DIR);
	// otherwise the environment's or the working directory's repository.
	Dir string
}

func (g *Git) cmd(args ...string) *exec.Cmd {
	c := exec.Command("git", args...)
	c.Stderr = g.Stderr
	if g.Dir != "" {
		c.Env = append(os.Environ(), "GIT_DIR="+g.Dir)
	}
	return c
}

// Output runs git and returns its trimmed stdout.
func (g *Git) Output(args ...string) (string, error) {
	var out, errb bytes.Buffer
	c := g.cmd(args...)
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// GitDir is the repository's git directory.
func (g *Git) GitDir() (string, error) {
	if g.Dir != "" {
		return g.Dir, nil
	}
	if d := os.Getenv("GIT_DIR"); d != "" {
		return d, nil
	}
	return g.Output("rev-parse", "--absolute-git-dir")
}

// gitPath resolves a path git keeps (rev-parse --git-path or
// --git-common-dir) to an absolute one. In a linked worktree, GIT_DIR is
// the worktree's own directory, while objects (and the common dir) are
// shared, so object paths must come from git rather than from GIT_DIR.
func (g *Git) gitPath(args ...string) (string, error) {
	p, err := g.Output(append([]string{"rev-parse"}, args...)...)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = filepath.Join(wd, p)
	}
	return filepath.Clean(p), nil
}

// PackDir is the directory git keeps packs in (objects/pack of the shared
// object store, or GIT_OBJECT_DIRECTORY's).
func (g *Git) PackDir() (string, error) { return g.gitPath("--git-path", "objects/pack") }

// CommonDir is the git directory a repository's worktrees share.
func (g *Git) CommonDir() (string, error) { return g.gitPath("--git-common-dir") }

// HasAll reports whether every object exists locally, with one git run.
func (g *Git) HasAll(oids []string) bool {
	if len(oids) == 0 {
		return true
	}
	var in, out bytes.Buffer
	for _, o := range oids {
		fmt.Fprintln(&in, o)
	}
	c := g.cmd("cat-file", "--batch-check")
	c.Stdin, c.Stdout, c.Stderr = &in, &out, nil
	if c.Run() != nil {
		return false
	}
	return !strings.Contains(out.String(), " missing")
}

// Has reports whether the object exists locally.
func (g *Git) Has(oid string) bool {
	c := g.cmd("cat-file", "-e", oid)
	c.Stderr = nil
	return c.Run() == nil
}

// IsAncestor reports whether commit a is an ancestor of (or equal to) b.
// Both must exist locally.
func (g *Git) IsAncestor(a, b string) bool {
	c := g.cmd("merge-base", "--is-ancestor", a, b)
	c.Stderr = nil
	return c.Run() == nil
}

// Resolve names the object src refers to, unpeeled (a tag stays a tag).
func (g *Git) Resolve(src string) (string, error) {
	return g.Output("rev-parse", "--verify", src)
}

// Config reads a git config value, "" when unset.
func (g *Git) Config(key string) string {
	v, _ := g.Output("config", "--get", key)
	return v
}

// PackObjects writes to path a self-contained pack of everything reachable
// from wants and not from haves, and returns its object count. haves must
// exist locally.
func (g *Git) PackObjects(path string, wants, haves []string) (uint32, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var in bytes.Buffer
	for _, w := range wants {
		fmt.Fprintln(&in, w)
	}
	for _, h := range haves {
		fmt.Fprintln(&in, "^"+h)
	}
	c := g.cmd("pack-objects", "--revs", "--stdout", "--delta-base-offset", "-q")
	c.Stdin, c.Stdout = &in, f
	if err := c.Run(); err != nil {
		return 0, fmt.Errorf("git pack-objects: %w", err)
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	return PackCount(path)
}

// PackCount reads a pack's object count from its header.
func PackCount(path string) (uint32, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var h [12]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		return 0, fmt.Errorf("pack %s: %w", path, err)
	}
	if string(h[:4]) != "PACK" {
		return 0, fmt.Errorf("pack %s: bad signature", path)
	}
	return binary.BigEndian.Uint32(h[8:]), nil
}

// IndexPack adds the pack at path to the repository. It is indexed in a
// scratch directory of the repository's own and moved into objects/pack
// only once whole, so a failure (a full disk, a bad pack) leaves nothing
// behind in the object store; index-pack --stdin would leave its
// tmp_pack_* files there.
func (g *Git) IndexPack(path string) error {
	packDir, err := g.PackDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		return err
	}
	// Beside the object store, so the moves below are renames.
	scratch, err := os.MkdirTemp(filepath.Dir(filepath.Dir(packDir)), "0g-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	in := filepath.Join(scratch, "in.pack")
	if err := os.Link(path, in); err != nil {
		if err := copyFile(path, in); err != nil {
			return err
		}
	}
	var out bytes.Buffer
	c := g.cmd("index-pack", in)
	c.Stdout = &out
	if err := c.Run(); err != nil {
		return fmt.Errorf("git index-pack: %w", err)
	}
	f := strings.Fields(out.String())
	if len(f) == 0 {
		return fmt.Errorf("git index-pack named no pack")
	}
	name := "pack-" + f[len(f)-1]
	if _, err := os.Stat(filepath.Join(packDir, name+".idx")); err == nil {
		return nil // already there
	}
	// The .idx last: git finds packs by it.
	for _, ext := range []string{".pack", ".rev", ".idx"} {
		src := filepath.Join(scratch, "in"+ext)
		if _, err := os.Stat(src); ext == ".rev" && os.IsNotExist(err) {
			continue
		}
		if err := moveInto(src, filepath.Join(packDir, name+ext)); err != nil {
			return err
		}
	}
	return nil
}

// moveInto renames from to to, or, across file systems, copies it to a
// temporary name beside to and renames that, so to appears whole or not
// at all.
func moveInto(from, to string) error {
	if os.Rename(from, to) == nil {
		return nil
	}
	tmp := filepath.Join(filepath.Dir(to), ".0g-"+filepath.Base(to))
	os.Remove(tmp) // left by a crash
	if err := copyFile(from, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, to); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// InitBare creates an empty bare repository at dir and returns a Git that
// runs in it.
func InitBare(dir string, stderr io.Writer) (*Git, error) {
	c := exec.Command("git", "init", "-q", "--bare", dir)
	c.Stderr = stderr
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("git init --bare %s: %w", dir, err)
	}
	return &Git{Stderr: stderr, Dir: dir}, nil
}

// SetRefs creates each ref at its object, in one update-ref transaction.
func (g *Git) SetRefs(refs map[string]string) error {
	var in bytes.Buffer
	for name, oid := range refs {
		fmt.Fprintf(&in, "update %s %s\n", name, oid)
	}
	var errb bytes.Buffer
	c := g.cmd("update-ref", "--stdin")
	c.Stdin, c.Stderr = &in, &errb
	if err := c.Run(); err != nil {
		return fmt.Errorf("git update-ref: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// CheckConnected fails unless every object the refs reach is present.
func (g *Git) CheckConnected() error {
	_, err := g.Output("rev-list", "--objects", "--all", "--quiet")
	return err
}

// Repack rewrites the object store as one pack. keepUnreachable keeps the
// objects no ref reaches; otherwise they are dropped.
func (g *Git) Repack(keepUnreachable bool) error {
	args := []string{"-c", "repack.writeBitmaps=false", "repack", "-a", "-d", "-q"}
	if keepUnreachable {
		args = append(args, "--keep-unreachable")
	}
	if err := g.cmd(args...).Run(); err != nil {
		return fmt.Errorf("git repack: %w", err)
	}
	return nil
}

// Packs lists the pack files in the object store.
func (g *Git) Packs() ([]string, error) {
	dir, err := g.PackDir()
	if err != nil {
		return nil, err
	}
	return filepath.Glob(filepath.Join(dir, "*.pack"))
}

// Connected fails unless every object tip reaches, short of what the bases
// reach, is present: what a receiving server checks before it accepts a
// ref. Bases must be present.
func (g *Git) Connected(tip string, bases []string) error {
	var in bytes.Buffer
	fmt.Fprintln(&in, tip)
	for _, b := range bases {
		fmt.Fprintln(&in, "^"+b)
	}
	var errb bytes.Buffer
	c := g.cmd("rev-list", "--objects", "--quiet", "--stdin")
	c.Stdin, c.Stderr = &in, &errb
	if err := c.Run(); err != nil {
		return fmt.Errorf("objects missing below %s: %s", tip, strings.TrimSpace(errb.String()))
	}
	return nil
}

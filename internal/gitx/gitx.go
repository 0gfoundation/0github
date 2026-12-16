// Package gitx runs the git plumbing the helper needs, in the repository
// git started the helper for (GIT_DIR in the environment).
package gitx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Git runs git subcommands.
type Git struct {
	Stderr io.Writer // progress and errors; nil discards
	// Dir, when set, is the git directory every command runs in (GIT_DIR);
	// otherwise the environment's or the working directory's repository.
	Dir string
	// Isolated drops the environment's repository settings (another object
	// directory, alternates, work tree, index): a repository of 0git's own,
	// such as a repack's scratch repository or the gateway's mirror, holds
	// only its own objects, whatever the caller's shell exports (#45).
	Isolated bool
}

// repoEnv are the variables that point git at another repository's
// objects, index or work tree.
var repoEnv = []string{
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR",
	"GIT_INDEX_FILE", "GIT_WORK_TREE", "GIT_NAMESPACE", "GIT_QUARANTINE_PATH",
	"GIT_SHALLOW_FILE", "GIT_REPLACE_REF_BASE", "GIT_GRAFT_FILE", "GIT_NO_REPLACE_OBJECTS",
}

// isolatedEnv is the environment without repoEnv.
func isolatedEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(repoEnv, k) {
			out = append(out, kv)
		}
	}
	return out
}

func (g *Git) cmd(args ...string) *exec.Cmd {
	c := exec.Command("git", args...)
	c.Stderr = g.Stderr
	env := os.Environ
	if g.Isolated {
		env = isolatedEnv
	}
	if g.Dir != "" {
		c.Env = append(env(), "GIT_DIR="+g.Dir)
	} else if g.Isolated {
		c.Env = env()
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

// ObjectDir is the object store packs are installed in: objects of the
// common dir, or GIT_OBJECT_DIRECTORY.
func (g *Git) ObjectDir() (string, error) { return g.gitPath("--git-path", "objects") }

// ConnectedTo fails unless every object the tips reach is present, short of
// what the repository's refs reach (which git keeps complete): the check
// git makes after a fetch. A present tip is not enough, since its history
// may be in a pack that was never fetched.
func (g *Git) ConnectedTo(tips []string) error {
	if len(tips) == 0 {
		return nil
	}
	g.dropStaleMarks()
	var in, errb bytes.Buffer
	for _, t := range tips {
		fmt.Fprintln(&in, t)
	}
	c := g.cmd("rev-list", "--objects", "--quiet", "--stdin", "--not", "--all")
	c.Stdin, c.Stderr = &in, &errb
	if err := c.Run(); err != nil {
		return fmt.Errorf("objects are missing: %s", strings.TrimSpace(errb.String()))
	}
	return nil
}

// connectedPrefix holds refs to tips ConnectedTo found complete.
const connectedPrefix = "refs/0g/connected/"

// connectedPacks, in the git directory, lists the packs present when the
// marks were made.
const connectedPacks = "0g-connected-packs"

// dropStaleMarks clears the marks of complete tips if a pack present when
// they were made is gone, or its index is (or is not an index): what they
// vouched for may be unreadable now. Marks without the list of their packs
// say nothing either, and go too.
func (g *Git) dropStaleMarks() {
	dir, err := g.GitDir()
	if err != nil {
		return
	}
	b, err := os.ReadFile(filepath.Join(dir, connectedPacks))
	if err != nil {
		if marks, _ := g.Output("for-each-ref", "--count=1", "--format=%(refname)", connectedPrefix); marks != "" {
			g.MarkConnected(nil)
		}
		return
	}
	packDir, err := g.PackDir()
	if err != nil {
		return
	}
	for _, name := range strings.Fields(string(b)) {
		pack := filepath.Join(packDir, name)
		if _, err := os.Stat(pack); err != nil || !isIndex(strings.TrimSuffix(pack, ".pack")+".idx") {
			g.MarkConnected(nil)
			return
		}
	}
}

// isIndex reports whether path starts as a pack index (version 2) does.
func isIndex(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var h [8]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		return false
	}
	return bytes.Equal(h[:], []byte{0xff, 't', 'O', 'c', 0, 0, 0, 2})
}

// MarkConnected records tips as complete, as refs under connectedPrefix
// (replacing those of earlier tips): ConnectedTo then walks only what is
// new since (#55). Only for a repository whose packs are never deleted,
// such as the gateway's mirror, and only after ConnectedTo(tips) passed.
func (g *Git) MarkConnected(tips []string) error {
	old, err := g.Output("for-each-ref", "--format=%(refname)", connectedPrefix)
	if err != nil {
		return err
	}
	// The marks stand for the packs present now: if one of them goes (a
	// cache cleaned by hand), they no longer say anything (#55).
	if dir, err := g.GitDir(); err == nil {
		var names []string
		if packs, err := g.Packs(); err == nil && len(tips) > 0 {
			for _, p := range packs {
				names = append(names, filepath.Base(p))
			}
		}
		path := filepath.Join(dir, connectedPacks)
		if len(names) == 0 {
			os.Remove(path)
		} else if err := os.WriteFile(path, []byte(strings.Join(names, "\n")+"\n"), 0o644); err != nil {
			return err
		}
	}
	keep := map[string]bool{}
	var in bytes.Buffer
	for _, t := range tips {
		if !keep[connectedPrefix+t] {
			keep[connectedPrefix+t] = true
			fmt.Fprintf(&in, "update %s%s %s\n", connectedPrefix, t, t)
		}
	}
	for _, r := range strings.Fields(old) {
		if !keep[r] {
			fmt.Fprintf(&in, "delete %s\n", r)
		}
	}
	var errb bytes.Buffer
	c := g.cmd("update-ref", "--stdin")
	c.Stdin, c.Stderr = &in, &errb
	if err := c.Run(); err != nil {
		return fmt.Errorf("git update-ref: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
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
	// Inside the object store (as git's own incoming-* quarantine), so the
	// moves below are renames and only the store need be writable.
	scratch, err := os.MkdirTemp(filepath.Dir(packDir), "0g-index-")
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
	// Both files get the repository's mode for packs (its
	// core.sharedRepository), whatever mode the download had (#48).
	mode := g.packMode()
	if installed(packDir, name, scratch) {
		for _, ext := range []string{".pack", ".idx"} {
			os.Chmod(filepath.Join(packDir, name+ext), mode)
		}
		return nil // already there
	}
	os.Chmod(filepath.Join(scratch, "in.idx"), mode)
	os.Chmod(filepath.Join(scratch, "in.rev"), mode)
	// A leftover or damaged .idx (an interrupted delete, a truncated
	// file) is not the pack: git would find the pack by it and fail to
	// read it, and it would stop the pack being installed (#47). Removed
	// first, it is replaced last, below.
	os.Remove(filepath.Join(packDir, name+".idx"))
	if err := os.Chmod(in, mode); err != nil {
		return err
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

// packMode is the mode git gives a pack's files in this repository, as
// its adjust_shared_perm does: created read only under the umask, then,
// for core.sharedRepository, group (or everybody) read added, or an octal
// mode's read bits in place of the user's (0640: 0440).
func (g *Git) packMode() fs.FileMode {
	base := 0o444 &^ umask()
	switch v := strings.ToLower(strings.TrimSpace(g.Config("core.sharedRepository"))); v {
	case "", "umask", "false", "no", "off", "0":
		return base
	case "group", "true", "yes", "on", "1":
		return base | 0o440
	case "all", "world", "everybody", "2":
		return base | 0o444
	default:
		if n, err := strconv.ParseUint(v, 8, 32); err == nil {
			return fs.FileMode(n) & 0o444
		}
		return base
	}
}

// installed reports whether pack name is in packDir whole: its .pack and
// .idx the same bytes as the ones just indexed in scratch (in.pack,
// in.idx). Equal sizes are not enough: an index zeroed in place, say,
// would be kept, and the pack unreadable (#47).
func installed(packDir, name, scratch string) bool {
	for _, ext := range []string{".pack", ".idx"} {
		if !sameFile(filepath.Join(packDir, name+ext), filepath.Join(scratch, "in"+ext)) {
			return false
		}
	}
	return true
}

// sameFile reports whether files a and b hold the same bytes.
func sameFile(a, b string) bool {
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	if sa, err := fa.Stat(); err != nil {
		return false
	} else if sb, err := fb.Stat(); err != nil || sa.Size() != sb.Size() {
		return false
	}
	ba, bb := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			return false
		}
		if ea != nil || eb != nil {
			return (ea == io.EOF || ea == io.ErrUnexpectedEOF) && (eb == io.EOF || eb == io.ErrUnexpectedEOF)
		}
	}
}

// moveInto renames from to to, or, across file systems, copies it to a
// temporary file of this call's own beside to and renames that, so to
// appears whole or not at all, and concurrent installs of the same pack
// (identical bytes) never touch each other's copies.
func moveInto(from, to string) error {
	if os.Rename(from, to) == nil {
		return nil
	}
	return copyIn(from, to)
}

// copyIn copies from to a temporary file of its own beside to, and renames
// that to to.
func copyIn(from, to string) error {
	tmp, err := os.CreateTemp(filepath.Dir(to), ".0g-"+filepath.Base(to)+"-*")
	if err != nil {
		return err
	}
	if err := copyInto(from, tmp); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), to); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func copyFile(from, to string) error {
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return copyInto(from, out)
}

// copyInto copies from into out, and closes out.
func copyInto(from string, out *os.File) error {
	in, err := os.Open(from)
	if err != nil {
		out.Close()
		return err
	}
	defer in.Close()
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(0o444); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// InitBare creates an empty bare repository at dir and returns a Git that
// runs in it.
// It is Isolated: its objects are its own.
func InitBare(dir string, stderr io.Writer) (*Git, error) {
	c := exec.Command("git", "init", "-q", "--bare", "--template=", dir)
	c.Stderr, c.Env = stderr, isolatedEnv()
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("git init --bare %s: %w", dir, err)
	}
	return &Git{Stderr: stderr, Dir: dir, Isolated: true}, nil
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

// Packs lists the pack files in the object store. The directory is read,
// not globbed: its path is taken literally, whatever it contains (a
// TMPDIR named temp[build] matched nothing as a pattern, #40).
func (g *Git) Packs() ([]string, error) {
	dir, err := g.PackDir()
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".pack") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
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

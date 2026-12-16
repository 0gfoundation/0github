// Package helper speaks git's remote-helper protocol (gitremote-helpers(7))
// with the "fetch" and "push" capabilities, on top of a Remote.
package helper

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/packsync"
	"github.com/0gfoundation/0github/internal/repo"
)

// Helper serves one invocation of git-remote-0g.
type Helper struct {
	RemoteName string // the remote's name, or its URL when git was given one
	Repo       Remote
	Git        *gitx.Git
	Log        io.Writer // stderr

	verbosity int
	state     *repo.State       // as listed, the base of pushes
	leases    map[string]string // ref → expected oid, from option cas (#43)
}

// Run reads commands from in and answers on out until git closes the
// conversation with a blank line or EOF.
func (h *Helper) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	r := bufio.NewReader(in)
	w := bufio.NewWriter(out)
	h.verbosity = 1
	for {
		line, err := readLine(r)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "":
			return nil
		case "capabilities":
			fmt.Fprint(w, "fetch\npush\noption\n\n")
		case "option":
			fmt.Fprintln(w, h.option(arg))
		case "list":
			if err := h.list(ctx, w); err != nil {
				return err
			}
		case "fetch":
			batch, err := readBatch(r, line, "fetch")
			if err != nil {
				return err
			}
			if err := h.fetch(ctx, batch); err != nil {
				return err
			}
			fmt.Fprintln(w)
		case "push":
			batch, err := readBatch(r, line, "push")
			if err != nil {
				return err
			}
			if err := h.push(ctx, batch, w); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown command %q", line)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && (err != io.EOF || line == "") {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// readBatch reads the commands of a batch after first, up to a blank line.
func readBatch(r *bufio.Reader, first, verb string) ([]string, error) {
	batch := []string{strings.TrimPrefix(first, verb+" ")}
	for {
		line, err := readLine(r)
		if err != nil {
			return nil, err
		}
		if line == "" {
			return batch, nil
		}
		if !strings.HasPrefix(line, verb+" ") {
			return nil, fmt.Errorf("unexpected %q in a %s batch", line, verb)
		}
		batch = append(batch, strings.TrimPrefix(line, verb+" "))
	}
}

func (h *Helper) option(arg string) string {
	name, val, _ := strings.Cut(arg, " ")
	switch name {
	case "verbosity":
		fmt.Sscan(val, &h.verbosity)
		return "ok"
	case "progress":
		return "ok"
	case "cas":
		// git push --force-with-lease: <ref>:<expected oid>, empty when
		// the ref must not exist yet (#43). Git C-quotes the value when
		// the ref name has a quote, a backslash or a non-ASCII byte.
		if strings.HasPrefix(val, `"`) {
			uq, err := strconv.Unquote(val)
			if err != nil {
				return "error bad cas option " + val
			}
			val = uq
		}
		ref, oid, ok := strings.Cut(val, ":")
		if !ok || !strings.HasPrefix(ref, "refs/") {
			return "error bad cas option " + val
		}
		if strings.Trim(oid, "0") == "" {
			oid = "" // git's null id: the ref must not exist yet
		}
		if h.leases == nil {
			h.leases = map[string]string{}
		}
		h.leases[ref] = oid
		return "ok"
	}
	return "unsupported"
}

func (h *Helper) logf(format string, a ...any) {
	if h.verbosity >= 1 && h.Log != nil {
		fmt.Fprintf(h.Log, "0g: "+format+"\n", a...)
	}
}

func (h *Helper) list(ctx context.Context, w io.Writer) error {
	st, err := h.Repo.Load(ctx)
	if err != nil {
		return err
	}
	h.state = st
	names := make([]string, 0, len(st.Refs))
	for n := range st.Refs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "%s %s\n", st.Refs[n].OID, n)
	}
	if _, ok := st.Refs[st.Head]; ok {
		fmt.Fprintf(w, "@%s HEAD\n", st.Head)
	}
	fmt.Fprintln(w)
	return nil
}

// fetch downloads the repository's packs this clone lacks. The helper does
// not know which pack holds which object, so it takes every pack it has not
// seen (packsync). A pack retired by a repack since the listing is caught by
// listing again. It succeeds only once everything the wanted tips reach is
// here, history included: if the seen file claimed a pack this object store
// does not hold, every live pack is downloaded again.
func (h *Helper) fetch(ctx context.Context, batch []string) error {
	var tips []string
	for _, b := range batch {
		oid, _, _ := strings.Cut(b, " ")
		tips = append(tips, oid)
	}
	if len(tips) == 0 || h.Git.ConnectedTo(tips) == nil {
		return nil
	}
	dir, err := h.stateDir()
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		if h.state == nil {
			if h.state, err = h.Repo.Load(ctx); err != nil {
				return err
			}
		}
		err := packsync.Sync(ctx, h.Git, dir, filepath.Join(dir, "packs"), h.state.Packs, h.Repo.GetPack, h.logf)
		if err == nil {
			break
		}
		if attempt == 3 {
			return err
		}
		h.logf("%v; listing again", err)
		h.state = nil
	}
	if err := h.Git.ConnectedTo(tips); err != nil {
		// The seen file claimed packs this object store does not hold (a
		// pruned repack's coverage recorded by an older version, or packs
		// installed in another object store): download every live pack
		// again rather than trust it.
		h.logf("%v; downloading every pack again", err)
		st, err := h.Repo.Load(ctx)
		if err != nil {
			return err
		}
		h.state = st
		if err := packsync.Resync(ctx, h.Git, dir, filepath.Join(dir, "packs"), st.Packs, h.Repo.GetPack, h.logf); err != nil {
			return err
		}
	}
	for _, b := range batch {
		if oid, ref, _ := strings.Cut(b, " "); !h.Git.Has(oid) {
			return fmt.Errorf("%s (%s) is in no pack of %s", oid, ref, h.Repo.Name())
		}
	}
	if err := h.Git.ConnectedTo(tips); err != nil {
		return fmt.Errorf("%s: %w", h.Repo.Name(), err)
	}
	return nil
}

var safeRemote = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// stateDir is <common git dir>/0g/<remote>, the clone's record of fetched
// packs: shared by its worktrees, as its objects are. An object store other
// than the common dir's own (GIT_OBJECT_DIRECTORY) has a record of its own,
// <remote>@<hash of its path>, since packs seen for one are not in another.
func (h *Helper) stateDir() (string, error) {
	gd, err := h.Git.CommonDir()
	if err != nil {
		return "", err
	}
	od, err := h.Git.ObjectDir()
	if err != nil {
		return "", err
	}
	name := safeRemote.ReplaceAllString(h.RemoteName, "_")
	if !sameDir(od, filepath.Join(gd, "objects")) {
		sum := sha256.Sum256([]byte(od))
		name += "@" + hex.EncodeToString(sum[:8])
	}
	d := filepath.Join(gd, "0g", name)
	return d, os.MkdirAll(d, 0o755)
}

// sameDir reports whether a and b name the same directory.
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// push packs what the pushed refs reach beyond the remote's refs, stores it,
// and commits the ref updates in one transaction.
func (h *Helper) push(ctx context.Context, batch []string, w io.Writer) error {
	if h.state == nil {
		st, err := h.Repo.Load(ctx)
		if err != nil {
			return err
		}
		h.state = st
	}
	var updates []repo.RefUpdate
	var wants []string
	var bad []repo.Result
	for _, spec := range batch {
		force := strings.HasPrefix(spec, "+")
		src, dst, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
		if !ok || !strings.HasPrefix(dst, "refs/") {
			bad = append(bad, repo.Result{Name: dst, Err: "bad refspec " + spec})
			continue
		}
		u := repo.RefUpdate{Name: dst, Old: h.state.Refs[dst].OID, Force: force}
		if exp, ok := h.leases[dst]; ok {
			// A lease forces the update, but only from the expected
			// value: checked here against the listing, and again by the
			// store's compare-and-swap against a push meanwhile.
			if exp != u.Old {
				bad = append(bad, repo.Result{Name: dst, Err: "stale info"})
				continue
			}
			u.Force, u.Lease = true, true
		}
		if src != "" {
			oid, err := h.Git.Resolve(src)
			if err != nil {
				bad = append(bad, repo.Result{Name: dst, Err: "src refspec " + src + " does not match any"})
				continue
			}
			u.New = oid
		}
		if reason := h.refuse(u); reason != "" {
			bad = append(bad, repo.Result{Name: dst, Err: reason})
			continue
		}
		if u.New != "" {
			wants = append(wants, u.New)
		}
		updates = append(updates, u)
	}

	dir, err := h.stateDir()
	if err != nil {
		return err
	}
	var results []repo.Result
	if len(updates) > 0 {
		pack, cleanup, err := h.buildPack(dir, wants)
		if err != nil {
			return err
		}
		defer cleanup()
		var stored *repo.PackEntry
		results, stored, err = h.Repo.Push(ctx, h.state.Gen, pack, updates)
		if err != nil {
			return err
		}
		if stored != nil {
			h.logf("stored pack %.12s", stored.ID)
			// This clone holds the pack's objects already. Failing to
			// note it costs a download later, and must not hide that the
			// push was committed.
			if err := packsync.Mark(filepath.Join(dir, "packs"), nil, stored.ID); err != nil && h.Log != nil {
				fmt.Fprintf(h.Log, "0g: warning: the push is done, but noting its pack locally failed (a later fetch downloads it again): %v\n", err)
			}
		}
	}
	for _, r := range append(bad, results...) {
		if r.Err == "" {
			fmt.Fprintf(w, "ok %s\n", r.Name)
		} else {
			fmt.Fprintf(w, "error %s %s\n", r.Name, r.Err)
		}
	}
	fmt.Fprintln(w)
	h.state = nil // the remote moved; a later push in this session re-lists
	h.leases = nil
	return nil
}

// refuse is git's own push policy, which git leaves to a helper with the
// "push" capability: an unforced update must not drop commits from the
// remote ref (and must not move a tag). The reasons are the strings git
// recognises and explains ("fetch first", "non-fast-forward",
// "already exists"). The store's compare-and-swap then makes the check hold
// against concurrent pushes; a gateway checks again on its side.
func (h *Helper) refuse(u repo.RefUpdate) string {
	if u.Force || u.Old == "" || u.New == "" || u.Old == u.New {
		return ""
	}
	if strings.HasPrefix(u.Name, "refs/tags/") {
		return "already exists"
	}
	if !h.Git.Has(u.Old) {
		return "fetch first"
	}
	if !h.Git.IsAncestor(u.Old, u.New) {
		return "non-fast-forward"
	}
	return ""
}

// buildPack packs what wants reach beyond every ref the remote holds that
// this clone has; nil when there is nothing new.
func (h *Helper) buildPack(dir string, wants []string) (*PackFile, func(), error) {
	nop := func() {}
	if len(wants) == 0 {
		return nil, nop, nil
	}
	var haves []string
	for _, e := range h.state.Refs {
		if h.Git.Has(e.OID) {
			haves = append(haves, e.OID)
		}
	}
	f, err := os.CreateTemp(dir, "push-*.pack")
	if err != nil {
		return nil, nop, err
	}
	path := f.Name()
	f.Close()
	cleanup := func() { os.Remove(path) }
	n, err := h.Git.PackObjects(path, wants, haves)
	if err != nil || n == 0 {
		cleanup()
		return nil, nop, err
	}
	sum, size, err := FileSHA256(path)
	if err != nil {
		cleanup()
		return nil, nop, err
	}
	h.logf("uploading pack (%d objects, %d bytes)", n, size)
	return &PackFile{Path: path, Size: size, Objects: n, SHA256: sum}, cleanup, nil
}

// FileSHA256 is a file's SHA-256 (hex) and size.
func FileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

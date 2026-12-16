// Package repack merges a repository's packs into one, the way a git
// server's gc does, and deletes the packs it replaced once no fetch can
// still be reading them.
//
// A repack downloads the live packs into a scratch bare repository, checks
// that every ref's objects are there, runs git repack, uploads the result,
// and swaps it in with repo.ReplacePacks. Without pruning, the new pack holds
// every object of the packs it replaces, so the swap is safe against any
// concurrent push. With pruning it drops what no ref reaches, and the swap is
// fenced: it fails if a push landed during the repack, and pushes listed
// before it are refused (see repo.Push).
package repack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// Options tune a repack.
type Options struct {
	// MinPacks is the fewest live packs worth merging (default 2). A prune
	// runs on a single pack too.
	MinPacks int
	// Prune drops objects no ref reaches (force-pushed-away commits,
	// deleted branches).
	Prune bool
	// Grace is how long a replaced pack stays before Sweep deletes it, so
	// that a fetch that listed it can still download it (default 1h).
	Grace time.Duration
	// TempDir holds the scratch repository ("" is the system's).
	TempDir string
	Log     io.Writer
	Now     func() time.Time
}

func (o Options) withDefaults() Options {
	if o.MinPacks == 0 {
		o.MinPacks = 2
	}
	if o.Grace == 0 {
		o.Grace = time.Hour
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Result reports a repack.
type Result struct {
	Merged  int             // packs replaced; 0 when nothing was done
	Pack    *repo.PackEntry // the new pack; nil when none was needed
	Skipped string          // why nothing was done
}

// Repack merges r's live packs. It returns repo.ErrStale, having changed
// nothing but possibly uploaded an unused pack, when the repository changed
// under it.
func Repack(ctx context.Context, r *repo.Repo, o Options) (Result, error) {
	o = o.withDefaults()
	st, err := r.Load(ctx)
	if err != nil {
		return Result{}, err
	}
	if why := Worth(st, o); why != "" {
		return Result{Skipped: why}, nil
	}
	b, err := Build(ctx, r.Name, st, r.Blobs.Get, o)
	if err != nil {
		return Result{}, err
	}
	defer b.Close()
	var pack *repo.PackEntry
	if b.Path != "" {
		id, err := r.Blobs.Put(ctx, b.Path)
		if err != nil {
			return Result{}, err
		}
		pack = b.Entry(id)
		if r.Signer != nil {
			pack.Pusher = r.Signer.Address()
		}
	}
	if err := r.ReplacePacks(ctx, st, st.Packs, pack, o.Prune); err != nil {
		return Result{}, err
	}
	Report(o.Log, r.Name, len(st.Packs), pack)
	return Result{Merged: len(st.Packs), Pack: pack}, nil
}

// Worth says why a repack of st is not worth doing; "" when it is.
func Worth(st *repo.State, o Options) string {
	o = o.withDefaults()
	if len(st.Packs) < o.MinPacks && !(o.Prune && len(st.Packs) > 0) {
		return fmt.Sprintf("%d pack(s), fewer than %d", len(st.Packs), o.MinPacks)
	}
	return ""
}

// Report logs a repack's outcome.
func Report(w io.Writer, name string, merged int, pack *repo.PackEntry) {
	if w == nil {
		return
	}
	if pack != nil {
		fmt.Fprintf(w, "repack %s: %d pack(s) -> %.12s (%d objects, %d bytes)\n", name, merged, pack.ID, pack.Objects, pack.Size)
	} else {
		fmt.Fprintf(w, "repack %s: %d pack(s) -> none (no reachable objects)\n", name, merged)
	}
}

// Built is a merged pack, built and not yet stored.
type Built struct {
	dir string
	// Path is the merged pack; "" when nothing reachable was left.
	Path    string
	Objects uint32
	Size    int64
	// Covers is the pushed packs the merged one stands for.
	Covers []string
	// Pruned is set when it holds less than they do (repo.PackEntry.Pruned).
	Pruned bool
}

// Close removes the scratch repository, the pack with it.
func (b *Built) Close() error { return os.RemoveAll(b.dir) }

// Entry is the merged pack's entry once stored as id.
func (b *Built) Entry(id string) *repo.PackEntry {
	return &repo.PackEntry{ID: id, Size: b.Size, Objects: b.Objects, Covers: b.Covers, Pruned: b.Pruned}
}

// Build merges st's live packs, fetched with get (which opens sealed
// packs), in a scratch bare repository: it checks that every ref's objects
// are there, then runs git repack. The caller stores the pack and swaps it
// in with repo.ReplacePacks.
func Build(ctx context.Context, name string, st *repo.State, get func(context.Context, string, io.Writer) error, o Options) (*Built, error) {
	o = o.withDefaults()
	dir, err := os.MkdirTemp(o.TempDir, "0g-repack-*")
	if err != nil {
		return nil, err
	}
	b := &Built{dir: dir}
	fail := func(err error) (*Built, error) { b.Close(); return nil, err }
	g, err := gitx.InitBare(filepath.Join(dir, "repo.git"), o.Log)
	if err != nil {
		return fail(err)
	}
	for _, p := range st.Packs {
		fmt.Fprintf(o.Log, "repack %s: downloading pack %.12s (%d objects)\n", name, p.ID, p.Objects)
		if err := download(ctx, get, g, dir, p.ID); err != nil {
			return fail(err)
		}
	}
	// The scratch repository's refs are numbered, not named after the
	// repository's: only what they reach matters, and refs/heads/topic
	// beside refs/heads/topic/sub cannot both exist in git (#41).
	refs := map[string]string{}
	names := slices.Sorted(maps.Keys(st.Refs))
	for i, n := range names {
		refs[fmt.Sprintf("refs/0g/%d", i)] = st.Refs[n].OID
	}
	if len(refs) > 0 {
		for _, n := range names {
			if oid := st.Refs[n].OID; !g.Has(oid) {
				return fail(fmt.Errorf("repack %s: %s names %s, which is in no pack", name, n, oid))
			}
		}
		if err := g.SetRefs(refs); err != nil {
			return fail(fmt.Errorf("repack %s: could not write the refs in its scratch repository: %w", name, err))
		}
	}
	if err := g.CheckConnected(); err != nil {
		return fail(fmt.Errorf("repack %s: objects missing, refusing to repack: %w", name, err))
	}
	if err := g.Repack(!o.Prune); err != nil {
		return fail(err)
	}
	packs, err := g.Packs()
	if err != nil {
		return fail(err)
	}
	switch len(packs) {
	case 0:
		// Nothing reachable is left only when no ref names anything:
		// with refs, no pack means the pack was not found, and swapping
		// in nothing would retire every live pack (#40).
		if len(refs) > 0 {
			return fail(fmt.Errorf("repack %s: git left no pack, but %d refs name objects: refusing to repack", name, len(refs)))
		}
		return b, nil
	case 1:
	default:
		return fail(fmt.Errorf("repack %s: git left %d packs, want 1", name, len(packs)))
	}
	if b.Objects, err = gitx.PackCount(packs[0]); err != nil {
		return fail(err)
	}
	fi, err := os.Stat(packs[0])
	if err != nil {
		return fail(err)
	}
	b.Path, b.Size = packs[0], fi.Size()
	seen := map[string]bool{}
	b.Pruned = o.Prune
	for _, m := range st.Packs {
		b.Pruned = b.Pruned || m.Pruned
		for _, l := range m.Leaves() {
			if !seen[l] {
				seen[l] = true
				b.Covers = append(b.Covers, l)
			}
		}
	}
	return b, nil
}

func download(ctx context.Context, get func(context.Context, string, io.Writer) error, g *gitx.Git, dir, id string) error {
	f, err := os.CreateTemp(dir, "in-*.pack")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := get(ctx, id, f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return g.IndexPack(f.Name())
}

// SweepResult reports a sweep.
type SweepResult struct {
	Deleted, NotOurs, Revived, Waiting int
}

// Sweep deletes r's retired packs older than the grace period. A pack that
// is live again (in this or another repository: the store dedups identical
// content) is only forgotten. A pack the caller cannot delete, because
// another address uploaded it, is forgotten and left to its uploader.
func Sweep(ctx context.Context, r *repo.Repo, o Options) (SweepResult, error) {
	o = o.withDefaults()
	var res SweepResult
	var done []string
	// Records of packs already dealt with are forgotten even when a later
	// one fails, so a retry does not delete them twice.
	defer func() {
		if len(done) > 0 {
			if ferr := r.Forget(context.WithoutCancel(ctx), done...); ferr != nil {
				fmt.Fprintf(o.Log, "sweep %s: forgetting %d retired pack(s): %v\n", r.Name, len(done), ferr)
			}
		}
	}()
	st, err := r.Load(ctx)
	if err != nil {
		return res, err
	}
	cutoff := o.Now().Add(-o.Grace).Unix()
	for _, t := range st.Retired {
		if t.Time > cutoff {
			res.Waiting++
			continue
		}
		live, err := repo.PackInUse(ctx, r.KV, t.ID)
		if err != nil {
			return res, err
		}
		switch {
		case live:
			res.Revived++
		default:
			err := r.Blobs.Delete(ctx, t.ID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				res.NotOurs++
				fmt.Fprintf(o.Log, "sweep %s: pack %.12s is not ours to delete (or already gone); its uploader may delete it\n", r.Name, t.ID)
			case err != nil:
				return res, err
			default:
				res.Deleted++
			}
		}
		done = append(done, t.ID)
	}
	return res, nil
}

// Package packsync brings a local git object store up to date with a
// repository's live packs. The git-remote-0g helper uses it to fetch into a
// clone, and the gateway to keep its mirrors current.
//
// A seen file records the pushed packs whose objects the local store holds:
// a pack downloaded (with every pack it covers, if repacked without
// pruning) or pushed from there. A repacked pack whose covered packs are all seen is not downloaded.
package packsync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/repo"
)

// Getter downloads a pack by id.
type Getter func(ctx context.Context, id string, w io.Writer) error

// Sync downloads into g every pack of packs the seen file does not cover.
// Downloads go through dir (a scratch directory). logf, if set, reports each
// download.
func Sync(ctx context.Context, g *gitx.Git, dir, seenFile string, packs []repo.PackEntry, get Getter, logf func(string, ...any)) error {
	seen := ReadSet(seenFile)
	for _, p := range packs {
		if seen[p.ID] {
			continue
		}
		if Covered(p, seen) {
			if err := Mark(seenFile, seen, p.ID); err != nil {
				return err
			}
			continue
		}
		if logf != nil {
			logf("downloading pack %.12s (%d objects, %d bytes)", p.ID, p.Objects, p.Size)
		}
		if err := fetchOne(ctx, g, dir, p.ID, get); err != nil {
			return err
		}
		// Having a merged pack stands for having the packs it covers,
		// unless pruning dropped some of their objects: then only for
		// itself, so that a covered pack live again is fetched.
		done := []string{p.ID}
		if !p.Pruned {
			done = append(done, p.Covers...)
		}
		if err := Mark(seenFile, seen, done...); err != nil {
			return err
		}
	}
	return nil
}

// Resync downloads every pack of packs, whatever the seen file says, and
// marks each as seen by itself only. It is the way out when objects are
// missing after Sync: the seen file trusted a pruned pack's coverage
// (written before packs were marked Pruned, or by an older client).
func Resync(ctx context.Context, g *gitx.Git, dir, seenFile string, packs []repo.PackEntry, get Getter, logf func(string, ...any)) error {
	for _, p := range packs {
		if logf != nil {
			logf("downloading pack %.12s again (%d objects, %d bytes)", p.ID, p.Objects, p.Size)
		}
		if err := fetchOne(ctx, g, dir, p.ID, get); err != nil {
			return err
		}
	}
	// Start the seen file over: what it said is what failed.
	if err := os.Remove(seenFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	ids := make([]string, len(packs))
	for i, p := range packs {
		ids[i] = p.ID
	}
	return Mark(seenFile, nil, ids...)
}

// Covered reports whether a repacked pack holds nothing beyond the seen
// packs.
func Covered(p repo.PackEntry, seen map[string]bool) bool {
	if len(p.Covers) == 0 {
		return false
	}
	for _, id := range p.Covers {
		if !seen[id] {
			return false
		}
	}
	return true
}

func fetchOne(ctx context.Context, g *gitx.Git, dir, id string, get Getter) error {
	f, err := os.CreateTemp(dir, "fetch-*.pack")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := get(ctx, id, f); err != nil {
		f.Close()
		return fmt.Errorf("pack %.12s: %w", id, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	return g.IndexPack(f.Name())
}

// ReadSet reads a seen file; missing is empty.
func ReadSet(path string) map[string]bool {
	set := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return set
	}
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			set[l] = true
		}
	}
	return set
}

// Mark records ids as seen, in the file and in seen (which may be nil).
func Mark(path string, seen map[string]bool, ids ...string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if seen != nil {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		if _, err := fmt.Fprintln(f, id); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

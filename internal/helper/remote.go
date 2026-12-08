package helper

import (
	"context"
	"io"

	"github.com/0gfoundation/0github/internal/repo"
)

// Remote is where a repository lives, as the helper needs it: straight on
// the store (Direct), or behind a gateway that enforces permissions.
type Remote interface {
	// Name is the repository's name.
	Name() string
	Load(ctx context.Context) (*repo.State, error)
	GetPack(ctx context.Context, id string, w io.Writer) error
	// Push stores pack (nil when the push carries no new objects) and
	// applies the updates, refused ones included in the results; gen is the
	// prune generation the pusher listed at. It returns the stored pack, if
	// the push recorded one.
	Push(ctx context.Context, gen uint64, pack *PackFile, updates []repo.RefUpdate) ([]repo.Result, *repo.PackEntry, error)
}

// PackFile is a pack built for a push.
type PackFile struct {
	Path    string
	Size    int64
	Objects uint32
	SHA256  string
}

// Direct is a repository on a store the caller writes itself.
type Direct struct{ Repo *repo.Repo }

func (d Direct) Name() string { return d.Repo.Name }

func (d Direct) Load(ctx context.Context) (*repo.State, error) { return d.Repo.Load(ctx) }

func (d Direct) GetPack(ctx context.Context, id string, w io.Writer) error {
	return d.Repo.Blobs.Get(ctx, id, w)
}

func (d Direct) Push(ctx context.Context, gen uint64, pack *PackFile, updates []repo.RefUpdate) ([]repo.Result, *repo.PackEntry, error) {
	var entry *repo.PackEntry
	if pack != nil {
		id, err := d.Repo.Blobs.Put(ctx, pack.Path)
		if err != nil {
			return nil, nil, err
		}
		entry = &repo.PackEntry{ID: id, Size: pack.Size, Objects: pack.Objects, SHA256: pack.SHA256}
	}
	res, err := d.Repo.Push(ctx, gen, entry, updates)
	return res, entry, err
}

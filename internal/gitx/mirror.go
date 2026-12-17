package gitx

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const mirrorTipsFile = "0g-connected-tips"

type mirrorTips struct {
	Tips  []string
	Packs []string
}

// MirrorConnected checks the wanted history in an isolated gateway mirror.
// Only prior successful checks with all their indexes still usable may
// serve as cutoffs. Legacy refs and their pack list are left untouched.
func (g *Git) MirrorConnected(tips []string, logf func(string, ...any)) error {
	if len(tips) == 0 {
		return nil
	}
	if !g.Isolated || g.Dir == "" {
		return errors.New("mirror connectivity requires an isolated repository")
	}
	packs, err := g.Packs()
	if err != nil {
		return err
	}
	var indexed []string
	for _, pack := range packs {
		ok, err := g.mirrorIndex(pack, logf)
		if err != nil {
			return err
		}
		if ok {
			indexed = append(indexed, filepath.Base(pack))
		}
	}

	path := filepath.Join(g.Dir, mirrorTipsFile)
	var prev mirrorTips
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &prev)
	}
	if err != nil {
		if logf != nil && !errors.Is(err, fs.ErrNotExist) {
			logf("reading mirror connectivity cache %s: %v", path, err)
		}
		prev = mirrorTips{}
	}
	bases := prev.Tips
	if len(prev.Packs) == 0 {
		bases = nil
	}
	for _, pack := range prev.Packs {
		if _, ok := slices.BinarySearch(indexed, pack); !ok {
			bases = nil
			break
		}
	}
	if err := g.connectedTo(tips, bases); err != nil {
		if len(bases) == 0 {
			return err
		}
		// If a cached tip is itself gone, check without the stale cutoff.
		if err := g.connectedTo(tips, nil); err != nil {
			return err
		}
	}

	tips = slices.Clone(tips)
	slices.Sort(tips)
	tips = slices.Compact(tips)
	if len(indexed) > 0 && (!slices.Equal(tips, prev.Tips) || !slices.Equal(indexed, prev.Packs)) {
		b, err := json.Marshal(mirrorTips{Tips: tips, Packs: indexed})
		if err == nil {
			err = os.WriteFile(path, b, 0o644)
		}
		if err != nil && logf != nil {
			logf("writing mirror connectivity cache %s: %v", path, err)
		}
	}
	return nil
}

// mirrorIndex rebuilds a damaged index from its local pack when possible.
// Without a usable index the pack cannot vouch for a cached tip; a full
// walk can still use a live repack that superseded it.
func (g *Git) mirrorIndex(pack string, logf func(string, ...any)) (bool, error) {
	idx := strings.TrimSuffix(pack, ".pack") + ".idx"
	sum, err := mirrorPackChecksum(pack)
	if err != nil {
		return false, discardMirrorIndex(idx, err, logf)
	}
	err = verifyPackIndex(idx, sum)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if logf != nil {
		logf("mirror index %s: %v; reindexing", idx, err)
	}
	if err = g.IndexPack(pack); err == nil {
		err = verifyPackIndex(idx, sum)
	}
	if err == nil {
		return true, nil
	}
	return false, discardMirrorIndex(idx, fmt.Errorf("reindex failed: %w", err), logf)
}

func discardMirrorIndex(idx string, cause error, logf func(string, ...any)) error {
	if err := os.Remove(idx); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("discard mirror index %s (%v): %w", idx, cause, err)
	}
	if logf != nil {
		logf("discarded mirror index %s: %v", idx, cause)
	}
	return nil
}

// Check the pack's trailer against its name before using or rebuilding
// its index. Reading the trailer does not require hashing the pack.
func mirrorPackChecksum(pack string) ([]byte, error) {
	name := filepath.Base(pack)
	id, ok := strings.CutPrefix(strings.TrimSuffix(name, ".pack"), "pack-")
	if !ok || (len(id) != 2*sha1.Size && len(id) != 2*sha256.Size) {
		return nil, fmt.Errorf("invalid pack name %s", name)
	}
	sum, err := hex.DecodeString(id)
	if err != nil {
		return nil, fmt.Errorf("invalid pack name %s: %w", name, err)
	}
	f, err := os.Open(pack)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := int64(len(sum))
	if fi.Size() < 12+size {
		return nil, errors.New("truncated pack")
	}
	trailer := make([]byte, len(sum))
	if _, err := f.ReadAt(trailer, fi.Size()-size); err != nil {
		return nil, err
	}
	if !bytes.Equal(sum, trailer) {
		return nil, errors.New("pack checksum trailer does not match its filename")
	}
	return sum, nil
}

// Verify both index checksums, even when its size and mtime match.
func verifyPackIndex(idx string, sum []byte) error {
	f, err := os.Open(idx)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := int64(len(sum))
	if !fi.Mode().IsRegular() || fi.Size() < 256*4+2*size {
		return errors.New("truncated or non-regular pack index")
	}
	trailer := make([]byte, 2*len(sum))
	if _, err := f.ReadAt(trailer, fi.Size()-2*size); err != nil {
		return err
	}
	if !bytes.Equal(trailer[:len(sum)], sum) {
		return errors.New("index belongs to a different pack")
	}
	var h hash.Hash
	if len(sum) == sha256.Size {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	if _, err := io.CopyN(h, f, fi.Size()-size); err != nil {
		return err
	}
	if !bytes.Equal(trailer[len(sum):], h.Sum(nil)) {
		return errors.New("bad pack index checksum")
	}
	return nil
}

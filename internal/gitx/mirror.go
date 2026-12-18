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
	"sync/atomic"
	"time"
)

const (
	mirrorTipsFile = "0g-connected-tips"
	// mirrorIndexCacheFile records the indexes verified in full, with the
	// file metadata each had then (issue #99).
	mirrorIndexCacheFile = "0g-verified-indexes"
)

// A cached verification is reused for at most indexVerifyMaxAge, so
// corruption that leaves an index's metadata unchanged goes unseen at most
// that long. A file changed less than indexRacyWindow before it was
// verified could change again within the same timestamp tick without a
// new ctime, so such a verification is not reused.
var (
	indexVerifyMaxAge = 24 * time.Hour
	indexRacyWindow   = 2 * time.Second
	indexHashes       atomic.Int64 // full index hashes, for tests
)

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
	cache := loadIndexCache(g.Dir, logf)
	var indexed []string
	for _, pack := range packs {
		ok, err := g.mirrorIndex(pack, cache, logf)
		if err != nil {
			return err
		}
		if ok {
			indexed = append(indexed, filepath.Base(pack))
		}
	}
	cache.save(logf)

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
			err = writeFileAtomic(path, b)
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
func (g *Git) mirrorIndex(pack string, cache *indexCache, logf func(string, ...any)) (bool, error) {
	idx := strings.TrimSuffix(pack, ".pack") + ".idx"
	sum, err := mirrorPackChecksum(pack)
	if err != nil {
		cache.forget(idx)
		return false, discardMirrorIndex(idx, err, logf)
	}
	err = verifyPackIndex(idx, sum, cache)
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
		err = verifyPackIndex(idx, sum, cache)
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

// verifyPackIndex checks that idx belongs to the pack whose checksum is
// sum, and verifies the index's own checksum. The trailer is always read
// and compared. Only the full hash is skipped, when cache holds a
// successful verification of the same file (device and inode) with the
// same size, mtime and ctime, made at least indexRacyWindow after the
// file's last change and less than indexVerifyMaxAge ago. Size and mtime
// alone would not do: a same-size edit can put the mtime back, but any
// change through the filesystem, including that, updates the ctime.
//
// Corruption that leaves all of this metadata unchanged (bits flipped on
// the disk, a write beneath the filesystem) is not seen on the cached
// path: the next full verification, at most indexVerifyMaxAge later,
// catches it. Without reliable metadata (stat fails, or a platform where
// statStamp has none) the hash always runs, as it does for a nil cache.
func verifyPackIndex(idx string, sum []byte, cache *indexCache) error {
	err := checkPackIndex(idx, sum, cache, time.Now())
	if err != nil {
		cache.forget(idx)
	}
	return err
}

// checkPackIndex verifies idx, taking now as the time of its stat.
func checkPackIndex(idx string, sum []byte, cache *indexCache, now time.Time) error {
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
	stamp, stamped := statStamp(fi)
	if stamped && cache.verified(idx, sum, stamp, now) {
		return nil
	}
	var h hash.Hash
	if len(sum) == sha256.Size {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	indexHashes.Add(1)
	if _, err := io.CopyN(h, f, fi.Size()-size); err != nil {
		return err
	}
	if !bytes.Equal(trailer[len(sum):], h.Sum(nil)) {
		return errors.New("bad pack index checksum")
	}
	if stamped {
		cache.record(idx, sum, stamp, now)
	} else {
		cache.forget(idx)
	}
	return nil
}

// indexStamp is an index file's identity and change metadata.
type indexStamp struct {
	Dev, Ino           uint64
	Size, Mtime, Ctime int64 // times in ns
}

type indexEntry struct {
	Pack     string // hex checksum of the pack the index belongs to
	Stamp    indexStamp
	Verified int64 // UnixNano just before the verified file's stat
}

// indexCache holds a mirror's fully verified indexes, by file name.
// Mirror checks run under the repository's lock, so it is not shared.
type indexCache struct {
	path    string
	entries map[string]indexEntry
	seen    map[string]bool
	dirty   bool
}

func loadIndexCache(dir string, logf func(string, ...any)) *indexCache {
	c := &indexCache{
		path:    filepath.Join(dir, mirrorIndexCacheFile),
		entries: map[string]indexEntry{},
		seen:    map[string]bool{},
	}
	b, err := os.ReadFile(c.path)
	if err == nil {
		err = json.Unmarshal(b, &c.entries)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			if logf != nil {
				logf("reading mirror index cache %s: %v", c.path, err)
			}
			c.dirty = true
		}
		c.entries = map[string]indexEntry{}
	}
	if c.entries == nil { // the file held JSON null
		c.entries = map[string]indexEntry{}
		c.dirty = true
	}
	return c
}

// verified reports whether a reusable verification of idx is cached.
func (c *indexCache) verified(idx string, sum []byte, st indexStamp, now time.Time) bool {
	if c == nil {
		return false
	}
	name := filepath.Base(idx)
	c.seen[name] = true
	e, ok := c.entries[name]
	if !ok || e.Pack != hex.EncodeToString(sum) || e.Stamp != st {
		return false
	}
	age := now.UnixNano() - e.Verified
	return age >= 0 && age < int64(indexVerifyMaxAge) &&
		e.Verified-st.Ctime >= int64(indexRacyWindow)
}

func (c *indexCache) record(idx string, sum []byte, st indexStamp, now time.Time) {
	if c == nil {
		return
	}
	name := filepath.Base(idx)
	c.seen[name] = true
	c.entries[name] = indexEntry{Pack: hex.EncodeToString(sum), Stamp: st, Verified: now.UnixNano()}
	c.dirty = true
}

func (c *indexCache) forget(idx string) {
	if c == nil {
		return
	}
	name := filepath.Base(idx)
	if _, ok := c.entries[name]; ok {
		delete(c.entries, name)
		c.dirty = true
	}
}

// save writes the cache back if it changed, dropping the indexes this
// check did not see.
func (c *indexCache) save(logf func(string, ...any)) {
	for name := range c.entries {
		if !c.seen[name] {
			delete(c.entries, name)
			c.dirty = true
		}
	}
	if !c.dirty {
		return
	}
	var err error
	if len(c.entries) == 0 {
		if err = os.Remove(c.path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var b []byte
		if b, err = json.Marshal(c.entries); err == nil {
			err = writeFileAtomic(c.path, b)
		}
	}
	if err != nil && logf != nil {
		logf("writing mirror index cache %s: %v", c.path, err)
	}
	c.dirty = false
}

// writeFileAtomic replaces path with b through a temporary file in the
// same directory, so an interrupted write leaves the previous file whole.
func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".0g-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(0o644 &^ umask())
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

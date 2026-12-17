//go:build linux

package gitx

import (
	"io/fs"
	"syscall"
)

// statStamp reports a file's identity and change metadata, when known.
func statStamp(fi fs.FileInfo) (indexStamp, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return indexStamp{}, false
	}
	return indexStamp{
		Dev:   uint64(st.Dev),
		Ino:   uint64(st.Ino),
		Size:  st.Size,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
	}, true
}

//go:build !linux && !darwin

package gitx

import "io/fs"

// statStamp reports no metadata on other platforms: every index is
// verified in full there.
func statStamp(fs.FileInfo) (indexStamp, bool) { return indexStamp{}, false }

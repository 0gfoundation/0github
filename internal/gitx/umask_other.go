//go:build !unix

package gitx

import "io/fs"

func umask() fs.FileMode { return 0o022 }

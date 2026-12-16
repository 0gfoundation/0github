//go:build unix

package gitx

import (
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var umaskMu sync.Mutex

// umask is the process's file mode creation mask: from /proc where there
// is one, else read by setting it (to the most restrictive mask, so a file
// another goroutine creates meanwhile gets no more than it should) and
// putting it back.
func umask() fs.FileMode {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "Umask:"); ok {
				if n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32); err == nil {
					return fs.FileMode(n)
				}
			}
		}
	}
	umaskMu.Lock()
	defer umaskMu.Unlock()
	old := syscall.Umask(0o777)
	syscall.Umask(old)
	return fs.FileMode(old)
}

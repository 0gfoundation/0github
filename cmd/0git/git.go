package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const usage = `0git: git for 0github. Every git command works (0git commit, 0git push, ...),
and 0git clone <namespace>/<repository> clones from 0github. Its own commands:

  0git login [-gateway <url>] [namespace]   connect this computer (once): approve it in your browser
  0git repo create [-private] 0g://<ns>/<name>
  0git repo show | grant | protect | unprotect ...
  0git org create | show | add | remove | link | maintenance ...
  0git repack ...                            repack repositories
  0git version

Pushing and cloning 0g:// URLs needs git-remote-0g on your PATH too.
`

// runGit runs git with args, as this process: what 0git is not, git is.
// `clone <ns>/<repo>` becomes `clone 0g://<ns>/<repo>`.
func runGit(args []string) error {
	git, err := exec.LookPath("git")
	if err != nil {
		return errors.New("git is not installed (or not on your PATH): 0git runs it for everything but its own commands")
	}
	argv := append([]string{"git"}, gitArgs(args)...)
	if err := syscall.Exec(git, argv, os.Environ()); err != nil {
		return fmt.Errorf("run git: %w", err)
	}
	return nil
}

// gitArgs is args with a clone's <ns>/<repo> made a 0g:// URL.
func gitArgs(args []string) []string {
	if i, dir := subcommand(args); i < len(args) && args[i] == "clone" {
		return append(append(args[:i:i], "clone"), cloneArgs(args[i+1:], dir)...)
	}
	return args
}

// globalValueFlags are git's own options, before its subcommand, that take
// the next argument as their value.
var globalValueFlags = map[string]bool{"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
	"--namespace": true, "--super-prefix": true, "--config-env": true, "--list-cmds": true, "--attr-source": true}

// subcommand finds git's subcommand among args, past git's own options
// (0git -C dir clone ns/repo, #44): its index (len(args) if none), and the
// directory the -C options move to ("" for none).
func subcommand(args []string) (int, string) {
	dir := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" && i+1 < len(args):
			dir = chdir(dir, args[i+1])
			i++
		case globalValueFlags[a]:
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return i, dir
		}
	}
	return len(args), dir
}

// chdir is where git is after -C p from dir ("" for the working
// directory): as git's own chdir, physical, so a symlink's .. is its
// target's parent (#44), in -C link/.. as in -C link -C ... An empty p
// leaves it.
func chdir(dir, p string) string {
	if p == "" {
		return dir
	}
	base := "/"
	if !filepath.IsAbs(p) {
		if base = dir; base == "" {
			base, _ = os.Getwd()
		}
	}
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	return physical(base, p)
}

// physical resolves p from the physical directory base one component at a
// time, as the kernel does: a symlink is followed before a later ".."
// applies (filepath.Join would cancel link/.. unread). A component that
// does not exist ends it: the rest is joined as written.
func physical(base, p string) string {
	cur := base
	parts := strings.Split(p, "/")
	for i, c := range parts {
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if err != nil {
			return filepath.Join(append([]string{cur}, parts[i:]...)...)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(next)
			if err != nil {
				return filepath.Join(append([]string{cur}, parts[i:]...)...)
			}
			next = real
		}
		cur = next
	}
	return cur
}

// cloneShortValue are git clone's one-letter options taking a value, which
// may be bundled (-qb main, or -bmain).
const cloneShortValue = "bocuj"

// cloneValueFlags are git clone's options that take the next argument as
// their value.
var cloneValueFlags = map[string]bool{"-b": true, "--branch": true, "--revision": true, "-o": true, "--origin": true, "-c": true,
	"--config": true, "--depth": true, "--reference": true, "--reference-if-able": true, "--separate-git-dir": true,
	"-u": true, "--upload-pack": true, "--template": true, "--shallow-since": true, "--shallow-exclude": true,
	"--filter": true, "-j": true, "--jobs": true, "--server-option": true, "--bundle-uri": true, "--ref-format": true}

var shortRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// cloneArgs makes the repository argument of git clone a 0g:// URL when it
// is <ns>/<repo> and no such local path exists (in dir, where -C moved
// git, if set).
func cloneArgs(args []string, dir string) []string {
	out := append([]string(nil), args...)
	for i := 0; i < len(out); i++ {
		a := out[i]
		if a == "--" {
			if i+1 < len(out) {
				out[i+1] = shortURL(out[i+1], dir)
			}
			return out
		}
		if strings.HasPrefix(a, "-") {
			if cloneValueFlags[a] {
				i++
			} else if !strings.HasPrefix(a, "--") {
				// Bundled short options: a value-taking letter takes
				// the rest of the word, or the next argument if last.
				for j := 1; j < len(a); j++ {
					if strings.IndexByte(cloneShortValue, a[j]) >= 0 {
						if j == len(a)-1 {
							i++
						}
						break
					}
				}
			}
			continue
		}
		out[i] = shortURL(a, dir)
		return out
	}
	return out
}

func shortURL(a, dir string) string {
	if !shortRepo.MatchString(a) {
		return a
	}
	// A local repository git would clone: the path, or the path with
	// .git, as git looks for it.
	for _, p := range []string{a, a + ".git"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			return a
		}
	}
	return "0g://" + strings.TrimSuffix(a, ".git")
}

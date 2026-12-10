package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	if len(args) > 0 && args[0] == "clone" {
		args = append([]string{"clone"}, cloneArgs(args[1:])...)
	}
	argv := append([]string{"git"}, args...)
	if err := syscall.Exec(git, argv, os.Environ()); err != nil {
		return fmt.Errorf("run git: %w", err)
	}
	return nil
}

// cloneValueFlags are git clone's options that take the next argument as
// their value.
var cloneValueFlags = map[string]bool{"-b": true, "--branch": true, "-o": true, "--origin": true, "-c": true,
	"--config": true, "--depth": true, "--reference": true, "--reference-if-able": true, "--separate-git-dir": true,
	"-u": true, "--upload-pack": true, "--template": true, "--shallow-since": true, "--shallow-exclude": true,
	"--filter": true, "-j": true, "--jobs": true, "--server-option": true, "--bundle-uri": true, "--ref-format": true}

var shortRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// cloneArgs makes the repository argument of git clone a 0g:// URL when it
// is <ns>/<repo> and no such local path exists.
func cloneArgs(args []string) []string {
	out := append([]string(nil), args...)
	for i := 0; i < len(out); i++ {
		a := out[i]
		if a == "--" {
			if i+1 < len(out) {
				out[i+1] = shortURL(out[i+1])
			}
			return out
		}
		if strings.HasPrefix(a, "-") {
			if cloneValueFlags[a] {
				i++
			}
			continue
		}
		out[i] = shortURL(a)
		return out
	}
	return out
}

func shortURL(a string) string {
	if !shortRepo.MatchString(a) {
		return a
	}
	if _, err := os.Stat(a); err == nil {
		return a
	}
	return "0g://" + strings.TrimSuffix(a, ".git")
}

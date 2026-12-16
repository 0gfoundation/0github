package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCloneArgs(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	os.Chdir(dir)
	os.MkdirAll(filepath.Join("local", "repo"), 0o755)
	for _, c := range []struct{ in, want []string }{
		{[]string{"ming/0gfirst"}, []string{"0g://ming/0gfirst"}},
		{[]string{"ming/0gfirst.git", "dir"}, []string{"0g://ming/0gfirst", "dir"}},
		{[]string{"-b", "feature/x", "ming/app"}, []string{"-b", "feature/x", "0g://ming/app"}},
		{[]string{"--depth=1", "ming/app"}, []string{"--depth=1", "0g://ming/app"}},
		{[]string{"--", "ming/app"}, []string{"--", "0g://ming/app"}},
		{[]string{"0g://ming/app"}, []string{"0g://ming/app"}},
		{[]string{"https://github.com/a/b"}, []string{"https://github.com/a/b"}},
		{[]string{"local/repo"}, []string{"local/repo"}},
		{[]string{"../x/y"}, []string{"../x/y"}},
	} {
		if got := cloneArgs(c.in, ""); !slices.Equal(got, c.want) {
			t.Errorf("cloneArgs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Issue #44: the shorthand is expanded past git's own options (-C, -c,
// --git-dir...) and clone's --revision; a local path is looked for where
// -C moves git.
func TestGitArgs(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "work", "local", "repo"), 0o755)
	for _, c := range []struct{ in, want []string }{
		{[]string{"clone", "ns/repo"}, []string{"clone", "0g://ns/repo"}},
		{[]string{"-C", dir, "clone", "ns/repo"}, []string{"-C", dir, "clone", "0g://ns/repo"}},
		{[]string{"-c", "core.x=y", "--git-dir", "/g", "--no-pager", "clone", "ns/repo", "d"}, []string{"-c", "core.x=y", "--git-dir", "/g", "--no-pager", "clone", "0g://ns/repo", "d"}},
		{[]string{"clone", "--revision", "0123abcd", "ns/repo"}, []string{"clone", "--revision", "0123abcd", "0g://ns/repo"}},
		{[]string{"-C", dir, "-C", "work", "clone", "local/repo"}, []string{"-C", dir, "-C", "work", "clone", "local/repo"}},
		{[]string{"-C", dir, "clone", "local/repo"}, []string{"-C", dir, "clone", "0g://local/repo"}},
		{[]string{"log", "ns/repo"}, []string{"log", "ns/repo"}},
		{[]string{"-C", dir}, []string{"-C", dir}},
	} {
		if got := gitArgs(c.in); !slices.Equal(got, c.want) {
			t.Errorf("gitArgs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

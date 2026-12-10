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
		if got := cloneArgs(c.in); !slices.Equal(got, c.want) {
			t.Errorf("cloneArgs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

package gateway

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0gfoundation/0github/internal/repo"
)

func (r *rig) get(path string) (int, http.Header, string) {
	r.t.Helper()
	resp, err := http.Get(r.srv.URL + path)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func (r *rig) page(path string, want ...string) string {
	r.t.Helper()
	code, _, body := r.get(path)
	if code != http.StatusOK {
		r.t.Fatalf("GET %s: %d\n%s", path, code, body)
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			r.t.Fatalf("GET %s: missing %q in\n%s", path, w, body)
		}
	}
	return body
}

// seed pushes a small repository: a README with hostile markdown, a source
// tree, a binary, and a branch whose name has a slash.
func seed(t *testing.T) (*rig, string) {
	r := newRig(t)
	ctx := context.Background()
	if err := r.alice.Create(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(r.src, "src"), 0o755)
	os.WriteFile(filepath.Join(r.src, "README.md"), []byte("# Hello 0G\n\nSome **bold** text.\n\n<script>alert(1)</script>\n\n[click](javascript:alert(2))\n"), 0o644)
	os.WriteFile(filepath.Join(r.src, "src", "main.go"), []byte("package main\n\n// <b>not bold</b>\nfunc main() {}\n"), 0o644)
	os.WriteFile(filepath.Join(r.src, "logo.bin"), []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 0o644)
	r.git("add", ".")
	r.git("commit", "-qm", "first commit")
	c1 := r.git("rev-parse", "HEAD")
	if got := r.push(r.alice, r.pack([]string{c1}, nil), repo.RefUpdate{Name: "refs/heads/main", New: c1}); got != "" {
		t.Fatal(got)
	}
	c2 := r.commit("src/feature.go", "package main\n\nvar feature = true\n")
	if got := r.push(r.alice, r.pack([]string{c2}, []string{c1}), repo.RefUpdate{Name: "refs/heads/feature/x", New: c2}); got != "" {
		t.Fatal(got)
	}
	return r, c2
}

func TestUIPages(t *testing.T) {
	r, c2 := seed(t)

	r.page("/", `href="/alice/app"`, "</svg>main</span>")
	r.page("/alice", `href="/alice/app"`)

	home := r.page("/alice/app", "<h1>Hello 0G</h1>", "<strong>bold</strong>", "README.md", ">src<", "logo.bin", "0git clone alice/app", "git clone 0g://alice/app")
	for _, bad := range []string{"<script>alert", "javascript:alert"} {
		if strings.Contains(home, bad) {
			t.Fatalf("README rendered %q", bad)
		}
	}

	// A branch with a slash resolves, and so does a path below it.
	r.page("/alice/app/-/tree/feature/x/src", "feature.go", "main.go")
	r.page("/alice/app/-/tree/"+c2, "README.md")

	// File content is escaped, and numbered.
	blob := r.page("/alice/app/-/blob/main/src/main.go", "&lt;b&gt;not bold&lt;/b&gt;", `id="L3"`)
	if strings.Contains(blob, "<b>not bold</b>") {
		t.Fatal("file content not escaped")
	}
	r.page("/alice/app/-/blob/main/logo.bin", "Binary file not shown")
	r.page("/alice/app/-/blob/main/README.md?plain=1", "&lt;script&gt;alert(1)&lt;/script&gt;")

	// Raw files are never HTML on the gateway's origin.
	_, h, body := r.get("/alice/app/-/raw/main/README.md")
	if !strings.HasPrefix(h.Get("Content-Type"), "text/plain") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(body, "<script>") {
		t.Fatalf("raw README: %v\n%s", h, body)
	}
	_, h, _ = r.get("/alice/app/-/raw/main/logo.bin")
	if h.Get("Content-Type") != "application/octet-stream" || !strings.Contains(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("raw binary headers: %v", h)
	}

	r.page("/alice/app/-/commits/feature/x", "first commit", "edit src/feature.go"[5:], "Browse files")
	r.page("/alice/app/-/commits/main/src/main.go", "first commit")
	r.page("/alice/app/-/commit/"+c2, "src/feature.go", `class="add"`, "&#43;var feature = true")
	r.page("/alice/app/-/refs", "feature/x", "main", "</svg>verified</span>", "default")
}

func TestUINotFound(t *testing.T) {
	r, _ := seed(t)
	for _, p := range []string{
		"/nobody/nothing",
		"/alice/app/-/tree/no-such-branch",
		"/alice/app/-/tree/main/../../etc",
		"/alice/app/-/tree/main/src/main.go", // a file, not a directory
		"/alice/app/-/blob/main/src",         // a directory, not a file
		"/alice/app/-/commit/deadbeef",
		"/alice/app/-/commit/" + strings.Repeat("a", 40),
		"/alice/app/-/nope/main",
	} {
		if code, _, _ := r.get(p); code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, code)
		}
	}
	// The API keeps its routes beside the UI's catch-all.
	if code, _, body := r.get("/v1/repos/alice/app"); code != http.StatusOK || !strings.Contains(body, `"refs"`) {
		t.Fatalf("API state: %d %s", code, body)
	}
}

func TestUIEmptyRepo(t *testing.T) {
	r := newRig(t)
	r.alice.Create(context.Background(), "public")
	r.page("/alice/app", "This repository is empty", "git remote add origin 0g://alice/app")
	r.page("/", "alice/app", "empty")
}

// The site serves an installer that names it, whatever its Host says.
func TestInstallScript(t *testing.T) {
	r := newRig(t)
	r.gw.PublicURL = "https://git.example.org"
	code, h, body := r.get("/install.sh")
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/x-shellscript") || !strings.Contains(body, "ZEROGIT_GATEWAY='https://git.example.org'") ||
		!strings.Contains(body, "curl -fsSL "+installerURL+" -o \"$script\"") || strings.Contains(body, "| sh") {
		t.Fatalf("install.sh: %d %v\n%s", code, h, body)
	}
	if got := safeSite("http://evil';rm -rf ~;'x"); strings.ContainsAny(got, "'; ~") {
		t.Fatalf("safeSite let through: %q", got)
	}
}

// Issue #32: the wrapper runs the installer only once it is downloaded
// whole, and fails when the download fails (piped into sh, it exited 0).
func TestInstallScriptRuns(t *testing.T) {
	r := newRig(t)
	r.gw.PublicURL = "https://git.example.org"
	_, _, body := r.get("/install.sh")
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "wrapper.sh")
	os.WriteFile(wrapper, []byte(body), 0o644)
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	marker := filepath.Join(dir, "ran")
	// curl serves an installer that records the site it was given, or
	// fails as curl -f does on an HTTP error.
	os.WriteFile(filepath.Join(bin, "curl"), []byte(`#!/bin/sh
[ -n "${CURL_FAIL:-}" ] && exit 22
while [ $# -gt 0 ]; do [ "$1" = -o ] && out="$2"; shift; done
printf 'echo "$ZEROGIT_GATEWAY" > `+marker+`\n' > "$out"
`), 0o755)
	run := func(env ...string) (string, error) {
		c := exec.Command("sh", wrapper)
		c.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + dir}, env...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(marker); strings.TrimSpace(string(b)) != "https://git.example.org" {
		t.Fatalf("installer not run with the site: %q", b)
	}
	os.Remove(marker)
	out, err := run("CURL_FAIL=1")
	if err == nil {
		t.Fatalf("a failed download exited 0:\n%s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("ran an installer it could not download")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "0git-install.*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

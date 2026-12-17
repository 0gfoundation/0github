// Package installer_test runs the repository's install.sh, and the wrapper a
// gateway serves, against fake curl, uname and sudo commands: no network,
// no root.
package installer_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const version = "v9.9.9"

// fixture is a release (archive and SHA256SUMS) in a directory, and a bin
// directory of fake commands for the installer to run.
type fixture struct {
	t        *testing.T
	release  string // what the fake curl serves, by file name
	bin      string
	home     string
	unusable string // a directory nothing can create (below a file)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, release: filepath.Join(root, "release"), bin: filepath.Join(root, "bin"), home: filepath.Join(root, "home")}
	for _, d := range []string{f.release, f.bin, f.home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	blocker := filepath.Join(root, "blocker")
	os.WriteFile(blocker, nil, 0o644)
	f.unusable = filepath.Join(blocker, "bin")

	name := "0git-" + version + "-linux-amd64"
	archive := filepath.Join(f.release, name+".tar.gz")
	out, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for _, p := range []string{"0git", "git-remote-0g"} {
		body := "#!/bin/sh\necho " + p + "\n"
		tw.WriteHeader(&tar.Header{Name: name + "/" + p, Mode: 0o755, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	out.Close()
	b, _ := os.ReadFile(archive)
	sum := sha256.Sum256(b)
	os.WriteFile(filepath.Join(f.release, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+name+".tar.gz\n"), 0o644)

	// curl: the latest release's URL for -w, else the named file, or 22
	// (HTTP error) for one the release lacks.
	f.script("curl", `out=""; url=""; w=""
while [ $# -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift ;;
	-w) w="$2"; shift ;;
	-*) ;;
	*) url="$1" ;;
	esac
	shift
done
[ -n "${CURL_FAIL:-}" ] && exit 22
if [ -n "$w" ]; then printf 'https://github.com/0gfoundation/0github/releases/tag/`+version+`'; exit 0; fi
src="`+f.release+`/${url##*/}"
[ -f "$src" ] || exit 22
if [ -n "$out" ] && [ "$out" != /dev/null ]; then cp "$src" "$out"; else cat "$src"; fi`)
	f.script("uname", `case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; esac`)
	return f
}

func (f *fixture) script(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// run runs script with sh, the fake commands first on PATH, and env.
func (f *fixture) run(script string, env ...string) (string, error) {
	c := exec.Command("sh", script)
	c.Env = append([]string{"PATH=" + f.bin + ":/usr/bin:/bin", "HOME=" + f.home, "TMPDIR=" + f.t.TempDir()}, env...)
	c.Stdin = nil                                      // no terminal: sudo cannot prompt
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // nor through /dev/tty
	out, err := c.CombinedOutput()
	return string(out), err
}

func installSh(t *testing.T) string {
	p, err := filepath.Abs("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func installed(t *testing.T, dir string) {
	t.Helper()
	for _, p := range []string{"0git", "git-remote-0g"} {
		fi, err := os.Stat(filepath.Join(dir, p))
		if err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s not installed in %s: %v", p, dir, err)
		}
	}
}

func TestInstallToInstallDir(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "mine")
	out, err := f.run(installSh(t), "INSTALL_DIR="+dir)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	installed(t, dir)
	if !strings.Contains(out, "Installed 0git and git-remote-0g "+version+" in "+dir) {
		t.Fatalf("output:\n%s", out)
	}
}

// Issue #105: the next steps recommend 0git login only for a site that
// pairs; a wallet-only site gets its git config, and a site not known
// either way makes login conditional.
func TestInstallNextSteps(t *testing.T) {
	const site = "https://git.example.org"
	login := "0git login -gateway " + site
	for _, c := range []struct {
		env        string
		want, lose []string
	}{
		{"ZEROGIT_LOGIN=yes", []string{login + "     # once per computer"}, []string{"zerog.walletKeyFile", "otherwise"}},
		{"ZEROGIT_LOGIN=no", []string{"git config --global zerog.gateway " + site, "zerog.walletKeyFile", "zerog.keyFile"}, []string{"0git login"}},
		{"ZEROGIT_LOGIN=", []string{login + "     # if the site offers browser sign-in", "setup steps on the site's home page"}, []string{"zerog.walletKeyFile"}},
	} {
		f := newFixture(t)
		out, err := f.run(installSh(t), "INSTALL_DIR="+filepath.Join(t.TempDir(), "bin"), "ZEROGIT_GATEWAY="+site, c.env)
		if err != nil {
			t.Fatalf("%s: %v\n%s", c.env, err, out)
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: missing %q in\n%s", c.env, w, out)
			}
		}
		for _, l := range c.lose {
			if strings.Contains(out, l) {
				t.Errorf("%s: %q in\n%s", c.env, l, out)
			}
		}
		if !strings.Contains(out, "0git clone <namespace>/<repository>") {
			t.Errorf("%s: no clone step in\n%s", c.env, out)
		}
	}
}

// An explicit INSTALL_DIR that cannot be written fails: it is not swapped
// for another folder.
func TestInstallDirUnwritableFails(t *testing.T) {
	f := newFixture(t)
	out, err := f.run(installSh(t), "INSTALL_DIR="+f.unusable)
	if err == nil || !strings.Contains(out, "could not write to "+f.unusable) {
		t.Fatalf("err %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".local/bin/0git")); err == nil {
		t.Fatal("installed in ~/.local/bin although INSTALL_DIR was set")
	}
}

// Issue #33: the system folder cannot be written and sudo cannot help (no
// sudo at all; sudo refusing; sudo allowed but failing): the programs go
// in ~/.local/bin, and the installer succeeds.
func TestInstallFallsBackToHome(t *testing.T) {
	for _, tc := range []struct{ name, sudo string }{
		{"no sudo", ""},
		{"sudo refuses", `exit 1`},
		{"sudo runs but fails", `[ "$1" = -n ] && shift && shift && exit 0; "$@"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.sudo != "" {
				f.script("sudo", tc.sudo)
			}
			out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+f.unusable)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			installed(t, filepath.Join(f.home, ".local/bin"))
		})
	}
}

func TestInstallSystemDirWithSudo(t *testing.T) {
	f := newFixture(t)
	sys := filepath.Join(t.TempDir(), "sys")
	os.MkdirAll(sys, 0o555)
	t.Cleanup(func() { os.Chmod(sys, 0o755) })
	log := filepath.Join(t.TempDir(), "sudo.log")
	// A sudo that may run without a password: it lifts the folder's
	// read-only bit for what it runs.
	f.script("sudo", `[ "$1" = -n ] && shift
[ "$1" = true ] && exit 0
echo "$@" >> `+log+`
chmod 755 `+sys+`; "$@"; s=$?; chmod 555 `+sys+`; exit $s`)
	out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+sys)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if os.Geteuid() != 0 { // root writes the folder without sudo
		// Both programs went in through sudo: staged, then renamed
		// into place.
		b, _ := os.ReadFile(log)
		for _, p := range []string{"0git", "git-remote-0g"} {
			moved := false
			for _, l := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(l, "mv -f "+filepath.Join(sys, "."+p+".new.")) && strings.HasSuffix(l, " "+filepath.Join(sys, p)) {
					moved = true
				}
			}
			if !moved {
				t.Fatalf("%s not installed with sudo: %q\n%s", p, b, out)
			}
		}
	}
	installed(t, sys)
}

func TestInstallRefusesBadChecksum(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(filepath.Join(f.release, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  0git-"+version+"-linux-amd64.tar.gz\n"), 0o644)
	dir := filepath.Join(t.TempDir(), "mine")
	out, err := f.run(installSh(t), "INSTALL_DIR="+dir)
	if err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Fatalf("err %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "0git")); err == nil {
		t.Fatal("installed despite a bad checksum")
	}
}

// oldPair puts an older release of both programs in dir.
func oldPair(t *testing.T, dir string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	for _, p := range []string{"0git", "git-remote-0g"} {
		os.WriteFile(filepath.Join(dir, p), []byte("#!/bin/sh\necho old "+p+"\n"), 0o755)
	}
}

// pair reports what each program in dir prints: its release.
func pair(t *testing.T, dir string) (string, string) {
	t.Helper()
	var got [2]string
	for i, p := range []string{"0git", "git-remote-0g"} {
		out, err := exec.Command(filepath.Join(dir, p)).Output()
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		got[i] = strings.TrimSpace(string(out))
	}
	return got[0], got[1]
}

func noScratch(t *testing.T, dir string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Fatalf("left in %s: %v", dir, left)
	}
}

// An upgrade over an older pair replaces both and leaves nothing behind.
func TestInstallUpgradesPair(t *testing.T) {
	f := newFixture(t)
	sys := filepath.Join(t.TempDir(), "sys")
	oldPair(t, sys)
	out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+sys)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if a, b := pair(t, sys); a != "0git" || b != "git-remote-0g" {
		t.Fatalf("after the upgrade: %q %q", a, b)
	}
	noScratch(t, sys)
}

// Issue #33, follow-up: replacing the helper in the system folder fails
// after 0git's copy (or rename) went through. The system folder keeps its
// previous pair, whole; the new pair goes in ~/.local/bin, and the
// installer says which copy comes first on PATH.
func TestInstallPartialSystemUpgradeKeepsPair(t *testing.T) {
	for _, cmd := range []string{"cp", "mv"} {
		t.Run(cmd+" fails", func(t *testing.T) {
			f := newFixture(t)
			sys := filepath.Join(t.TempDir(), "sys")
			oldPair(t, sys)
			// cmd, and install (which an older installer used), fail
			// when their last argument is the helper's path in the
			// system folder, or its staged copy.
			for _, c := range []string{cmd, "install"} {
				real, err := exec.LookPath(c)
				if err != nil {
					t.Fatal(err)
				}
				f.script(c, `for a; do last=$a; done
case "$last" in "`+filepath.Join(sys, "git-remote-0g")+`" | "`+filepath.Join(sys, ".git-remote-0g.new")+`"*) exit 1 ;; esac
exec `+real+` "$@"`)
			}
			out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+sys, "PATH="+sys+":"+f.bin+":/usr/bin:/bin")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if a, b := pair(t, sys); a != "old 0git" || b != "old git-remote-0g" {
				t.Fatalf("system folder after a failed upgrade: %q %q\n%s", a, b, out)
			}
			noScratch(t, sys)
			home := filepath.Join(f.home, ".local/bin")
			if a, b := pair(t, home); a != "0git" || b != "git-remote-0g" {
				t.Fatalf("fallback: %q %q", a, b)
			}
			if !strings.Contains(out, "Another 0git comes first on your PATH: "+filepath.Join(sys, "0git")) {
				t.Fatalf("no PATH warning:\n%s", out)
			}
		})
	}
}

// Issue #33, follow-up: an install into a folder another installer holds
// (its lock) waits for it rather than mix their files; one that cannot get
// the lock leaves the folder's pair alone and goes to ~/.local/bin.
func TestInstallWaitsForAnotherInstaller(t *testing.T) {
	f := newFixture(t)
	sys := filepath.Join(t.TempDir(), "sys")
	oldPair(t, sys)
	os.Mkdir(filepath.Join(sys, ".0git-install.lock"), 0o755) // held by another install
	out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+sys, "ZEROGIT_LOCK_WAIT=2")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "Another 0git install is running in "+sys) {
		t.Fatalf("no word of the other install:\n%s", out)
	}
	if a, b := pair(t, sys); a != "old 0git" || b != "old git-remote-0g" {
		t.Fatalf("the held folder was changed: %q %q", a, b)
	}
	if a, b := pair(t, filepath.Join(f.home, ".local/bin")); a != "0git" || b != "git-remote-0g" {
		t.Fatalf("fallback: %q %q", a, b)
	}
	// Once the other install is done, an install goes in, and leaves no
	// lock or staged files.
	os.Remove(filepath.Join(sys, ".0git-install.lock"))
	if out, err := f.run(installSh(t), "ZEROGIT_SYSTEM_DIR="+sys); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if a, b := pair(t, sys); a != "0git" || b != "git-remote-0g" {
		t.Fatalf("after the lock was released: %q %q", a, b)
	}
	noScratch(t, sys)
}

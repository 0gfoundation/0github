package gateway

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

func TestFetchPrunePreservesPrivateTrackingRefs(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	r.gw.noBackground = true
	if err := r.alice.Create(ctx, org.Private); err != nil {
		t.Fatal(err)
	}
	tip := r.commit("file", "first commit\n")
	r.pushRefs(map[string]string{"refs/heads/main": tip, "refs/heads/obsolete": tip})

	bin := t.TempDir()
	build := exec.CommandContext(ctx, "go", "build", "-o", bin+string(os.PathSeparator), "../../cmd/git-remote-0g")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build git-remote-0g: %v\n%s", err, out)
	}
	keyFile := filepath.Join(t.TempDir(), "storage.key")
	if err := crypto.SaveECDSA(keyFile, r.aliceS); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := append(fixtureGitEnv(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_0G_LOCAL_DIR="+r.storeDir, "GIT_0G_KEY_FILE="+keyFile, "GIT_ALLOW_PROTOCOL=0g")
	gatewayURL := r.srv.URL
	runGit := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
		cmd.Dir, cmd.Env = dir, append(env, "GIT_0G_GATEWAY="+gatewayURL)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := runGit(args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}
	serve := func(streams store.Streams) string {
		gw := &Server{
			Streams: streams, Registry: r.gw.Registry, Principal: r.gw.Principal,
			Blobs: r.s, Ledger: r.s, Key: r.gw.Key, CacheDir: t.TempDir(), noBackground: true,
		}
		srv := httptest.NewServer(gw.Handler())
		t.Cleanup(srv.Close)
		return srv.URL
	}
	const mainRef = "refs/remotes/origin/main"
	const obsoleteRef = "refs/remotes/origin/obsolete"
	main := mainRef + " " + tip
	both := main + "\n" + obsoleteRef + " " + tip
	checkRefs := func(stage, want string) {
		t.Helper()
		if got := git("for-each-ref", "--format=%(refname) %(objectname)", mainRef, obsoleteRef); got != want {
			t.Errorf("%s: tracking refs = %q; want %q", stage, got, want)
		}
	}
	git("init", "-q", "-b", "main")
	git("remote", "add", "origin", "0g://alice/app")
	git("fetch", "--prune", "origin")
	checkRefs("initial fetch", both)

	wallet := r.wallet(r.aliceK)
	remove := func() error { return wallet.SetOrgMember(ctx, "alice", addrOf(r.bobK), "none") }
	r.join("member")
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	tg, err := r.gw.resolve(ctx, "alice", "app")
	if err != nil {
		t.Fatal(err)
	}
	if tg.rr.Epoch != 1 || tg.epoch != 2 {
		t.Fatalf("record epoch %d, current %d: want 1 and 2", tg.rr.Epoch, tg.epoch)
	}
	hidden := "crypt/1/" + repo.Addr(r.gw.address())
	gatewayURL = serve(&hideWrap{Streams: r.s, key: hidden})
	if out, err := runGit("fetch", "--prune", "origin"); err == nil || !strings.Contains(out, "key provisioning") {
		t.Errorf("fetch without the earlier wrap: want a provisioning error, got %v\n%s", err, out)
	}
	checkRefs("failed fetch", both)

	r.join("member")
	hook := &stagedKeys{Streams: r.s, key: hidden, hideScans: -1, at: 2}
	hook.onScan = func() {
		if err := r.gw.rewrite(ctx, tg); err != nil {
			t.Errorf("first re-seal: %v", err)
		}
	}
	hook.afterRepos = func() {
		if err := remove(); err != nil {
			t.Errorf("second removal: %v", err)
			return
		}
		current, err := r.gw.resolve(ctx, "alice", "app")
		if err != nil {
			t.Errorf("lookup after second removal: %v", err)
			return
		}
		if err := r.gw.rewrite(ctx, current); err != nil {
			t.Errorf("second re-seal: %v", err)
		}
	}
	gatewayURL = serve(hook)
	if out, err := runGit("fetch", "--prune", "origin"); err != nil {
		t.Errorf("fetch during re-seals: %v\n%s", err, out)
	}
	checkRefs("fetch after recovery", both)
	if current, err := r.gw.resolve(ctx, "alice", "app"); err != nil {
		t.Errorf("lookup after recovery: %v", err)
	} else if current.rr.Epoch != 3 || current.epoch != 3 {
		t.Errorf("after recovery: record epoch %d, current %d; want both at 3", current.rr.Epoch, current.epoch)
	}

	if got := r.push(r.alice, nil, repo.RefUpdate{Name: "refs/heads/obsolete", Old: tip}); got != "" {
		t.Fatal(got)
	}
	git("fetch", "--prune", "origin")
	checkRefs("fetch after deleting obsolete", main)
}

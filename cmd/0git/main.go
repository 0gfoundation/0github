// Command 0git is 0github's command line: git, plus what git has no
// command for. Its own commands are below; anything else goes to git
// unchanged (0git commit, 0git push, ...), and `0git clone <ns>/<repo>`
// clones 0g://<ns>/<repo>. Settings are git-remote-0g's (see package
// config).
//
//	0git version
//	0git help
//	0git login [-gateway <url>] [-dir <dir>] [namespace]
//	0git repack [-prune] [-min-packs N] [-grace D] [-no-sweep] (-all | 0g://repo ...)
//	0git org create [-personal] <org>
//	0git org show   <org>
//	0git org add    <org> <wallet> member|admin|owner
//	0git org remove <org> <wallet>
//	0git org link   <org>
//	0git org maintenance <org> <service principal id> <management key file>
//	0git repo create [-private] 0g://org/name
//	0git repo show      0g://org/name
//	0git repo publish   0g://org/name
//	0git repo grant     0g://org/name <address> none|writer|admin
//	0git repo protect   0g://org/name <ref or prefix*>
//	0git repo unprotect 0g://org/name <ref or prefix*>
//
// login makes a push key on this computer and pairs it with your sign-in on
// the gateway's web page, where you approve it for a namespace; the gateway
// registers it in that namespace's 0G account and links it to you. It saves
// the key and sets zerog.<namespace>.keyFile (and zerog.gateway, if unset)
// in your global git config, so git push uses it. Revoke keys on the web
// page's Keys.
//
// The org and repo commands go through the gateway (zerog.gateway). Two keys
// are involved: your wallet key (zerog.walletKeyFile), your 0github
// identity; and your storage key of the organization's 0G account
// (zerog.<org>.keyFile, else zerog.keyFile), registered at 0G's account
// service. org create and org link sign with both; the rest with either.
//
// org create makes the organization's KV stream with the storage key (so
// the organization's account owns and pays for it), makes the gateway's
// principal a writer of it, and registers it with the gateway.
//
// org maintenance gives the gateway a maintenance key: make a service
// principal of the organization's account and a management key of it
// holding keys:create at 0G's account service, then pass them here. The
// gateway registers a key of its own with it, once, and then repacks,
// re-seals and deletes replaced packs by itself. Turn file deletion off for
// members' principals, and keep it on for this one.
//
// repack is server-side maintenance: the key is the maintainer's, which
// pays for repacked packs and may delete only the packs it uploaded.
//
// repack, through a gateway (0g://org/name), asks the gateway to repack:
// with the maintenance key if the organization gave one, else the gateway
// prepares the merged pack and repack stores it, and deletes what is due,
// with your storage key (an admin's). Without a gateway it works on
// direct-mode repositories (zerog.stream).
//
// repack merges each repository's packs into one and retires the packs it
// replaced; a sweep (on by default) deletes retired packs past the grace
// period. Run it periodically, e.g. from cron.
package main

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/org"
	"github.com/0gfoundation/0github/internal/repack"
	"github.com/0gfoundation/0github/internal/repo"
	"github.com/0gfoundation/0github/internal/store"
)

// version is set at release builds (-ldflags -X main.version=...).
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "0git:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "version", "-version", "--version":
		fmt.Println("0git", version)
		if out, err := exec.Command("git", "--version").Output(); err == nil {
			fmt.Print(string(out))
		}
		return nil
	case "", "help", "-h", "-help", "--help":
		if len(args) <= 1 {
			fmt.Print(usage)
			return nil
		}
		return runGit(args) // git help <command>
	case "login":
		return loginCmd(args[1:], os.Stdout)
	case "repo":
		return repoCmd(args[1:])
	case "org":
		return orgCmd(args[1:])
	case "repack":
	default:
		return runGit(args)
	}
	fs := flag.NewFlagSet("repack", flag.ContinueOnError)
	prune := fs.Bool("prune", false, "drop objects no ref reaches")
	minPacks := fs.Int("min-packs", 2, "repack only repositories with at least this many packs")
	grace := fs.Duration("grace", time.Hour, "keep replaced packs this long before deleting them")
	noSweep := fs.Bool("no-sweep", false, "do not delete retired packs")
	all := fs.Bool("all", false, "every repository in the stream")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if url := config.Gateway(&gitx.Git{Stderr: os.Stderr}); url != "" {
		if *all || fs.NArg() == 0 {
			return fmt.Errorf("through a gateway, name the repositories (0g://org/name); the gateway's maintenance pass covers the rest")
		}
		// The gateway decides when a repack is worth it and how long
		// replaced packs are kept: refuse what it would ignore.
		var ignored []string
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "grace" || f.Name == "min-packs" {
				ignored = append(ignored, "-"+f.Name)
			}
		})
		if len(ignored) > 0 {
			return fmt.Errorf("through a gateway, %s cannot be set: the gateway applies its own", strings.Join(ignored, " and "))
		}
		return gatewayRepack(ctx, url, fs.Args(), *prune, !*noSweep)
	}
	b, err := config.Open(&gitx.Git{Stderr: os.Stderr})
	if err != nil {
		return err
	}
	defer b.Close()
	if b.KV == nil {
		return fmt.Errorf("repack works on direct-mode repositories: set GIT_0G_STREAM or zerog.stream")
	}

	var names []string
	switch {
	case *all && fs.NArg() == 0:
		if names, err = repo.Names(ctx, b.KV); err != nil {
			return err
		}
	case !*all && fs.NArg() > 0:
		for _, u := range fs.Args() {
			n, err := config.ParseURL(u)
			if err == nil {
				err = config.DirectName(n)
			}
			if err != nil {
				return err
			}
			names = append(names, n)
		}
	default:
		return fmt.Errorf("name repositories (0g://...) or pass -all, not both")
	}

	o := repack.Options{Prune: *prune, MinPacks: *minPacks, Grace: *grace, Log: os.Stderr}
	failed := 0
	for _, n := range names {
		if err := one(ctx, b.Repo(n), o, !*noSweep); err != nil {
			fmt.Fprintf(os.Stderr, "0git: %s: %v\n", n, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d repositories failed", failed, len(names))
	}
	return nil
}

// one repacks a repository, trying again once if a push or another repack
// overtook it, then sweeps it.
func one(ctx context.Context, r *repo.Repo, o repack.Options, sweep bool) error {
	res, err := repack.Repack(ctx, r, o)
	if errors.Is(err, repo.ErrStale) {
		fmt.Fprintf(os.Stderr, "repack %s: the repository changed meanwhile; trying again\n", r.Name)
		res, err = repack.Repack(ctx, r, o)
	}
	if err != nil {
		return err
	}
	if res.Skipped != "" {
		fmt.Fprintf(os.Stderr, "repack %s: skipped: %s\n", r.Name, res.Skipped)
	}
	if !sweep {
		return nil
	}
	s, err := repack.Sweep(ctx, r, o)
	if err != nil {
		return err
	}
	if s.Deleted+s.NotOurs+s.Revived > 0 || s.Waiting > 0 {
		fmt.Fprintf(os.Stderr, "sweep %s: deleted %d, not ours %d, live again %d, within grace %d\n",
			r.Name, s.Deleted, s.NotOurs, s.Revived, s.Waiting)
	}
	return nil
}

// signingKey is the key a gateway command signs with: the wallet if
// configured, else the organization's storage key (linked to the wallet).
func signingKey(g *gitx.Git, orgName string) (*ecdsa.PrivateKey, error) {
	w, err := config.WalletKey(g)
	if err != nil || w != nil {
		return w, err
	}
	return config.StorageKey(g, orgName)
}

func gatewayURL(g *gitx.Git) (string, error) {
	url := config.Gateway(g)
	if url == "" {
		return "", fmt.Errorf("no gateway: set GIT_0G_GATEWAY or `git config zerog.gateway <url>`")
	}
	return url, nil
}

// gatewayRepack repacks repositories through the gateway.
func gatewayRepack(ctx context.Context, url string, urls []string, prune, sweep bool) error {
	g := &gitx.Git{Stderr: os.Stderr}
	failed := 0
	for _, u := range urls {
		name, err := config.ParseURL(u)
		if err == nil {
			err = func() error {
				orgName, _, _ := strings.Cut(name, "/")
				key, err := config.StorageKey(g, orgName)
				if err != nil {
					return err
				}
				b, err := config.OpenKey(g, key)
				if err != nil {
					return err
				}
				defer b.Close()
				c, err := gateway.NewClient(url, key, name, b.Blobs)
				if err != nil {
					return err
				}
				r, err := c.AdminRepack(ctx, prune, sweep, os.Stderr)
				switch {
				case r == nil:
				case r.Skipped != "":
					fmt.Fprintf(os.Stderr, "repack %s: skipped: %s\n", name, r.Skipped)
				case r.Pack != nil:
					fmt.Fprintf(os.Stderr, "repack %s: %d pack(s) -> %.12s (%d objects, %d bytes)\n", name, r.Merged, r.Pack.ID, r.Pack.Objects, r.Pack.Size)
				}
				return err // with r set, the cleanup's (#51)
			}()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "0git: %s: %v\n", u, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d repositories failed", failed, len(urls))
	}
	return nil
}

func repoCmd(args []string) error {
	usage := fmt.Errorf("usage: 0git repo create [-private] 0g://org/name | show 0g://org/name | publish 0g://org/name | grant 0g://org/name <address> <role> | (protect|unprotect) 0g://org/name <ref>")
	private := false
	if len(args) > 1 && args[0] == "create" && args[1] == "-private" {
		private, args = true, append([]string{"create"}, args[2:]...)
	}
	if len(args) < 2 {
		return usage
	}
	name, err := config.ParseURL(args[1])
	if err != nil {
		return err
	}
	g := &gitx.Git{Stderr: os.Stderr}
	url, err := gatewayURL(g)
	if err != nil {
		return err
	}
	orgName, _, _ := strings.Cut(name, "/")
	key, err := signingKey(g, orgName)
	if err != nil {
		return err
	}
	c, err := gateway.NewClient(url, key, name, nil)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	switch {
	case args[0] == "create" && len(args) == 2:
		v := org.Public
		if private {
			v = org.Private
		}
		return c.Create(ctx, v)
	case args[0] == "show" && len(args) == 2:
		st, err := c.Load(ctx)
		if err != nil {
			return err
		}
		if st.ACL == nil {
			return fmt.Errorf("%s: no such repository on this gateway (or not one you may read)", name)
		}
		fmt.Printf("owner      %s\n", st.ACL.Owner)
		for _, a := range st.ACL.Admins {
			fmt.Printf("admin      %s\n", a)
		}
		for _, w := range st.ACL.Writers {
			fmt.Printf("writer     %s\n", w)
		}
		for _, p := range st.ACL.Protected {
			fmt.Printf("protected  %s\n", p)
		}
		fmt.Printf("refs %d, packs %d\n", len(st.Refs), len(st.Packs))
		return nil
	case args[0] == "publish" && len(args) == 2:
		return publishPacks(ctx, g, c, name, orgName)
	case args[0] == "grant" && len(args) == 4:
		return c.SetRole(ctx, args[2], args[3])
	case args[0] == "protect" && len(args) == 3:
		return c.Protect(ctx, args[2], true)
	case args[0] == "unprotect" && len(args) == 3:
		return c.Protect(ctx, args[2], false)
	}
	return usage
}

// publishPacks publishes the repository's live packs with the storage key
// of its organization's 0G account. Since 0G Storage v0.4.0 a file is
// private to the account that stores it, and packs stored before 0github
// published them on upload cannot be downloaded by the gateway or by
// readers outside the account until published.
func publishPacks(ctx context.Context, g *gitx.Git, c *gateway.Client, name, orgName string) error {
	st, err := c.Load(ctx)
	if err != nil {
		return err
	}
	if st.ACL == nil {
		return fmt.Errorf("%s: no such repository on this gateway (or not one you may read)", name)
	}
	key, err := config.StorageKey(g, orgName)
	if err != nil {
		return err
	}
	b, err := config.OpenKey(g, key)
	if err != nil {
		return err
	}
	defer b.Close()
	pub, ok := b.Blobs.(store.Publisher)
	if !ok {
		fmt.Printf("%s: this store keeps no private files: nothing to publish\n", name)
		return nil
	}
	var missing, failed int
	for _, p := range st.Packs {
		switch err := pub.Publish(ctx, p.ID); {
		case errors.Is(err, store.ErrNotFound):
			missing++
			fmt.Fprintf(os.Stderr, "pack %.12s: not a file of this key's 0G account\n", p.ID)
		case err != nil:
			failed++
			fmt.Fprintf(os.Stderr, "pack %.12s: %v\n", p.ID, err)
		}
	}
	fmt.Printf("%s: %d of %d pack(s) published\n", name, len(st.Packs)-missing-failed, len(st.Packs))
	if missing+failed > 0 {
		return fmt.Errorf("%d pack(s) not published (a pack another account stored is published with a key of that account)", missing+failed)
	}
	return nil
}

func orgCmd(args []string) error {
	usage := fmt.Errorf("usage: 0git org create [-personal] <org> | show <org> | add <org> <wallet> <role> | remove <org> <wallet> | link <org> | maintenance <org> <principal> <mgmt key file>")
	kind := org.KindOrg
	if len(args) > 1 && args[0] == "create" && args[1] == "-personal" {
		kind, args = org.KindPersonal, append([]string{"create"}, args[2:]...)
	}
	// An existing organization may have a name made before the stricter
	// rule (#57); a new one meets the gateway's rule, checked here before
	// anything is created at 0G (#70).
	if len(args) < 2 || !org.LookupName(args[1]) {
		return usage
	}
	orgName := args[1]
	if args[0] == "create" {
		if err := org.CheckNewName(orgName); err != nil {
			return fmt.Errorf("organization name %q: %v", orgName, err)
		}
	}
	g := &gitx.Git{Stderr: os.Stderr}
	url, err := gatewayURL(g)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch {
	case (args[0] == "create" || args[0] == "link") && len(args) == 2:
		wallet, err := config.WalletKey(g)
		if err != nil {
			return err
		}
		skey, err := config.StorageKey(g, orgName)
		if err != nil {
			return err
		}
		if wallet == nil || skey == nil {
			return fmt.Errorf("org %s needs your wallet key (zerog.walletKeyFile) and your storage key of the organization's account (zerog.%s.keyFile)", args[0], orgName)
		}
		b, err := config.OpenKey(g, skey)
		if err != nil {
			return err
		}
		defer b.Close()
		gw, err := gateway.NewGateway(url, wallet)
		if err != nil {
			return err
		}
		if args[0] == "link" {
			l, err := gateway.MakeLink(orgName, wallet, skey, b.Admin, time.Now())
			if err != nil {
				return err
			}
			return gw.LinkKey(ctx, l)
		}
		info, err := gw.Info(ctx)
		if err != nil {
			return err
		}
		me, err := b.Admin.Whoami(ctx)
		if err != nil {
			return fmt.Errorf("your storage key at 0G: %w", err)
		}
		stream, err := b.Admin.CreateStream(ctx, "0github")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "stream %s, owned by account %s\n", stream, me.Account)
		if info.Principal != "" {
			if err := b.Admin.GrantWriter(ctx, stream, info.Principal); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "the gateway's principal %s is a writer of it\n", info.Principal)
		}
		l, err := gateway.MakeLink(orgName, wallet, skey, b.Admin, time.Now())
		if err != nil {
			return err
		}
		return gw.CreateOrg(ctx, gateway.CreateOrgRequest{Name: orgName, Kind: kind, Stream: stream, Link: l})
	}

	key, err := signingKey(g, orgName)
	if err != nil {
		return err
	}
	gw, err := gateway.NewGateway(url, key)
	if err != nil {
		return err
	}
	switch {
	case args[0] == "show" && len(args) == 2:
		o, err := gw.Org(ctx, orgName)
		if err != nil {
			return err
		}
		fmt.Printf("org        %s (%s)\naccount    %s\nstream     %s\n", o.Org.Name, o.Org.Kind, o.Org.Account, o.Org.Stream)
		if o.Role != "" {
			fmt.Printf("you        %s\n", o.Role)
		}
		for _, m := range o.Members {
			fmt.Printf("%-10s %s (%d key(s))\n", m.Role, m.User, len(m.Keys))
		}
		for _, r := range o.Repos {
			fmt.Printf("repo       %s (%s)\n", r.Name, r.Visibility)
		}
		if o.Maintenance != nil {
			fmt.Printf("maintenance %s (principal %s)\n", o.Maintenance.Address, o.Maintenance.Principal)
		}
		return nil
	case args[0] == "add" && len(args) == 4:
		return gw.SetOrgMember(ctx, orgName, args[2], args[3])
	case args[0] == "maintenance" && len(args) == 4:
		w, err := config.WalletKey(g)
		if err != nil || w == nil {
			return fmt.Errorf("org maintenance needs an owner's wallet key (zerog.walletKeyFile): %v", err)
		}
		mk, err := os.ReadFile(args[3])
		if err != nil {
			return err
		}
		wg, err := gateway.NewGateway(url, w)
		if err != nil {
			return err
		}
		mt, err := wg.SetupMaintenance(ctx, orgName, args[2], strings.TrimSpace(string(mk)))
		if err != nil {
			return err
		}
		fmt.Printf("maintenance key %s (principal %s): the gateway now repacks %s's repositories\n", mt.Address, mt.Principal, orgName)
		return nil
	case args[0] == "remove" && len(args) == 3:
		return gw.SetOrgMember(ctx, orgName, args[2], "none")
	}
	return usage
}

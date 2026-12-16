// Command git-remote-0g is a git remote helper for repositories stored on 0G
// Storage v2. Git runs it for remotes whose URL is 0g://<repo>:
//
//	git remote add origin 0g://alice/hello
//	git push origin main
//	git clone 0g://alice/hello
//
// With a gateway configured (zerog.gateway), the repository is <org>/<name>:
// the helper uploads packs with the caller's storage key of the
// organization's 0G account (which owns and pays for them), sealing them
// first for a private repository, and the gateway checks and records them.
// Without one (direct mode), packs go to 0G Storage through a relayer and
// refs to a KV stream through a zg_kv instance. Settings: see package
// config.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/helper"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "git-remote-0g:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return fmt.Errorf("usage: git-remote-0g <remote> <0g://repo> (run by git, not by hand)")
	}
	remote, url := os.Args[1], os.Args[2]
	name, err := config.ParseURL(url)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	g := &gitx.Git{Stderr: os.Stderr}
	var rem helper.Remote
	if gw := config.Gateway(g); gw != "" {
		// Through a gateway: the storage key of the repository's
		// organization signs, and uploads packs into its account.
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
		if rem, err = gateway.NewClient(gw, key, name, b.Blobs); err != nil {
			return err
		}
	} else {
		b, err := config.Open(g)
		if err != nil {
			return err
		}
		defer b.Close()
		if b.KV == nil {
			return fmt.Errorf("no KV stream: set GIT_0G_STREAM or `git config zerog.stream <id>`, or a gateway (zerog.gateway)")
		}
		if err := config.DirectName(name); err != nil {
			return err
		}
		rem = helper.Direct{Repo: b.Repo(name)}
	}
	h := &helper.Helper{RemoteName: remote, Repo: rem, Git: g, Log: os.Stderr}
	return h.Run(ctx, os.Stdin, os.Stdout)
}

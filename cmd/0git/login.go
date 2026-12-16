package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/0gfoundation/0g-storage-v2-sdk/0g-storage-client/register"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/gitx"
)

// loginCmd is `0git login [-gateway <url>] [-dir <dir>] [namespace]`: it
// makes a push key on this computer, has the person approve it on the
// gateway's web page, signed in, for a namespace, and saves it there for
// git push (zerog.<namespace>.keyFile, in the global git config).
func loginCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	gw := fs.String("gateway", "", "the 0github gateway (default: zerog.gateway)")
	dir := fs.String("dir", "", "where to save the key (default: <user config dir>/0github/keys)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: 0git login [-gateway <url>] [-dir <dir>] [namespace]")
	}
	g := &gitx.Git{Stderr: os.Stderr}
	url := *gw
	if url == "" {
		url = config.Gateway(g)
	}
	if url == "" {
		return fmt.Errorf("no gateway: pass -gateway https://<host> or set `git config --global zerog.gateway <url>`")
	}
	kd, err := keyDir(*dir)
	if err != nil {
		return err
	}
	*dir = kd
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}
	addr := crypto.PubkeyToAddress(key.PublicKey).Hex()
	// Saved before it is registered, so a registered key is never lost; a
	// refused one is removed, and one whose registration is unknown kept.
	pending := filepath.Join(*dir, "new-"+addr[2:10]+".key")
	if err := register.WriteKeyFile(pending, key); err != nil {
		return err
	}
	host, _ := os.Hostname()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	done, err := gateway.Login(ctx, url, key, host, fs.Arg(0), func(st gateway.LoginStarted) {
		fmt.Fprintf(stdout, "Open %s\nsigned in to 0github, check the code %s and approve it. Waiting...\n", st.URL, st.Code)
	})
	var unknown *gateway.LoginUnknown
	if errors.As(err, &unknown) {
		ns := unknown.Namespace
		if ns == "" {
			ns = "<namespace>"
		}
		return unknownOutcome(err, addr, pending, url, ns)
	}
	if err != nil {
		os.Remove(pending)
		return err
	}
	path := filepath.Join(*dir, done.Namespace+"-"+addr[2:10]+".key")
	if err := os.Rename(pending, path); err != nil {
		path = pending
	}
	if _, err := g.Output("config", "--global", "zerog."+done.Namespace+".keyFile", path); err != nil {
		return fmt.Errorf("the key is linked and saved at %s, but: %w", path, err)
	}
	if cur, _ := g.Output("config", "--global", "zerog.gateway"); cur == "" && os.Getenv("GIT_0G_GATEWAY") == "" {
		if _, err := g.Output("config", "--global", "zerog.gateway", url); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "Logged in: key %s pushes to %s, paid by its 0G account.\nSaved at %s (zerog.%s.keyFile). Revoke it at %s/-/keys.\n",
		done.Address, done.Namespace, path, done.Namespace, url)
	return nil
}

// unknownOutcome explains a login whose outcome is unknown (#19): the key
// at pending may be registered at 0G whether or not 0github lists it, so
// the file is the only copy of a key that may be live, and is kept.
func unknownOutcome(err error, addr, pending, url, ns string) error {
	return fmt.Errorf("%w.\nThe key %s is kept at %s: keep that file.\n"+
		"If %s/-/keys lists the key, use it with\n  git config --global zerog.%s.keyFile %s\n"+
		"Otherwise run 0git login again: it makes a new key. This one may still be registered\n"+
		"in your 0G account although 0github does not list it, so delete the file only once\n"+
		"0G's account service shows the key revoked or never registered.",
		err, addr, pending, url, ns, pending)
}

// keyDir is the folder login keeps keys in: -dir, else the user's config
// folder's 0github/keys. It is absolute: the key's path goes in global git
// config, read from anywhere, where a relative -dir resolves only from
// where login ran (#58).
func keyDir(dir string) (string, error) {
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "0github", "keys")
	}
	return filepath.Abs(dir)
}

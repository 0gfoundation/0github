// Command 0github-gateway serves the 0github gateway: the one writer of
// every organization's KV stream, enforcing permissions for users who sign
// their requests with their own keys. It uploads nothing: members upload
// packs into their organizations' 0G accounts, and the gateway checks them.
//
//	0github-gateway -listen 127.0.0.1:8080 -cache /var/lib/0github -principal <id>
//	0github-gateway recover-delete -registry <id> -org <name> [-pack <id> [-expect <fingerprint> -quiesced]]
//
// Its backend is configured as in package config: GIT_0G_KV (its zg_kv
// instance, whose principal, -principal, organizations make a writer of
// their streams), GIT_0G_KEY_FILE (the gateway's key: a storage key of the
// operator's 0G account, which owns the registry stream, and the key
// organizations' content keys are wrapped to), and the relayer settings.
// Put it behind TLS: clients accept http:// only for a loopback gateway. It
// also serves the web UI, where people sign in with their wallets; set
// -public-url to the address browsers use, so sign-in messages name it.
package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/0gfoundation/0github/internal/account"
	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/store"
)

// version is set at release builds (-ldflags -X main.version=...).
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println("0github-gateway", version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "operator" {
		os.Exit(runOperator(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "recover-delete" {
		if err := runRecoverDelete(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "0github-gateway: recover-delete:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "0github-gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8080", "address to serve on")
	cache := flag.String("cache", "0github-cache", "directory for repository mirrors and scratch files")
	maxPush := flag.Int64("max-push", 2<<30, "largest push body, in bytes")
	addrFile := flag.String("addr-file", "", "write the address served on to this file (for tests, with -listen :0)")
	publicURL := flag.String("public-url", "", "the https://host browsers reach the gateway at, named in wallet sign-in messages")
	sessionKeyFile := flag.String("session-key-file", "", "file holding the key (hex, 32+ bytes) web sessions are signed with; share it between instances; default: random per start")
	chainID := flag.Uint64("chain-id", 16602, "chain id named in wallet sign-in messages")
	registry := flag.String("registry", "", "the registry stream's id; default: the gateway key's stream \"0github-registry\", created if needed")
	principal := flag.String("principal", "", "the gateway's KV instance principal, which must write every organization's stream")
	maintainEvery := flag.Duration("maintain-every", time.Hour, "run maintenance (repack, re-seal, delete) for organizations that gave a maintenance key this often; 0: never")
	maintainMin := flag.Int("maintain-min-packs", 4, "repack a repository at maintenance once it has this many packs")
	grace := flag.Duration("grace", time.Hour, "keep replaced and orphaned packs this long before deleting them")
	maintDir := flag.String("maint-dir", "", "where organizations' maintenance keys are kept (default <cache>/maint)")
	accountService := flag.String("account-service", "", "0G's account service, for signing in with a 0G account and funding it (default: GIT_0G_ACCOUNT_SERVICE, or the testnet's; none with the local backend); \"off\" turns it off")
	flag.Parse()

	var sessionKey []byte
	if *sessionKeyFile != "" {
		b, err := os.ReadFile(*sessionKeyFile)
		if err != nil {
			return err
		}
		if sessionKey, err = hex.DecodeString(strings.TrimSpace(string(b))); err != nil || len(sessionKey) < 32 {
			return fmt.Errorf("session key file %s: want at least 32 bytes of hex", *sessionKeyFile)
		}
	}

	b, err := config.Open(&gitx.Git{Stderr: os.Stderr})
	if err != nil {
		return err
	}
	defer b.Close()
	if b.Key == nil {
		return fmt.Errorf("the gateway needs its key: set GIT_0G_KEY_FILE")
	}
	if err := os.MkdirAll(*cache, 0o755); err != nil {
		return err
	}
	var reg store.StreamID
	if *registry != "" {
		if reg, err = store.ParseStreamID(*registry); err != nil {
			return err
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		reg, err = b.Admin.CreateStream(ctx, "0github-registry")
		if err == nil && *principal != "" {
			err = b.Admin.GrantWriter(ctx, reg, *principal)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("registry stream: %w", err)
		}
	}
	fmt.Fprintf(os.Stderr, "0github-gateway: registry stream %s\n", reg)
	g := &gitx.Git{Stderr: os.Stderr}
	as := func(k *ecdsa.PrivateKey) (gateway.Agent, error) {
		kb, err := config.OpenKey(g, k)
		if err != nil {
			return nil, err
		}
		return keyAgent{kb.Blobs, kb.Admin, kb}, nil
	}
	s := &gateway.Server{Streams: b.Streams, Registry: reg, Principal: *principal, Blobs: b.Blobs, Ledger: b.Ledger, Key: b.Key,
		Register: config.Registrar(g), As: as, MaintDir: *maintDir, Grace: *grace,
		CacheDir: *cache, MaxPush: *maxPush, Log: os.Stderr,
		SessionKey: sessionKey, PublicURL: *publicURL, ChainID: *chainID}
	if svc := config.AccountService(g, *accountService); svc != "" {
		s.Accounts = &account.Client{Base: svc}
		fmt.Fprintf(os.Stderr, "0github-gateway: 0G sign-in and top-ups through %s\n", svc)
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if *addrFile != "" {
		if err := os.WriteFile(*addrFile, []byte(ln.Addr().String()), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "0github-gateway: serving on http://%s\n", ln.Addr())
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, srv, ln, func(ctx context.Context) {
		if *maintainEvery > 0 {
			s.RunMaintenance(ctx, *maintainEvery, *maintainMin)
		}
		<-ctx.Done()
		// The re-seals requests started stop too, before the backend
		// is closed (serve waits for this within its deadline).
		s.StopBackground(context.Background())
	}, 30*time.Second)
}

// serve serves on ln, and runs background (maintenance, and stopping the
// re-seals requests started) beside it, until ctx ends or serving fails. Either way it then stops taking requests,
// waits for those in flight, and asks background to stop, all within
// grace, before it returns: the backend (closed by the caller) is not
// pulled from under a push still committing (#53). Background still
// running at the deadline (a git process, a lock it waits on) is logged
// and left to the process's exit.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, background func(context.Context), grace time.Duration) error {
	bg, cancel := context.WithCancel(ctx)
	defer cancel()
	bgDone := make(chan struct{})
	go func() { defer close(bgDone); background(bg) }()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	var err error
	select {
	case err = <-served: // the listener failed: drain all the same
	case <-ctx.Done():
	}
	cancel()
	deadline := time.Now().Add(grace)
	sctx, stop := context.WithDeadline(context.Background(), deadline)
	defer stop()
	if serr := srv.Shutdown(sctx); serr != nil && err == nil {
		err = serr
	}
	select {
	case serr := <-served:
		if err == nil && !errors.Is(serr, http.ErrServerClosed) {
			err = serr
		}
	default:
	}
	select {
	case <-bgDone:
	case <-sctx.Done():
		fmt.Fprintln(os.Stderr, "0github-gateway: maintenance did not stop in time; exiting without it")
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// keyAgent is a key's backend as a gateway.Agent, closed with it: its
// gRPC connection is not left open (#54).
type keyAgent struct {
	store.Blobs
	store.Admin
	b *config.Backend
}

func (a keyAgent) Close() error { return a.b.Close() }

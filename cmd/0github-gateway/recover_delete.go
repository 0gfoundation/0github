package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/0gfoundation/0github/internal/config"
	"github.com/0gfoundation/0github/internal/gateway"
	"github.com/0gfoundation/0github/internal/gitx"
	"github.com/0gfoundation/0github/internal/store"
)

func runRecoverDelete(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("recover-delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registry := fs.String("registry", "", "the site's registry stream ID")
	orgName := fs.String("org", "", "the organization that owns the deletion claim")
	pack := fs.String("pack", "", "the full pack ID (omit to list interrupted claims)")
	expect := fs.String("expect", "", "the fingerprint printed by a previous inspection (omit to inspect only)")
	quiesced := fs.Bool("quiesced", false, "confirm all old cleaners are stopped and no old storage delete can still land")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *registry == "" || *orgName == "" {
		return fmt.Errorf("usage: 0github-gateway recover-delete -registry <id> -org <name> [-pack <id> [-expect <fingerprint> -quiesced]]")
	}
	if *pack == "" {
		recoveryFlags := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "expect" || f.Name == "quiesced" {
				recoveryFlags = true
			}
		})
		if recoveryFlags {
			return fmt.Errorf("-expect and -quiesced require a single -pack")
		}
	}
	if (*expect != "") != *quiesced {
		return fmt.Errorf("recovery requires both -expect and -quiesced")
	}
	reg, err := store.ParseStreamID(*registry)
	if err != nil {
		return err
	}
	if reg.IsZero() {
		return fmt.Errorf("registry stream ID must not be zero")
	}
	b, err := config.OpenKey(&gitx.Git{Stderr: stderr}, nil)
	if err != nil {
		return err
	}
	defer b.Close()
	s := &gateway.Server{Streams: b.Streams, Registry: reg}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if *pack == "" {
		ids, err := s.RecoverableDeletes(ctx, *orgName)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := fmt.Fprintln(stdout, id); err != nil {
				return err
			}
		}
		return nil
	}
	got, err := s.RecoverDelete(ctx, *orgName, *pack, *expect)
	if err != nil {
		return err
	}
	if *expect == "" {
		_, err = fmt.Fprintln(stdout, got)
	} else {
		_, err = fmt.Fprintf(stdout, "Released deletion claim for %s pack %s; no storage delete was sent.\n", *orgName, *pack)
	}
	return err
}

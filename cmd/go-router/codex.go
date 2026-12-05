package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/codexauth"
	"github.com/codeasier/go-router/internal/codexflight"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
)

type codexOptions struct{ directory, journal, loginLane string }

func (o *codexOptions) flags(flags *flag.FlagSet) {
	flags.StringVar(&o.directory, "codex-oauth-dir", "", "private operator OAuth directory containing one or both Codex lanes; numeric loopback -addr only")
	flags.StringVar(&o.journal, "codex-journal", "", "existing private dispatch journal for both Codex lanes")
	flags.StringVar(&o.loginLane, "codex-login", "", "authorize codex or codex-backup in a local browser and exit; requires -codex-oauth-dir")
}

func (o codexOptions) loginRequested(flags *flag.FlagSet) bool {
	requested := false
	flags.Visit(func(f *flag.Flag) { requested = requested || f.Name == "codex-login" })
	return requested
}

func (o codexOptions) requested(flags *flag.FlagSet) bool {
	requested := false
	flags.Visit(func(f *flag.Flag) { requested = requested || f.Name == "codex-oauth-dir" || f.Name == "codex-journal" })
	return requested
}

func (o codexOptions) login(flags *flag.FlagSet) error {
	if flags.NFlag() != 2 || flags.NArg() != 0 || o.directory == "" ||
		(o.loginLane != string(codexauth.Primary) && o.loginLane != string(codexauth.Backup)) {
		return errors.New("use -codex-login with only -codex-oauth-dir")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return codexauth.Login(ctx, o.directory, codexauth.LaneID(o.loginLane), func(url string) error {
		_, err := fmt.Fprintln(os.Stdout, "Open this URL in a browser on this machine:", url)
		return err
	})
}

func prepareCodex(addr string, options codexOptions, chat singlepilot.Routes, obs nodeObservability, aliases ...singlepilot.ChatAlias) (*server.Server, func(), error) {
	if options.directory == "" || options.journal == "" {
		return nil, nil, errors.New("Codex serving requires both -codex-oauth-dir and -codex-journal")
	}
	store, err := codexauth.Open(options.directory)
	if err != nil {
		return nil, nil, err
	}
	journal, err := attemptlog.OpenWithOptions(options.journal, obs.journalOptions())
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = journal.Close() }
	routes, err := codexflight.Routes(store, journal, chat, aliases...)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	srv, err := server.NewLocalProviderWithOptions(addr, routes, obs.inference())
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return srv, cleanup, nil
}

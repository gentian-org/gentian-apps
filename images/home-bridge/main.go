// SPDX-License-Identifier: AGPL-3.0-or-later

// The home bridge keeps a person's files, calendars and contacts at an
// outside service -- Microsoft 365 or Google Workspace, by DRIVER -- in step
// with the tenant's home, which speaks WebDAV, CalDAV and CardDAV. A kind
// goes one way, from the outside service into the home, unless the workspace
// set it to go both ways and the person granted writing at the outside
// service: then what changes in the home is written back as well.
//
// It acts for the people linked to it (the registrar names them): the
// liaison holds each one's sign-in at the outside service and hands out the
// credential of the moment, and the tenant's realm gives a token of the
// person for the home against a statement the bridge signs
// (requires.services.vouching). What the mirror holds is kept in the
// bridge's database.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("the home bridge stopped", "error", err.Error())
		os.Exit(1)
	}
}

func newDriver(name string) Driver {
	if name == "google" {
		return newGoogle()
	}
	return newMicrosoft()
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := readConfig(os.Getenv)
	if err != nil {
		return err
	}
	readVouching := func() (Vouching, error) { return ReadVouching(cfg.VouchingDir) }
	if _, err := readVouching(); err != nil {
		log.Warn("the service's client is not complete yet; no person's token is obtained until it is", "error", err.Error())
	}
	var on []string
	for _, kind := range kinds {
		if cfg.Homes[kind].on() {
			on = append(on, string(kind))
		}
	}
	if len(on) == 0 {
		log.Warn("no way to a home is approved; the bridge waits")
	}

	opening, cancel := context.WithTimeout(ctx, time.Minute)
	store, err := OpenPostgres(opening, cfg.DatabaseURL, cfg.Driver)
	cancel()
	if err != nil {
		return err
	}
	defer store.Pool.Close()

	// Inside the cluster: the registrar, the liaison, the realm and the
	// home. No redirect is followed with a key or a token.
	inside := newHTTPClient()
	engine := &Engine{
		Driver:       newDriver(cfg.Driver),
		Homes:        cfg.Homes,
		FilesFolder:  cfg.FilesFolder,
		MaxFileBytes: cfg.MaxFileBytes,
		Registrar:    &Registrar{URL: cfg.RegistrarURL, Key: cfg.Key, Tenant: cfg.Tenant, Profile: cfg.Profile, Client: inside},
		Liaison:      &Liaison{URL: cfg.LiaisonURL, Key: cfg.Key, Connection: cfg.Connection, Client: inside},
		Tokens:       &Tokens{Read: readVouching, Client: inside},
		Store:        store,
		Client:       inside,
		Log:          log,
	}
	engine.BrakePercent, engine.BrakeMinItems = cfg.BrakePercent, cfg.BrakeMinItems

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("the health check is not served", "error", err.Error())
			stop()
		}
	}()

	log.Info("the home bridge started", "driver", cfg.Driver, "tenant", cfg.Tenant, "kinds", on, "interval", cfg.Interval.String(), "brakePercent", cfg.BrakePercent, "brakeMinItems", cfg.BrakeMinItems, "version", os.Getenv("VERSION"))
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		if err := engine.Round(ctx); err != nil && ctx.Err() == nil {
			log.Warn("a round failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return srv.Shutdown(shutdown)
		case <-ticker.C:
		}
	}
}

// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/clock"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/hass"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/service"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/claim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/client"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// accessConfig is the access subcommand's flags, parsed and checked.
type accessConfig struct {
	server, stateDir, haURL, haTokenFile, claimSecretFile string
	debug                                                 bool
}

func parseAccessFlags(args []string) (accessConfig, error) {
	fs := flag.NewFlagSet("access", flag.ContinueOnError)
	var c accessConfig
	fs.StringVar(&c.server, "server", os.Getenv("HOSPITIUM_SERVER"), "control plane URL (https://...)")
	fs.StringVar(&c.stateDir, "state-dir", envOr("HOSPITIUM_ACCESS_STATE_DIR", "/var/lib/hospitium-access"),
		"the access service's own state directory (never the TV agent's)")
	fs.StringVar(&c.haURL, "ha-url", "", "Home Assistant WebSocket URL (ws://host:8123/api/websocket)")
	fs.StringVar(&c.haTokenFile, "ha-token-file", "", "file holding a Home Assistant long-lived access token")
	fs.StringVar(&c.claimSecretFile, "claim-secret-file", "/var/lib/hospitium-agent/"+claim.SecretFile,
		"the hub's claim secret, made by the TV agent (read only)")
	fs.BoolVar(&c.debug, "debug", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch {
	case c.haURL == "" || c.haTokenFile == "":
		return c, fmt.Errorf("--ha-url and --ha-token-file are required")
	case !strings.HasPrefix(c.haURL, "ws://") && !strings.HasPrefix(c.haURL, "wss://"):
		return c, fmt.Errorf("--ha-url must be a ws:// or wss:// URL")
	case c.server != "" && !strings.HasPrefix(c.server, "https://") && !isLocal(c.server):
		return c, fmt.Errorf("refusing non-HTTPS control plane %q", c.server)
	case c.stateDir == defaultStateDir():
		return c, fmt.Errorf("--state-dir must not be the TV agent's state directory")
	}
	return c, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// readToken reads a token file; the token itself never reaches a log or an error.
func readToken(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the operator's flag
	if err != nil {
		return "", fmt.Errorf("read --ha-token-file: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("--ha-token-file %s is empty", path)
	}
	return t, nil
}

// access runs the access service: door codes and climate from stays, through Home Assistant.
func access(ctx context.Context, args []string) error {
	c, err := parseAccessFlags(args)
	if err != nil {
		return err
	}
	lvl := slog.LevelInfo
	if c.debug {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})).With("service", "access")
	token, err := readToken(c.haTokenFile)
	if err != nil {
		return err
	}
	sd := state.Dir(c.stateDir)
	var creds service.Credentials
	claimed, err := sd.Load(service.CredentialsFile, &creds)
	if err != nil {
		return err
	}
	// The secret is needed to claim, now or after a removal. Already claimed, a missing secret
	// only matters later, and the service says so then.
	secret, err := claim.ReadSecret(c.claimSecretFile)
	if err != nil && !claimed {
		return err
	} else if err != nil {
		log.WarnContext(ctx, "the hub's claim secret is unreadable; it is needed to claim again after a removal", "err", err)
	}
	ha := &hass.Client{URL: c.haURL, Token: token, Log: log}
	defer ha.Close()
	host, _ := os.Hostname()
	svc := &service.Service{
		Dir: sd, Server: c.server, ClaimSecret: secret, Version: version, Hostname: host, Log: log,
		NewAPI: func(base, tok string) service.API { return client.New(base, tok, version) },
		Locks: &locks.Reconciler{Driver: ha, Log: log, Settle: locks.DefaultSettle, VerifyReads: locks.DefaultVerifyReads,
			Attempts: locks.DefaultAttempts, CommandTimeout: locks.DefaultCommandTimeout, AuditEvery: locks.DefaultAuditEvery},
		Climate: &climate.Reconciler{Driver: hass.Climate{Client: ha}, Log: log},
		Clock:   clock.System{},
	}
	log.InfoContext(ctx, "hospitium access service starting", "version", version, "state_dir", c.stateDir)
	return svc.Run(ctx)
}

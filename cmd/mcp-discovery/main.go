/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// mcp-discovery pulls tool catalogs from MCP 2026-07-28 servers and writes the
// catalog and Praxis chain for the mcp_poc filter. POC for gateway-controller#27.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/praxis-proxy/gateway-controller/internal/mcpdiscovery"
)

const requestTimeout = 10 * time.Second

func main() {
	var (
		configPath = flag.String("config", "servers.yaml", "discovery config file")
		outPath    = flag.String("out", "praxis.yaml", "rendered Praxis config file")
		interval   = flag.Duration("interval", 0, "re-discover on this interval; 0 runs once and exits")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(logger, *configPath, *outPath, *interval); err != nil {
		logger.Error("mcp-discovery failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, configPath, outPath string, interval time.Duration) error {
	cfg, err := mcpdiscovery.LoadConfig(configPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// the catalog is written next to the Praxis config and referenced by an
	// absolute path, so it resolves whatever Praxis's working directory is
	outPath, err = filepath.Abs(outPath)
	if err != nil {
		return err
	}

	hc := &http.Client{Timeout: requestTimeout}
	var previous *mcpdiscovery.Catalog
	pass := func() error {
		catalog, discoveryErr := mcpdiscovery.Discover(ctx, cfg, mcpdiscovery.ListTools, hc, logger, previous)
		if previous == nil && len(cfg.Servers) != 0 && len(catalog.Servers) == 0 {
			return errors.Join(discoveryErr, errors.New("no servers discovered, config not written"))
		}
		out, err := mcpdiscovery.Render(cfg, catalog, filepath.Dir(outPath))
		if err != nil {
			return errors.Join(discoveryErr, err)
		}
		changed, err := mcpdiscovery.WriteOutput(outPath, out)
		if err != nil {
			return errors.Join(discoveryErr, err)
		}
		previous = catalog
		logger.Info("discovery pass complete", "servers", len(catalog.Servers), "tools", catalog.ToolCount(),
			"written", changed, "out", outPath, "catalog", out.CatalogName)
		return discoveryErr
	}

	if interval <= 0 {
		return pass()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		// Partial discovery is published; render/write failures leave the prior output.
		if err := pass(); err != nil {
			logger.Error("discovery pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

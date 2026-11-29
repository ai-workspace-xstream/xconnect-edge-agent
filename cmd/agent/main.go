package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/agentmode"
	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/config"
	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/telemetry"
)

var (
	serviceName = "xconnect-edge-agent"
	gitCommit   = "unknown"
	buildDate   = "unknown"
)

func main() {
	configPath := flag.String("config", "account-agent.yaml", "path to configuration file")
	telemetryConfigPathFlag := flag.String("telemetry-config", "", "path to hot-reloadable telemetry.yaml (defaults to TELEMETRY_CONFIG_PATH or sibling telemetry.yaml)")
	managedConfig := flag.Bool("managed-config", false, "load the provisioned configuration snapshot alongside the bootstrap file")
	showVersion := flag.Bool("v", false, "print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("%s %s %s\n", serviceName, gitCommit, buildDate)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	configs, err := config.LoadAll(*configPath, *managedConfig)
	if err != nil {
		logger.Error("failed to load configuration", "path", *configPath, "err", err)
		os.Exit(1)
	}

	telPath := resolveTelemetryConfigPath(*telemetryConfigPathFlag, *configPath)
	telOpts := buildTelemetryOptions(configs)
	if fc, loadErr := telemetry.LoadFileConfig(telPath); loadErr != nil {
		logger.Warn("failed to load telemetry.yaml; using base telemetry options", "path", telPath, "err", loadErr)
	} else if fc != nil {
		telOpts = telemetry.MergeFileConfig(telOpts, fc)
	}
	shutdownTelemetry, telemetryErr := telemetry.InitWithOptions(context.Background(), gitCommit, telOpts)
	if telemetryErr != nil {
		logger.Warn("telemetry exporter initialization failed; continuing without export", "err", telemetryErr)
	} else {
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer shutdownCancel()
			if err := shutdownTelemetry(shutdownCtx); err != nil {
				logger.Warn("telemetry shutdown failed", "err", err)
			}
		}()
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Hot-reload tracing via fsnotify watcher on telemetry.yaml and SIGHUP (zero tunnel restarts).
	if telPath != "" {
		if watchErr := telemetry.WatchFile(ctx, telPath, func(enabled bool, provider string, reloadErr error) {
			if reloadErr != nil {
				logger.Warn("telemetry hot-reload via fsnotify failed", "path", telPath, "err", reloadErr)
				return
			}
			logger.Info("telemetry hot-reloaded via fsnotify", "path", telPath, "enabled", enabled, "provider", provider)
		}); watchErr != nil {
			logger.Warn("telemetry.yaml watcher unavailable; SIGHUP reload remains active", "path", telPath, "err", watchErr)
		}
	}
	sighupCh := make(chan os.Signal, 1)
	signal.Notify(sighupCh, syscall.SIGHUP)
	defer signal.Stop(sighupCh)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighupCh:
				enabled, provider, reloadErr := telemetry.ReloadFromFile(telPath)
				if reloadErr != nil {
					logger.Warn("telemetry hot-reload via SIGHUP failed", "path", telPath, "err", reloadErr)
					continue
				}
				logger.Info("telemetry hot-reloaded via SIGHUP", "path", telPath, "enabled", enabled, "provider", provider)
			}
		}
	}()

	if len(configs) == 1 {
		cfg := configs[0]
		if cfg.Mode != "" && cfg.Mode != "agent" {
			logger.Error("invalid run mode", "expected", "agent", "got", cfg.Mode)
			os.Exit(1)
		}
		logger.Info("starting agent", "id", cfg.Agent.ID, "role", cfg.Agent.EffectiveRole(), "resourceClass", cfg.Agent.ResourceClass, "teamId", cfg.Agent.TeamID, "pool", cfg.Agent.Pool)
		opts := agentmode.Options{
			Logger:  logger,
			Agent:   cfg.Agent,
			Xray:    cfg.Xray,
			Billing: cfg.Billing,
		}
		if err := agentmode.Run(ctx, opts); err != nil {
			logger.Error("agent runtime failed", "err", err)
			os.Exit(1)
		}
		return
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(configs))
	for _, cfg := range configs {
		if cfg.Mode != "" && cfg.Mode != "agent" {
			logger.Error("invalid run mode", "id", cfg.Agent.ID, "expected", "agent", "got", cfg.Mode)
			os.Exit(1)
		}
		profileLogger := logger.With("profile", cfg.Agent.ID, "role", cfg.Agent.EffectiveRole())
		profileLogger.Info("starting agent profile", "id", cfg.Agent.ID, "role", cfg.Agent.EffectiveRole(), "resourceClass", cfg.Agent.ResourceClass, "teamId", cfg.Agent.TeamID, "pool", cfg.Agent.Pool)
		opts := agentmode.Options{
			Logger:  profileLogger,
			Agent:   cfg.Agent,
			Xray:    cfg.Xray,
			Billing: cfg.Billing,
		}
		wg.Add(1)
		go func(id string, runOpts agentmode.Options) {
			defer wg.Done()
			if runErr := agentmode.Run(ctx, runOpts); runErr != nil && ctx.Err() == nil {
				errCh <- fmt.Errorf("profile %s: %w", id, runErr)
				cancel()
			}
		}(cfg.Agent.ID, opts)
	}
	wg.Wait()
	close(errCh)
	for runErr := range errCh {
		logger.Error("agent runtime failed", "err", runErr)
		os.Exit(1)
	}

	logger.Info("agent shutdown complete")
}

func resolveTelemetryConfigPath(flagValue, configPath string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("TELEMETRY_CONFIG_PATH")); v != "" {
		return v
	}
	if dir := filepath.Dir(strings.TrimSpace(configPath)); dir != "" && dir != "." {
		return filepath.Join(dir, "telemetry.yaml")
	}
	return "telemetry.yaml"
}

func buildTelemetryOptions(configs []*config.Config) telemetry.Options {
	if len(configs) == 0 || configs[0] == nil {
		return telemetry.Options{}
	}
	cfg := configs[0]
	proxyDomain := strings.TrimSpace(cfg.Agent.Domain)
	if proxyDomain == "" {
		proxyDomain = strings.TrimSpace(cfg.Agent.EntryPoint)
	}
	return telemetry.Options{
		Provider:            cfg.Telemetry.Provider,
		ServiceName:         cfg.Telemetry.ServiceName,
		Env:                 cfg.Telemetry.Env,
		ProxyDomain:         proxyDomain,
		OTelEnabled:         cfg.Telemetry.OTel.Enabled,
		OTelEndpoint:        cfg.Telemetry.OTel.Endpoint,
		OTelTracesEndpoint:  cfg.Telemetry.OTel.TracesEndpoint,
		OTelMetricsEndpoint: cfg.Telemetry.OTel.MetricsEndpoint,
		DDTraceEnabled:      cfg.Telemetry.DDTrace.Enabled,
		DDAgentHost:         cfg.Telemetry.DDTrace.AgentHost,
		DDAgentPort:         cfg.Telemetry.DDTrace.AgentPort,
	}
}

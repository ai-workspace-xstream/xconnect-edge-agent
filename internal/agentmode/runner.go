package agentmode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/agentproto"
	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/config"
	"github.com/ai-workspace-xstream/xconnect-edge-agent/internal/xrayconfig"
)

// Options configures the agent runtime.
type Options struct {
	Logger  *slog.Logger
	Agent   config.Agent
	Xray    config.Xray
	Billing config.Billing
}

// Run launches the agent mode control loop. It blocks until the context is
// cancelled or a fatal error occurs during setup.
func Run(ctx context.Context, opts Options) error {
	if ctx == nil {
		return errors.New("context is required")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	controllerURL := strings.TrimSpace(opts.Agent.ControllerURL)
	if controllerURL == "" {
		return errors.New("agent.controllerUrl is required")
	}
	token := strings.TrimSpace(opts.Agent.APIToken)
	if token == "" {
		return errors.New("agent.apiToken is required")
	}
	if opts.Agent.ResourceClass == "team" && len(opts.Agent.AllowedEmails) > 0 {
		return errors.New("team nodes do not support allowedEmails")
	}
	if opts.Agent.ResourceClass == "custom" && len(opts.Agent.AllowedEmails) == 0 {
		return errors.New("custom agent requires a non-empty allowedEmails list")
	}
	if err := opts.Agent.ValidateUserScope(); err != nil {
		return err
	}
	if err := opts.Agent.ValidateRole(); err != nil {
		return err
	}

	syncInterval := opts.Agent.SyncInterval
	if syncInterval <= 0 {
		syncInterval = opts.Xray.Sync.Interval
	}
	if syncInterval <= 0 {
		syncInterval = 10 * time.Minute
	}

	statusInterval := opts.Agent.StatusInterval
	if statusInterval <= 0 {
		statusInterval = time.Minute
	}

	httpTimeout := opts.Agent.HTTPTimeout
	if httpTimeout <= 0 {
		httpTimeout = 15 * time.Second
	}

	if opts.Billing.Enabled {
		billingTimeout := opts.Billing.HTTPTimeout
		if billingTimeout <= 0 {
			billingTimeout = httpTimeout
		}
		collectInterval := opts.Billing.CollectInterval
		if collectInterval <= 0 {
			collectInterval = time.Minute
		}
		reconcileInterval := opts.Billing.ReconcileInterval
		if reconcileInterval <= 0 {
			reconcileInterval = 5 * time.Minute
		}

		billingClient, err := NewBillingClient(opts.Billing.BaseURL, billingTimeout)
		if err != nil {
			return err
		}
		startBillingSchedulers(ctx, billingClient, billingScheduleConfig{
			httpTimeout:       billingTimeout,
			collectInterval:   collectInterval,
			reconcileInterval: reconcileInterval,
		}, logger)
	}

	client, err := NewClient(controllerURL, token, ClientOptions{
		Timeout:            httpTimeout,
		InsecureSkipVerify: opts.Agent.TLS.InsecureSkipVerify,
		UserAgent:          buildUserAgent(opts.Agent.ID),
		AgentID:            opts.Agent.ID,
		NodeID:             opts.Agent.NodeID,
		AllowedEmails:      opts.Agent.AllowedEmails,
		CustomAllowFree:    opts.Agent.CustomAllowFree,
		ResourceClass:      opts.Agent.ResourceClass,
		TeamID:             opts.Agent.TeamID,
	})
	if err != nil {
		return err
	}

	tracker := newSyncTracker()
	stopFuncs := make([]func(context.Context) error, 0)
	syncers := make([]*xrayconfig.PeriodicSyncer, 0)

	// The legacy Xray synchronizer owns Agent Proxy runtime configuration. A
	// Gateway or One agent must never rewrite it: their Xray and WireGuard
	// processes are owned by xconnect-gateway/xconnect-one respectively.
	// Those roles still authenticate and report their control-plane health.
	if !agentOwnsXraySync(opts.Agent) {
		if gatewayControlSyncEnabled(opts.Agent) {
			stopGatewaySync, err := startGatewayControlSyncer(ctx, opts.Agent, syncInterval, httpTimeout, tracker, logger)
			if err != nil {
				return err
			}
			stopFuncs = append(stopFuncs, stopGatewaySync)
		} else {
			logger.Info("external data-plane role; skipping agent-proxy Xray synchronization", "role", opts.Agent.EffectiveRole())
			tracker.MarkSuccess(time.Now().UTC())
		}
	} else {
		source := NewHTTPClientSource(client, tracker)
		source.allowedEmails = opts.Agent.AllowedEmails
		userConfigSyncInterval := userConfigSyncInterval(syncInterval)

		// If no targets are defined, fallback to the legacy single target.
		targets := opts.Xray.Sync.Targets
		if len(targets) == 0 {
			if opts.Xray.Sync.OutputPath != "" {
				targets = append(targets, config.SyncTarget{
					Name:            "default",
					OutputPath:      opts.Xray.Sync.OutputPath,
					TemplatePath:    opts.Xray.Sync.TemplatePath,
					ValidateCommand: opts.Xray.Sync.ValidateCommand,
					RestartCommand:  opts.Xray.Sync.RestartCommand,
				})
			}
		}

		if len(targets) == 0 {
			// Default to standard location if nothing is configured.
			targets = append(targets, config.SyncTarget{
				Name:       "default",
				OutputPath: "/usr/local/etc/xray/config.json",
			})
		}

		// One syncer renders every Agent Proxy target from the same
		// controller snapshot, so clients, tuning and revision never differ
		// between targets within a reconciliation.
		syncTargets := make([]xrayconfig.Target, 0, len(targets))
		for _, target := range targets {
			outputPath := strings.TrimSpace(target.OutputPath)
			if outputPath == "" {
				logger.Warn("skipping sync target with empty output path", "name", target.Name)
				continue
			}

			generator := xrayconfig.Generator{
				Definition:   xrayconfig.DefaultDefinition(),
				OutputPath:   outputPath,
				Domain:       opts.Agent.Domain,
				RoutingPool:  resolveRoutingPool(opts.Agent),
				PricingGroup: strings.TrimSpace(opts.Agent.PricingGroup),
			}
			if templatePath := strings.TrimSpace(target.TemplatePath); templatePath != "" {
				payload, err := os.ReadFile(templatePath)
				if err != nil {
					return fmt.Errorf("load xray template %s: %w", templatePath, err)
				}
				generator.Definition = xrayconfig.JSONDefinition{Raw: append([]byte(nil), payload...)}
			}

			syncTargets = append(syncTargets, xrayconfig.Target{
				Name:            target.Name,
				Generator:       generator,
				ValidateCommand: target.ValidateCommand,
				RestartCommand:  target.RestartCommand,
			})
		}

		if len(syncTargets) > 0 {
			syncer, err := xrayconfig.NewPeriodicSyncer(xrayconfig.PeriodicOptions{
				Logger:      logger.With("component", "agent-xray-sync"),
				Interval:    userConfigSyncInterval,
				Source:      source,
				Targets:     syncTargets,
				LocalTuning: opts.Xray.Sync.Tuning,
				OnSync: func(result xrayconfig.SyncResult) {
					if result.Error != nil {
						tracker.MarkError(result.Error, result.CompletedAt)
						return
					}
					tracker.MarkSuccess(result.CompletedAt)
				},
			})
			if err != nil {
				return err
			}

			stopSync, err := syncer.Start(ctx)
			if err != nil {
				return err
			}
			stopFuncs = append(stopFuncs, stopSync)
			syncers = append(syncers, syncer)
		}

		// Controller events are the primary trigger. User state is reconciled on the
		// configured syncInterval (defaulting to 30s when unset) if the stream
		// misses an event or disconnects.
		go runUserConfigEventWatcher(ctx, client, syncers, logger)
	}

	defer func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, stop := range stopFuncs {
			if err := stop(waitCtx); err != nil {
				logger.Warn("xray syncer shutdown", "err", err)
			}
		}
	}()

	reporterCtx, reporterCancel := context.WithCancel(ctx)
	defer reporterCancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runStatusReporter(reporterCtx, client, tracker, opts.Agent, statusInterval, syncInterval, logger)
	}()

	<-ctx.Done()
	reporterCancel()
	wg.Wait()
	return nil
}

func userConfigSyncInterval(configured time.Duration) time.Duration {
	const fallback = 30 * time.Second
	if configured <= 0 {
		return fallback
	}
	return configured
}

func agentOwnsXraySync(agent config.Agent) bool {
	return agent.EffectiveRole() == config.RoleAgentProxy
}

func resolveRoutingPool(agent config.Agent) string {
	if mapped := xrayconfig.MapResourceClassToRoutingPool(agent.ResourceClass); mapped != "" {
		return mapped
	}
	return strings.TrimSpace(agent.Pool)
}

func runUserConfigEventWatcher(ctx context.Context, client *Client, syncers []*xrayconfig.PeriodicSyncer, logger *slog.Logger) {
	runUserConfigEventWatcherWithRetry(ctx, client, syncers, logger, 30*time.Second)
}

func runUserConfigEventWatcherWithRetry(ctx context.Context, client *Client, syncers []*xrayconfig.PeriodicSyncer, logger *slog.Logger, retryDelay time.Duration) {
	seenRevisions := newUserConfigRevisionDeduper(128)
	for ctx.Err() == nil {
		err := client.WatchUserConfigEvents(ctx, func(revision string) {
			if !seenRevisions.Add(revision) {
				return
			}
			logger.Info("controller user-config event received", "revision", revision)
			for _, syncer := range syncers {
				syncer.Trigger()
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Warn("controller user-config event stream unavailable; periodic fallback remains active", "err", err)
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type userConfigRevisionDeduper struct {
	limit int
	seen  map[string]struct{}
	order []string
}

func newUserConfigRevisionDeduper(limit int) *userConfigRevisionDeduper {
	return &userConfigRevisionDeduper{limit: limit, seen: make(map[string]struct{})}
}

func (d *userConfigRevisionDeduper) Add(revision string) bool {
	if revision == "" {
		return false
	}
	if _, exists := d.seen[revision]; exists {
		return false
	}
	d.seen[revision] = struct{}{}
	d.order = append(d.order, revision)
	if len(d.order) > d.limit {
		delete(d.seen, d.order[0])
		d.order = d.order[1:]
	}
	return true
}

func buildUserAgent(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "xcontrol-agent"
	}
	return fmt.Sprintf("xcontrol-agent/%s", id)
}

func runStatusReporter(ctx context.Context, client *Client, tracker *syncTracker, agent config.Agent, interval, syncInterval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	trafficFailed := false

	send := func() {
		snapshot := tracker.Snapshot()
		report := buildStatusReport(agent, snapshot, syncInterval)
		if agent.TrafficInterface != "" {
			sample, err := sampleNodeTraffic(agent.TrafficInterface)
			if err != nil && !trafficFailed {
				logger.Warn("node traffic counters unavailable", "interface", agent.TrafficInterface, "err", err)
			}
			trafficFailed = err != nil
			report.NodeTraffic = sample
		}
		if err := client.ReportStatus(ctx, report); err != nil {
			logger.Warn("failed to report agent status", "err", err)
		}
	}

	send()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			send()
		case <-tracker.changes:
			send()
		}
	}
}

func buildStatusReport(agent config.Agent, snapshot trackerSnapshot, syncInterval time.Duration) agentproto.StatusReport {
	healthy := snapshot.LastError == "" && !snapshot.LastSuccess.IsZero()
	// A fetched managed-team revision is not an applied revision. Do not
	// acknowledge reassignment until all Xray targets finish reconciliation.
	if agent.ResourceClass == "team" && snapshot.LastSuccess.Before(snapshot.LastFetch) {
		healthy = false
	}

	running := false
	var lastSyncPtr *time.Time
	if !snapshot.LastSuccess.IsZero() {
		running = time.Since(snapshot.LastSuccess) <= 3*syncInterval
		last := snapshot.LastSuccess
		lastSyncPtr = &last
	}

	report := agentproto.StatusReport{
		AgentID:      agent.ID,
		Role:         agent.EffectiveRole(),
		Healthy:      healthy,
		Message:      snapshot.LastError,
		HeartbeatAt:  time.Now().UTC(),
		Users:        snapshot.Clients,
		SyncRevision: snapshot.Revision,
		Xray: agentproto.XrayStatus{
			AllowedEmails:   agent.AllowedEmails,
			CustomAllowFree: agent.CustomAllowFree,
			ResourceClass:   agent.ResourceClass,
			TeamID:          agent.TeamID,
			Running:         running,
			Clients:         snapshot.Clients,
			LastSync: func() *time.Time {
				if lastSyncPtr == nil {
					return nil
				}
				copy := *lastSyncPtr
				return &copy
			}(),
			NodeID:       firstNonEmpty(strings.TrimSpace(agent.NodeID), strings.TrimSpace(agent.ID)),
			NetworkID:    strings.TrimSpace(agent.NetworkID),
			Region:       strings.TrimSpace(agent.Region),
			Pool:         strings.TrimSpace(agent.Pool),
			EntryPoint:   firstNonEmpty(strings.TrimSpace(agent.EntryPoint), strings.TrimSpace(agent.Domain)),
			OpenToUsers:  agent.OpenToUsers,
			Provider:     strings.TrimSpace(agent.Provider),
			Product:      strings.TrimSpace(agent.Product),
			LineCode:     strings.TrimSpace(agent.LineCode),
			PricingGroup: strings.TrimSpace(agent.PricingGroup),
			StatsEnabled: agent.StatsEnabled,
			XrayRevision: snapshot.Revision,
		},
	}

	if agent.EffectiveRole() != config.RoleAgentProxy && agent.OverlayStatusPath != "" {
		report.Overlay = readOverlayStatus(agent)
		if report.Overlay == nil {
			report.Healthy = false
			report.Message = "overlay runtime status unavailable or stale"
		} else {
			report.Healthy = report.Overlay.Healthy
		}
	}
	if agent.EffectiveRole() == config.RoleGateway {
		report.GatewayTelemetry = readGatewayTelemetry(agent)
		if report.GatewayTelemetry != nil {
			if report.SyncRevision == "" {
				report.SyncRevision = fmt.Sprint(report.GatewayTelemetry.AppliedGeneration)
			}
			if report.Xray.XrayRevision == "" {
				report.Xray.XrayRevision = report.SyncRevision
			}
			connected := 0
			for _, peer := range report.GatewayTelemetry.Peers {
				if peer.Connected {
					connected++
				}
			}
			report.Users = connected
			report.Xray.Clients = connected
		}
	}
	return report
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

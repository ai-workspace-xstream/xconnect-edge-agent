//go:build !no_apm

package telemetry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
)

var (
	tracingEnabled  atomic.Bool
	ddTracerStarted atomic.Bool
	otelStarted     atomic.Bool

	reloadMu         sync.Mutex
	runtimeBaseOpts  Options
	runtimeVersion   string
	runtimeShutdowns []func(context.Context) error
)

// FileConfig represents the hot-reloadable /etc/agent/telemetry.yaml file.
type FileConfig struct {
	Enabled     *bool             `yaml:"enabled,omitempty"`
	Provider    string            `yaml:"provider,omitempty"`
	ServiceName string            `yaml:"service_name,omitempty"`
	Env         string            `yaml:"env,omitempty"`
	DDTrace     FileDDTraceConfig `yaml:"ddtrace,omitempty"`
	OTel        FileOTelConfig    `yaml:"otel,omitempty"`
}

// FileDDTraceConfig configures Datadog/Guance DDTrace settings in telemetry.yaml.
type FileDDTraceConfig struct {
	Enabled   *bool  `yaml:"enabled,omitempty"`
	AgentURL  string `yaml:"agent_url,omitempty"`
	AgentHost string `yaml:"agent_host,omitempty"`
	AgentPort string `yaml:"agent_port,omitempty"`
}

// FileOTelConfig configures OpenTelemetry settings in telemetry.yaml.
type FileOTelConfig struct {
	Enabled         *bool  `yaml:"enabled,omitempty"`
	Endpoint        string `yaml:"endpoint,omitempty"`
	TracesEndpoint  string `yaml:"traces_endpoint,omitempty"`
	MetricsEndpoint string `yaml:"metrics_endpoint,omitempty"`
}

// IsTracingEnabled reports whether live span generation and HTTP trace propagation
// are currently enabled (lock-free atomic read).
func IsTracingEnabled() bool {
	return tracingEnabled.Load()
}

// SetTracingEnabled toggles the runtime tracing gate atomically without restarting.
func SetTracingEnabled(enabled bool) {
	tracingEnabled.Store(enabled)
}

// LoadFileConfig reads and parses telemetry.yaml. Returns (nil, nil) if the file does not exist.
func LoadFileConfig(path string) (*FileConfig, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var fc FileConfig
	if err := yaml.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	return &fc, nil
}

// MergeFileConfig overlays a parsed telemetry.yaml onto base Options.
func MergeFileConfig(base Options, fc *FileConfig) Options {
	if fc == nil {
		return base
	}
	merged := base
	if v := strings.TrimSpace(fc.Provider); v != "" {
		merged.Provider = v
	}
	if v := strings.TrimSpace(fc.ServiceName); v != "" {
		merged.ServiceName = v
	}
	if v := strings.TrimSpace(fc.Env); v != "" {
		merged.Env = v
	}
	if fc.DDTrace.Enabled != nil {
		v := *fc.DDTrace.Enabled
		merged.DDTraceEnabled = &v
	}
	if v := strings.TrimSpace(fc.DDTrace.AgentURL); v != "" {
		merged.DDAgentURL = v
	}
	if v := strings.TrimSpace(fc.DDTrace.AgentHost); v != "" {
		merged.DDAgentHost = v
	}
	if v := strings.TrimSpace(fc.DDTrace.AgentPort); v != "" {
		merged.DDAgentPort = v
	}
	if fc.OTel.Enabled != nil {
		v := *fc.OTel.Enabled
		merged.OTelEnabled = &v
	}
	if v := strings.TrimSpace(fc.OTel.Endpoint); v != "" {
		merged.OTelEndpoint = v
	}
	if v := strings.TrimSpace(fc.OTel.TracesEndpoint); v != "" {
		merged.OTelTracesEndpoint = v
	}
	if v := strings.TrimSpace(fc.OTel.MetricsEndpoint); v != "" {
		merged.OTelMetricsEndpoint = v
	}
	// Master switch in telemetry.yaml overrides both backends when explicitly set.
	if fc.Enabled != nil {
		if !*fc.Enabled {
			f := false
			merged.DDTraceEnabled = &f
			merged.OTelEnabled = &f
			merged.Provider = ProviderNone
		} else if merged.DDTraceEnabled == nil && merged.OTelEnabled == nil {
			t := true
			merged.DDTraceEnabled = &t
		}
	}
	return merged
}

func resolveFromFileOverride(base Options, fc *FileConfig) (string, Options) {
	merged := MergeFileConfig(base, fc)
	if fc == nil {
		return ResolveTracingProviderWithOptions(merged), merged
	}
	// When telemetry.yaml explicitly sets enabled=false, disable immediately even if startup env had DD_TRACE_ENABLED=true.
	if fc.Enabled != nil && !*fc.Enabled {
		return ProviderNone, merged
	}
	if fc.DDTrace.Enabled != nil && !*fc.DDTrace.Enabled && (fc.OTel.Enabled == nil || !*fc.OTel.Enabled) {
		if strings.ToLower(strings.TrimSpace(fc.Provider)) != ProviderOTel {
			return ProviderNone, merged
		}
	}
	// When telemetry.yaml explicitly enables DDTrace or master switch, allow hot-enabling even if startup env had DD_TRACE_ENABLED=false.
	wantDD := (fc.DDTrace.Enabled != nil && *fc.DDTrace.Enabled) ||
		(fc.Enabled != nil && *fc.Enabled && strings.ToLower(strings.TrimSpace(merged.Provider)) != ProviderOTel)
	if wantDD {
		hasTarget := firstNonEmpty(merged.DDAgentURL, os.Getenv("DD_TRACE_AGENT_URL"), merged.DDAgentHost, os.Getenv("DD_AGENT_HOST")) != ""
		if hasTarget {
			return ProviderDDTrace, merged
		}
	}
	if fc.OTel.Enabled != nil && *fc.OTel.Enabled {
		hasOTel := firstNonEmpty(merged.OTelEndpoint, merged.OTelTracesEndpoint, merged.OTelMetricsEndpoint,
			os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != ""
		if hasOTel {
			return ProviderOTel, merged
		}
	}
	return ResolveTracingProviderWithOptions(merged), merged
}

// ReloadFromFile reads telemetry.yaml and atomically toggles live tracing without restarting
// the process or dropping active proxy connections.
func ReloadFromFile(path string) (bool, string, error) {
	fc, err := LoadFileConfig(path)
	if err != nil {
		return IsTracingEnabled(), ActiveProvider(), err
	}

	reloadMu.Lock()
	defer reloadMu.Unlock()

	provider, merged := resolveFromFileOverride(runtimeBaseOpts, fc)
	switch provider {
	case ProviderNone:
		tracingEnabled.Store(false)
		setActiveState(ProviderNone, defaultServiceName)
		return false, ProviderNone, nil

	case ProviderDDTrace:
		svc := DDTraceServiceName(merged)
		if !ddTracerStarted.Load() {
			shutdown, startErr := startDDTraceLocked(runtimeVersion, merged)
			if startErr != nil {
				tracingEnabled.Store(false)
				return false, ProviderNone, startErr
			}
			runtimeShutdowns = append(runtimeShutdowns, shutdown)
		} else {
			setActiveState(ProviderDDTrace, svc)
		}
		tracingEnabled.Store(true)
		return true, ProviderDDTrace, nil

	case ProviderOTel:
		svc := OTelServiceName(merged)
		if !otelStarted.Load() {
			shutdown, startErr := initOTel(context.Background(), runtimeVersion, merged)
			if startErr != nil {
				tracingEnabled.Store(false)
				return false, ProviderNone, startErr
			}
			otelStarted.Store(true)
			runtimeShutdowns = append(runtimeShutdowns, shutdown)
		} else {
			setActiveState(ProviderOTel, svc)
		}
		tracingEnabled.Store(true)
		return true, ProviderOTel, nil

	default:
		tracingEnabled.Store(false)
		setActiveState(ProviderNone, defaultServiceName)
		return false, ProviderNone, nil
	}
}

// ActiveProvider returns the currently active tracing backend ("otel", "ddtrace", or "none").
func ActiveProvider() string {
	p, _ := getActiveState()
	return p
}

// WatchFile watches the parent directory of path via fsnotify so atomic config updates
// (e.g., Ansible template deployment or symlink swaps) reload tracing live without restart.
func WatchFile(ctx context.Context, path string, onReload func(enabled bool, provider string, err error)) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return err
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	if _, statErr := os.Stat(dir); statErr != nil {
		return statErr
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := watcher.Add(dir); err != nil {
		_ = watcher.Close()
		return err
	}

	go func() {
		defer watcher.Close()
		var debounce *time.Timer
		var debounceCh <-chan time.Time
		trigger := func() {
			if debounce == nil {
				debounce = time.NewTimer(150 * time.Millisecond)
				debounceCh = debounce.C
			} else {
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
				debounce.Reset(150 * time.Millisecond)
			}
		}

		for {
			select {
			case <-ctx.Done():
				if debounce != nil {
					debounce.Stop()
				}
				return
			case ev, ok := <-watcher.Events:
				if !ok {
					return
				}
				evBase := filepath.Base(ev.Name)
				if evBase != base && evBase != "..data" {
					continue
				}
				if ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create) || ev.Has(fsnotify.Rename) || ev.Has(fsnotify.Remove) {
					trigger()
				}
			case <-debounceCh:
				debounceCh = nil
				enabled, provider, reloadErr := ReloadFromFile(absPath)
				if onReload != nil {
					onReload(enabled, provider, reloadErr)
				}
			case watchErr, ok := <-watcher.Errors:
				if !ok {
					return
				}
				if onReload != nil {
					onReload(IsTracingEnabled(), ActiveProvider(), watchErr)
				}
			}
		}
	}()
	return nil
}

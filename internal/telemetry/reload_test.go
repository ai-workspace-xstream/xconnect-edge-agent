//go:build !no_apm

package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestReloadFromFileAndDynamicTransportGate(t *testing.T) {
	t.Setenv("TRACING_PROVIDER", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("DD_TRACE_ENABLED", "false")
	t.Setenv("DD_AGENT_HOST", "")
	t.Setenv("DD_TRACE_AGENT_URL", "")

	// Fake DataKit DDTrace sink so tracer.Start can flush safely if triggered.
	dk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer dk.Close()

	var sawDDHeader atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-datadog-trace-id") != "" {
			sawDDHeader.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	dir := t.TempDir()
	telFile := filepath.Join(dir, "telemetry.yaml")
	if err := os.WriteFile(telFile, []byte("enabled: false\nddtrace:\n  enabled: false\n  agent_url: "+dk.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	shutdown, err := InitWithOptions(context.Background(), "test-ver", Options{ProxyDomain: "jp-test.svc.plus"})
	if err != nil {
		t.Fatalf("InitWithOptions failed: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	// Long-lived client created while tracing is disabled.
	client := WrapHTTPClient(&http.Client{Timeout: 2 * time.Second})
	if IsTracingEnabled() {
		t.Fatalf("expected tracing disabled at startup")
	}

	// Request while disabled must not inject x-datadog-trace-id.
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("request while disabled failed: %v", err)
	}
	_ = resp.Body.Close()
	if sawDDHeader.Load() {
		t.Fatalf("unexpected x-datadog-trace-id header while tracing disabled")
	}

	// Hot-enable via telemetry.yaml (simulating Ansible template + SIGHUP).
	if err := os.WriteFile(telFile, []byte("enabled: true\nddtrace:\n  enabled: true\n  agent_url: "+dk.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	enabled, provider, err := ReloadFromFile(telFile)
	if err != nil {
		t.Fatalf("ReloadFromFile(enable) error: %v", err)
	}
	if !enabled || provider != ProviderDDTrace || !IsTracingEnabled() {
		t.Fatalf("expected ddtrace enabled after reload, got enabled=%v provider=%q", enabled, provider)
	}

	// Same long-lived client now propagates trace headers without restart.
	ctx, sp := StartSpan(context.Background(), "edge.sync.test")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, backend.URL, nil)
	resp, err = client.Do(req)
	sp.End()
	if err != nil {
		t.Fatalf("request while enabled failed: %v", err)
	}
	_ = resp.Body.Close()
	if !sawDDHeader.Load() {
		t.Fatalf("expected x-datadog-trace-id header after hot-enabling telemetry.yaml")
	}

	// Hot-disable back to false.
	sawDDHeader.Store(false)
	if err := os.WriteFile(telFile, []byte("enabled: false\nddtrace:\n  enabled: false\n  agent_url: "+dk.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	enabled, provider, err = ReloadFromFile(telFile)
	if err != nil {
		t.Fatalf("ReloadFromFile(disable) error: %v", err)
	}
	if enabled || provider != ProviderNone || IsTracingEnabled() {
		t.Fatalf("expected disabled after second reload, got enabled=%v provider=%q", enabled, provider)
	}
	resp, err = client.Get(backend.URL)
	if err != nil {
		t.Fatalf("request after disable failed: %v", err)
	}
	_ = resp.Body.Close()
	if sawDDHeader.Load() {
		t.Fatalf("unexpected x-datadog-trace-id header after hot-disabling telemetry.yaml")
	}
}

func TestWatchFileTriggersHotReload(t *testing.T) {
	t.Setenv("TRACING_PROVIDER", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("DD_TRACE_ENABLED", "false")

	dk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer dk.Close()

	dir := t.TempDir()
	telFile := filepath.Join(dir, "telemetry.yaml")
	if err := os.WriteFile(telFile, []byte("enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	shutdown, err := InitWithOptions(context.Background(), "test-ver", Options{ProxyDomain: "ph-test.svc.plus"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reloadedCh := make(chan bool, 4)
	if err := WatchFile(ctx, telFile, func(enabled bool, _ string, reloadErr error) {
		if reloadErr == nil {
			reloadedCh <- enabled
		}
	}); err != nil {
		t.Fatalf("WatchFile failed: %v", err)
	}

	// Atomic write+rename like Ansible template deployment.
	tmpFile := filepath.Join(dir, "telemetry.yaml.tmp")
	if err := os.WriteFile(tmpFile, []byte("enabled: true\nddtrace:\n  enabled: true\n  agent_url: "+dk.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpFile, telFile); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-reloadedCh:
		if !got || !IsTracingEnabled() {
			t.Fatalf("expected WatchFile to hot-enable tracing, got=%v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for WatchFile reload callback")
	}
}

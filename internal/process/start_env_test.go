package process

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// TestProcess_HelperUpstream is not a test. The start-env tests launch this
// test binary as the upstream: it records PLACE_TEST (or "unset") into the
// file named by HELPER_OUT, then serves /health until it is stopped.
func TestProcess_HelperUpstream(t *testing.T) {
	out, addr := os.Getenv("HELPER_OUT"), os.Getenv("HELPER_ADDR")
	if out == "" || addr == "" {
		t.Skip("helper process only")
	}
	val, ok := os.LookupEnv("PLACE_TEST")
	if !ok {
		val = "unset"
	}
	root, err := os.OpenRoot(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := root.WriteFile(filepath.Base(out), []byte(val), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Error(err)
	}
}

// startedEnv starts p, waits for it, returns what the upstream saw for
// PLACE_TEST, and stops it again.
func startedEnv(t *testing.T, p *ProcessCommand, out string) string {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := root.Remove(filepath.Base(out)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := p.EnsureReady(t.Context(), testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	got, err := root.ReadFile(filepath.Base(out))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	return string(got)
}

func newHelperProcess(t *testing.T, extraEnv ...string) (*ProcessCommand, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir() + "/seen"
	port := getFreePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                exe + " -test.run=^TestProcess_HelperUpstream$ -test.timeout=60s",
		Proxy:              "http://" + addr,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		Env:                append([]string{"HELPER_OUT=" + out, "HELPER_ADDR=" + addr}, extraEnv...),
	})
	t.Cleanup(func() {
		if err := p.Stop(testStopTimeout); err != nil {
			t.Errorf("stopping helper: %v", err)
		}
	})
	return p, out
}

// The extra env reaches the next start and no start after it.
func TestProcess_StartEnv_AppliesToNextStartOnly(t *testing.T) {
	p, out := newHelperProcess(t)

	p.SetStartEnv([]string{"PLACE_TEST=first"})
	if got := startedEnv(t, p, out); got != "first" {
		t.Fatalf("first start saw PLACE_TEST=%q, want first", got)
	}
	if got := startedEnv(t, p, out); got != "unset" {
		t.Fatalf("second start saw PLACE_TEST=%q, want unset", got)
	}
}

// Without SetStartEnv the environment is exactly the configured one.
func TestProcess_StartEnv_UnsetChangesNothing(t *testing.T) {
	p, out := newHelperProcess(t, "PLACE_TEST=configured")
	if got := startedEnv(t, p, out); got != "configured" {
		t.Fatalf("saw PLACE_TEST=%q, want configured", got)
	}
}

// The one-shot env wins over a configured value for the same key.
func TestProcess_StartEnv_OverridesConfiguredEnv(t *testing.T) {
	p, out := newHelperProcess(t, "PLACE_TEST=configured")
	p.SetStartEnv([]string{"PLACE_TEST=placed"})
	if got := startedEnv(t, p, out); got != "placed" {
		t.Fatalf("saw PLACE_TEST=%q, want placed", got)
	}
}

// SetStartEnv(nil) clears an env no start has consumed.
func TestProcess_StartEnv_NilClearsPending(t *testing.T) {
	p, out := newHelperProcess(t)
	p.SetStartEnv([]string{"PLACE_TEST=stale"})
	p.SetStartEnv(nil)
	if got := startedEnv(t, p, out); got != "unset" {
		t.Fatalf("saw PLACE_TEST=%q, want unset", got)
	}
}

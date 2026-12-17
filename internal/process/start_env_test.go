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
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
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
func startedEnv(t *testing.T, p *ProcessCommand, out string, env ...string) string {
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
	if err := p.EnsureReadyWithEnv(t.Context(), testStartTimeout, env); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	got := readSeen(t, out)
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	return got
}

// readSeen returns what the helper upstream recorded in out.
func readSeen(t *testing.T, out string) string {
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
	got, err := root.ReadFile(filepath.Base(out))
	if err != nil {
		t.Fatal(err)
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

	if got := startedEnv(t, p, out, "PLACE_TEST=first"); got != "first" {
		t.Fatalf("first start saw PLACE_TEST=%q, want first", got)
	}
	if got := startedEnv(t, p, out); got != "unset" {
		t.Fatalf("second start saw PLACE_TEST=%q, want unset", got)
	}
}

// Without request env the environment is exactly the configured one.
func TestProcess_StartEnv_UnsetChangesNothing(t *testing.T) {
	p, out := newHelperProcess(t, "PLACE_TEST=configured")
	if got := startedEnv(t, p, out); got != "configured" {
		t.Fatalf("saw PLACE_TEST=%q, want configured", got)
	}
}

// The one-shot env wins over a configured value for the same key.
func TestProcess_StartEnv_OverridesConfiguredEnv(t *testing.T) {
	p, out := newHelperProcess(t, "PLACE_TEST=configured")
	if got := startedEnv(t, p, out, "PLACE_TEST=placed"); got != "placed" {
		t.Fatalf("saw PLACE_TEST=%q, want placed", got)
	}
}

// A request on an already ready process drops its env rather than saving it.
func TestProcess_StartEnv_ReadyRequestDropsEnv(t *testing.T) {
	p, out := newHelperProcess(t)
	if err := p.EnsureReady(t.Context(), testStartTimeout); err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureReadyWithEnv(t.Context(), testStartTimeout, []string{"PLACE_TEST=stale"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatal(err)
	}
	if got := startedEnv(t, p, out); got != "unset" {
		t.Fatalf("saw PLACE_TEST=%q, want unset", got)
	}
}

func TestProcess_StartEnv_CancelAfterAcceptanceKeepsEnv(t *testing.T) {
	p, out := newHelperProcess(t)
	accepted := make(chan struct{}, 1)
	stopEvents := event.On(func(e swaputil.ProcessStateChangeEvent) {
		if e.ProcessName == p.id && e.NewState == string(StateStarting) {
			accepted <- struct{}{}
		}
	})
	defer stopEvents()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.EnsureReadyWithEnv(ctx, testStartTimeout, []string{"PLACE_TEST=placed"}) }()
	select {
	case <-accepted:
	case <-t.Context().Done():
		t.Fatal("start was not accepted")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureReadyWithEnv after cancel: %v", err)
	}
	if err := p.EnsureReady(t.Context(), testStartTimeout); err != nil {
		t.Fatalf("accepted start did not finish: %v", err)
	}
	if got := readSeen(t, out); got != "placed" {
		t.Fatalf("accepted start saw PLACE_TEST=%q, want placed", got)
	}
}

func TestProcess_StartEnv_CancelledDoStartLaunchesNothing(t *testing.T) {
	p, out := newHelperProcess(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := p.doStart(ctx, testStartTimeout, []string{"PLACE_TEST=placed"})
	if !errors.Is(result.err, ErrStartAborted) {
		t.Fatalf("doStart: %v, want ErrStartAborted", result.err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("cancelled start wrote output: %v", err)
	}
}

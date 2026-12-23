#!/usr/bin/env bash
# Plants the cases each semgrep rule here must report, and the cases it must leave
# alone, in a temporary folder and runs `semgrep scan --test` on them, so the
# scan is proven to bite. The plants are written here rather than committed
# because the repository's own scans would report them. Run it from the
# repository root.
set -euo pipefail

rules=.config/semgrep/hiss
plant="$(mktemp -d)"
trap 'rm -r "$plant"' EXIT
cp "$rules"/*.yml "$plant/"

# Assembled at run time so the planted calls do not appear in this file.
e="ev""al"
sh="s""h"

# Each fixture shares its rule file's name; `ruleid:` marks a line the rule
# must report, `ok:` a line it must not.
printf '%s\n' \
  'package hiss' '' 'import (' '	"context"' '	"os/exec"' ')' '' \
  'func shell(ctx context.Context, s string) error {' \
  '	// ruleid: hiss-08-go-shell-command' \
  "	if err := exec.Command(\"$sh\", \"-c\", s).Run(); err != nil {" \
  '		return err' '	}' \
  '	// ruleid: hiss-08-go-shell-command' \
  "	if err := exec.CommandContext(ctx, \"/bin/ba$sh\", \"-c\", s).Run(); err != nil {" \
  '		return err' '	}' \
  '	// ok: hiss-08-go-shell-command' \
  '	return exec.CommandContext(ctx, "echo", "-c", s).Run()' '}' \
  > "$plant/hiss-08-go.go"

printf '%s\n' \
  'export function dynamic(s: string): unknown {' \
  '  // ruleid: hiss-08-ts-string-timer' \
  '  setTimeout("tick()", 10);' \
  '  // ok: hiss-08-ts-string-timer' \
  '  setTimeout(() => s, 10);' \
  '  // ruleid: hiss-08-ts-eval' \
  '  const f = new Function("a", s);' \
  '  // ok: hiss-08-ts-eval' \
  '  const data = JSON.parse(s);' \
  '  // ruleid: hiss-08-ts-eval' \
  "  return $e(s) ?? f ?? data;" '}' \
  > "$plant/hiss-08-typescript.ts"

printf '%s\n' \
  '<script lang="ts">' \
  "  let { src }: { src: string } = \$props();" \
  '  // ruleid: hiss-08-svelte-eval' \
  '  const run = new Function(src);' \
  '  // ruleid: hiss-08-svelte-eval' \
  '  setTimeout("run()", 5);' \
  '  // ruleid: hiss-08-svelte-eval' \
  "  const value = $e(src);" \
  '  // ok: hiss-08-svelte-eval' \
  '  const ok = evaluate(src);' \
  '</script>' '' '<p>{run}{value}{ok}</p>' \
  > "$plant/hiss-08-svelte.svelte"

printf '%s\n' \
  '#!/usr/bin/env bash' "cmd=\"\$1\"" \
  '# ruleid: hiss-08-shell-eval' \
  "$e \"\$cmd\"" \
  '# ok: hiss-08-shell-eval' \
  "echo \"running $e with \$cmd\"" \
  '# ruleid: hiss-08-shell-eval' \
  "if true; then $e \"\$cmd\"; fi" \
  '# ruleid: hiss-08-shell-eval' \
  "x=\$($e \"\$cmd\")" \
  '# ruleid: hiss-08-shell-eval' \
  "echo \"\$x\" && $e \"\$cmd\"" \
  > "$plant/hiss-08-shell.sh"

# The suppression marker is assembled so this file does not carry one.
ns="#no""sec"
printf '%s\n' \
  'package hiss' '' 'import "os/exec"' '' \
  'func run(p string) error {' \
  '	// ruleid: nosec-without-reason' \
  "	_ = exec.Command(p).Run() // $ns" \
  '	// ruleid: nosec-without-reason' \
  "	_ = exec.Command(p).Run() // $ns G204" \
  '	// ruleid: nosec-without-reason' \
  "	_ = exec.Command(p).Run() // $ns -- operator config" \
  '	// ok: nosec-without-reason' \
  "	return exec.Command(p).Run() // $ns G204,G702 -- operator config argv, no shell" '}' \
  > "$plant/suppression-reason.go"

# The review-lesson cases. Some of its rules apply to *_test.go files only.
{
  printf '%s\n' 'package hiss' '' 'import (' '	"net/http"' '	"testing"' ')'
  printf '%s\n' \
    '' \
    'func xabFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("X-Accel-Buffering", "no")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func xabAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	w.Header().Set("X-Accel-Buffering", "no")' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func chunkedFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("Transfer-Encoding", "chunked")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func chunkedAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	w.Header().Set("Transfer-Encoding", "chunked")' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func keepAliveFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("Connection", "keep-alive")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func keepAliveAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	w.Header().Set("Connection", "keep-alive")' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func noCacheFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("Cache-Control", "no-cache")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func noCacheAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	w.Header().Set("Cache-Control", "no-cache")' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func eventStreamFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("Content-Type", "text/event-stream")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func eventStreamAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	w.Header().Set("Content-Type", "text/event-stream")' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func helperFirst(w http.ResponseWriter) {' \
    '	// ruleid: go-stream-headers-before-flusher-check' \
    '	setSSEHeaders(w)' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func helperAfter(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	setSSEHeaders(w)' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func plainText(w http.ResponseWriter) {' \
    '	// ok: go-stream-headers-before-flusher-check' \
    '	w.Header().Set("Content-Type", "text/plain")' \
    '	f, ok := w.(http.Flusher)' \
    '	if !ok {' \
    '		return' \
    '	}' \
    '	f.Flush()' \
    '}'
  printf '%s\n' \
    '' \
    'func TestSignFatalf(t *testing.T) {' \
    '	n, err := read()' \
    '	// ruleid: go-test-sign-only-result' \
    '	if err != nil || n <= 0 {' \
    '		t.Fatalf("got %d, %v", n, err)' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestSignErrorf(t *testing.T) {' \
    '	n, err := read()' \
    '	// ruleid: go-test-sign-only-result' \
    '	if err != nil || n <= 0 {' \
    '		t.Errorf("got %d, %v", n, err)' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestExact(t *testing.T) {' \
    '	n, err := read()' \
    '	// ok: go-test-sign-only-result' \
    '	if err != nil || n != 7 {' \
    '		t.Fatalf("got %d, %v", n, err)' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestPid(t *testing.T) {' \
    '	pid, err := read()' \
    '	// ok: go-test-sign-only-result' \
    '	if err != nil || pid <= 0 {' \
    '		t.Fatalf("got %d, %v", pid, err)' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestChildPID(t *testing.T) {' \
    '	childPID, err := read()' \
    '	// ok: go-test-sign-only-result' \
    '	if err != nil || childPID <= 0 {' \
    '		t.Errorf("got %d, %v", childPID, err)' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestOnlyFlushed(t *testing.T) {' \
    '	w := send()' \
    '	// ruleid: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestOnlyFlushedError(t *testing.T) {' \
    '	w := send()' \
    '	// ruleid: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Error("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestOnlyErrAndFlushed(t *testing.T) {' \
    '	w, err := trySend()' \
    '	if err != nil {' \
    '		t.Fatal(err)' \
    '	}' \
    '	// ruleid: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestAttemptedFatal(t *testing.T) {' \
    '	w := send()' \
    '	if w.writes != 1 {' \
    '		t.Fatal("write not attempted")' \
    '	}' \
    '	// ok: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestAttemptedFatalf(t *testing.T) {' \
    '	w := send()' \
    '	if w.writes != 1 {' \
    '		t.Fatalf("write not attempted")' \
    '	}' \
    '	// ok: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestAttemptedError(t *testing.T) {' \
    '	w := send()' \
    '	if w.writes != 1 {' \
    '		t.Error("write not attempted")' \
    '	}' \
    '	// ok: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  printf '%s\n' \
    '' \
    'func TestAttemptedErrorf(t *testing.T) {' \
    '	w := send()' \
    '	if w.writes != 1 {' \
    '		t.Errorf("write not attempted")' \
    '	}' \
    '	// ok: go-test-negative-only-flush' \
    '	if w.Flushed {' \
    '		t.Fatal("flushed")' \
    '	}' \
    '}'
  cat <<'GO'

func noStoreFirst(w http.ResponseWriter) {
	// ok: go-stream-headers-before-flusher-check
	w.Header().Set("Cache-Control", "no-store")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func aliasFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func aliasPlain(w http.ResponseWriter) {
	// ok: go-stream-headers-before-flusher-check
	h := w.Header()
	h.Set("Content-Type", "text/plain")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func addFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	w.Header().Add("X-Accel-Buffering", "no")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func charsetFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func TestBareSignFatal(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.Fatal("sign")
	}
}

func TestBareSignFatalf(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.Fatalf("got %d", n)
	}
}

func TestBareSignError(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.Error("sign")
	}
}

func TestBareSignErrorf(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.Errorf("got %d", n)
	}
}

func TestErrSignFatal(t *testing.T) {
	n, err := read()
	// ruleid: go-test-sign-only-result
	if err != nil || n <= 0 {
		t.Fatal("sign")
	}
}

func TestSignFirst(t *testing.T) {
	n, err := read()
	// ruleid: go-test-sign-only-result
	if n <= 0 || err != nil {
		t.Fatal("sign")
	}
}

func TestSignField(t *testing.T) {
	r := result()
	// ruleid: go-test-sign-only-result
	if r.TTLMs <= 0 {
		t.Errorf("ttl %d", r.TTLMs)
	}
}

func TestBarePid(t *testing.T) {
	pid := start()
	// ok: go-test-sign-only-result
	if pid <= 0 {
		t.Fatal("no process")
	}
}

func TestFlushedFatalf(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatalf("flushed %v", w)
	}
}

func TestFlushedErrorf(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Errorf("flushed %v", w)
	}
}

func TestCodeThenFlushed(t *testing.T) {
	w := send()
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestFlushedThenCode(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
}

func lowerCacheFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	w.Header().Set("cache-control", "no-cache")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func lowerTypeFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	w.Header().Set("content-type", "text/event-stream")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func helperCheckFirst(w http.ResponseWriter) {
	// ruleid: go-stream-headers-before-flusher-check
	w.Header().Set("X-Accel-Buffering", "no")
	f, ok := streamFlusher(w)
	if !ok {
		return
	}
	f.Flush()
}

func otherCheck(w http.ResponseWriter, m map[string]int) {
	// ok: go-stream-headers-before-flusher-check
	w.Header().Set("Connection", "keep-alive")
	n, ok := m["n"]
	if !ok {
		return
	}
	use(n)
}

func TestSignFail(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.Fail()
	}
}

func TestSignFailNow(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= 0 {
		t.FailNow()
	}
}

func TestSignAndExact(t *testing.T) {
	n := count()
	// ok: go-test-sign-only-result
	if n <= 0 || n != 7 {
		t.Fatalf("got %d", n)
	}
}

func TestSignAndOtherExact(t *testing.T) {
	n, m := counts()
	// ruleid: go-test-sign-only-result
	if n <= 0 || m != 7 {
		t.Fatalf("got %d, %d", n, m)
	}
}

func TestRapid(t *testing.T) {
	rapid := count()
	// ruleid: go-test-sign-only-result
	if rapid <= 0 {
		t.Fatal("sign")
	}
}

func TestProcessID(t *testing.T) {
	processID := start()
	// ok: go-test-sign-only-result
	if processID <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	if cmd.Process.Pid <= 0 {
		t.Fatal("no process")
	}
}

func TestFlushedFail(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fail()
	}
}

func TestFlushedFailNow(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.FailNow()
	}
}

func TestAttemptedFailNow(t *testing.T) {
	w := send()
	if w.writes != 1 {
		t.FailNow()
	}
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestAttemptedFail(t *testing.T) {
	w := send()
	if w.writes != 1 {
		t.Fail()
	}
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestOtherWriterCounted(t *testing.T) {
	w, other := sendBoth()
	if other.writes != 1 {
		t.Fatal("write not attempted")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestZeroWrites(t *testing.T) {
	w := send()
	if w.writes != 0 {
		t.Fatal("written")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func closeFirst(w http.ResponseWriter) {
	// ok: go-stream-headers-before-flusher-check
	w.Header().Set("Connection", "close")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func TestBelowOne(t *testing.T) {
	n := count()
	// ok: go-test-sign-only-result
	if n < 1 {
		t.Fatal("want at least one")
	}
}

func TestSignThenExact(t *testing.T) {
	n := count()
	// ok: go-test-sign-only-result
	if n <= 0 {
		t.Fatal("sign")
	}
	if n != 7 {
		t.Fatalf("got %d", n)
	}
}

func TestSomeWrite(t *testing.T) {
	w := send()
	if w.writes == 0 {
		t.Fatal("write not attempted")
	}
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestSomeWriteElsewhere(t *testing.T) {
	w, other := sendBoth()
	if other.writes == 0 {
		t.Fatal("write not attempted")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestTestifySign(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	assert.Positive(t, n)
	// ruleid: go-test-sign-only-result
	require.Positivef(t, n, "n")
	// ruleid: go-test-sign-only-result
	assert.Greater(t, n, 0, "msg")
	// ruleid: go-test-sign-only-result
	require.Greaterf(t, n, 0, "n")
	// ok: go-test-sign-only-result
	assert.Greater(t, n, 6)
	// ok: go-test-sign-only-result
	assert.GreaterOrEqual(t, n, 1)
	// ok: go-test-sign-only-result
	assert.Positive(t, cmd.Process.Pid)
	// ok: go-test-sign-only-result
	stats.Positive(t, n)
}

func TestTestifyFlushOnly(t *testing.T) {
	w := send()
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
	// ruleid: go-test-negative-only-flush
	require.Falsef(t, w.Flushed, "f")
	// ok: go-test-negative-only-flush
	assert.False(t, w.Closed)
}

func TestTestifyFlushCounted(t *testing.T) {
	w := send()
	require.Equal(t, 1, w.writes)
	// ok: go-test-negative-only-flush
	assert.False(t, w.Flushed)
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestTestifyFlushIfCounted(t *testing.T) {
	w := send()
	if w.writes != 1 {
		t.Fatal("writes")
	}
	// ok: go-test-negative-only-flush
	assert.False(t, w.Flushed)
}

func TestTestifyFlushSomeWrite(t *testing.T) {
	w := send()
	if w.writes == 0 {
		t.Fatal("writes")
	}
	// ok: go-test-negative-only-flush
	assert.False(t, w.Flushed)
}

func TestTestifyFlushOtherCounted(t *testing.T) {
	w, other := sendBoth()
	require.Equal(t, 1, other.writes)
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
}

func TestTestifyFlushZeroCount(t *testing.T) {
	w := send()
	require.Equal(t, 0, w.writes)
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
}

func TestTestifyFlushIfZeroCount(t *testing.T) {
	w := send()
	if w.writes != 0 {
		t.Fatal("writes")
	}
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
}

func delFirst(w http.ResponseWriter) {
	// ok: go-stream-headers-before-flusher-check
	w.Header().Del("X-Accel-Buffering")
	f, ok := w.(http.Flusher)
	if !ok {
		return
	}
	f.Flush()
}

func TestSignTypedZero(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	if n <= time.Duration(0) {
		t.Fatal("sign")
	}
	// ok: go-test-sign-only-result
	if n <= limit(10) {
		t.Fatal("small")
	}
}

func TestTestifyTypedZero(t *testing.T) {
	n := count()
	// ruleid: go-test-sign-only-result
	assert.Greater(t, n, int64(0))
	// ruleid: go-test-sign-only-result
	require.Greaterf(t, n, time.Duration(0), "n")
	// ruleid: go-test-sign-only-result
	assert.Greater(t, n, 0.0)
	// ok: go-test-sign-only-result
	assert.Greater(t, n, int64(10))
	// ok: go-test-sign-only-result
	assert.Greaterf(t, n, 6, "n")
}

func TestSignLogged(t *testing.T) {
	n := count()
	// ok: go-test-sign-only-result
	if n <= 0 {
		t.Log("sign")
	}
}

func TestTestifyProcessID(t *testing.T) {
	// ok: go-test-sign-only-result
	assert.Positive(t, processID)
	// ok: go-test-sign-only-result
	assert.Positive(t, process_id)
	// ok: go-test-sign-only-result
	assert.Positive(t, cmd.ProcessID)
}

func TestFlushedLogged(t *testing.T) {
	w := send()
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Log("flushed")
	}
}

func TestZeroCountIfEveryForm(t *testing.T) {
	w := send()
	if w.writes != 0 {
		t.Fatal("written")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatalf("flushed %v", w)
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Error("flushed")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Errorf("flushed %v", w)
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fail()
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.FailNow()
	}
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
	// ruleid: go-test-negative-only-flush
	assert.Falsef(t, w.Flushed, "f")
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Log("flushed")
	}
}

func TestZeroCountEqualEveryForm(t *testing.T) {
	w := send()
	require.Equal(t, 0, w.writes)
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatal("flushed")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fatalf("flushed %v", w)
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Error("flushed")
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Errorf("flushed %v", w)
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.Fail()
	}
	// ruleid: go-test-negative-only-flush
	if w.Flushed {
		t.FailNow()
	}
	// ruleid: go-test-negative-only-flush
	assert.False(t, w.Flushed)
	// ruleid: go-test-negative-only-flush
	assert.Falsef(t, w.Flushed, "f")
	// ok: go-test-negative-only-flush
	if w.Flushed {
		t.Log("flushed")
	}
}

func TestProcessIDNames(t *testing.T) {
	// ok: go-test-sign-only-result
	if childPID <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	assert.Positive(t, childPID)
	// ok: go-test-sign-only-result
	if childPid <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	assert.Positive(t, childPid)
	// ok: go-test-sign-only-result
	if childProcessID <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	assert.Positive(t, childProcessID)
	// ok: go-test-sign-only-result
	if childProcessId <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	assert.Positive(t, childProcessId)
	// ok: go-test-sign-only-result
	if child_pid <= 0 {
		t.Fatal("no process")
	}
	// ok: go-test-sign-only-result
	assert.Positive(t, child_pid)
}
GO
} > "$plant/review-lessons-go.go"

# semgrep skips a fixture without a rule file of the same name, and a rule
# file without a fixture, so each must have its partner.
unpaired=0
for f in "$plant"/*; do
  base="${f%.*}"
  if [[ "$f" == *.yml ]]; then
    partners=("$base".*)
    [[ "${#partners[@]}" -ge 2 ]] || { echo "no fixture for ${f##*/}" >&2; unpaired=1; }
  elif [[ ! -f "$base.yml" ]]; then
    echo "no rule file for fixture ${f##*/}" >&2
    unpaired=1
  fi
done
[[ "$unpaired" -eq 0 ]] || exit 1

semgrep scan --test --metrics=off --disable-version-check "$plant"

# `--test` ignores each rule's paths filter, so scan one planted defect under
# both kinds of name: the test rules must report it in *_test.go and only there.
scope="$plant/scope"
mkdir "$scope"
printf '%s\n' \
  'package hiss' '' 'import "testing"' '' \
  'func TestScope(t *testing.T) {' \
  '	w := send()' \
  '	if w.count <= 0 {' '		t.Fatal("sign")' '	}' \
  '	if w.Flushed {' '		t.Fatal("flushed")' '	}' '}' \
  | tee "$scope/plant_test.go" > "$scope/plant.go"
# The repository's own ignore list: semgrep's default one skips *_test.go.
cp .semgrepignore "$scope/"
(cd "$scope" && semgrep scan --config "$plant/review-lessons-go.yml" --json --quiet \
  --metrics=off --disable-version-check .) > "$plant/scope.json"
python3 - "$plant/scope.json" <<'PY'
import json
import os
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    report = json.load(handle)
got = sorted(
    (os.path.basename(item["path"]), item["check_id"].rsplit(".", 1)[-1])
    for item in report["results"]
)
want = [
    ("plant_test.go", "go-test-negative-only-flush"),
    ("plant_test.go", "go-test-sign-only-result"),
]
if report["errors"] or got != want:
    sys.exit(f"path filter: got {got}, want {want}, errors {report['errors']}")
print("path filter: test rules report *_test.go only")
PY

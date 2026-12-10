package deepreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCodexRunnerBuildCommandNewThread(t *testing.T) {
	runner := CodexRunner{CodexBin: "codex"}
	got := runner.buildCommand(nil)
	want := []string{
		"codex",
		"exec",
		"--skip-git-repo-check",
		"--json", "-",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected command:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestCodexRunnerBuildCommandResumeThread(t *testing.T) {
	runner := CodexRunner{CodexBin: "codex"}
	got := runner.buildCommand(&CodexContext{ThreadID: "thread-123"})
	want := []string{
		"codex",
		"exec",
		"resume", "thread-123",
		"--skip-git-repo-check",
		"--json", "-",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected command:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestCodexRunnerBuildCommandWithPinnedMulticodexProfile(t *testing.T) {
	runner := CodexRunner{CodexBin: "codex"}
	launcher := codexLauncher{
		Command: "multicodex",
		Args:    []string{"run", "beta", "--", "codex"},
		Display: "multicodex",
	}
	got := runner.buildCommandWithLauncher(launcher, &CodexContext{
		ThreadID:          "thread-123",
		MulticodexProfile: "beta",
	})
	want := []string{
		"multicodex",
		"run", "beta", "--", "codex",
		"exec",
		"resume", "thread-123",
		"--skip-git-repo-check",
		"--json", "-",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected command:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestCodexRunnerResolveLauncherPrefersPathMulticodex(t *testing.T) {
	t.Setenv(envRequireMulticodex, "")
	fakeBin := t.TempDir()
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := CodexRunner{CodexBin: "codex"}
	got, err := runner.resolveLauncher()
	if err != nil {
		t.Fatalf("resolveLauncher failed: %v", err)
	}
	if got.Display != "multicodex" {
		t.Fatalf("expected multicodex launcher, got %+v", got)
	}
	if got.Command != filepath.Join(fakeBin, "multicodex") {
		t.Fatalf("expected PATH multicodex launcher, got %q", got.Command)
	}
}

func TestCodexRunnerResolveLauncherFallsBackToCodex(t *testing.T) {
	t.Setenv(envRequireMulticodex, "")
	fakeBin := t.TempDir()
	writeExecutable(t, filepath.Join(fakeBin, "codex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin)

	runner := CodexRunner{CodexBin: "codex"}
	got, err := runner.resolveLauncher()
	if err != nil {
		t.Fatalf("resolveLauncher failed: %v", err)
	}
	if got.Display != "codex" {
		t.Fatalf("expected codex launcher, got %+v", got)
	}
	if got.Command != filepath.Join(fakeBin, "codex") {
		t.Fatalf("expected codex launcher path, got %q", got.Command)
	}
}

func TestCodexRunnerResolveLauncherRequiresMulticodex(t *testing.T) {
	fakeBin := t.TempDir()
	writeExecutable(t, filepath.Join(fakeBin, "codex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin)
	t.Setenv(envRequireMulticodex, "1")

	runner := CodexRunner{CodexBin: "codex"}
	_, err := runner.resolveLauncher()
	if err == nil {
		t.Fatal("expected multicodex requirement failure")
	}
	if !strings.Contains(err.Error(), envRequireMulticodex) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCodexRunnerResolveLauncherPrefersMulticodexOverExplicitCodexFallback(t *testing.T) {
	t.Setenv(envRequireMulticodex, "")
	fakeBin := t.TempDir()
	codexPath := filepath.Join(fakeBin, "custom-codex")
	writeExecutable(t, codexPath, "#!/bin/sh\nexit 0\n")
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := CodexRunner{CodexBin: codexPath}
	got, err := runner.resolveLauncher()
	if err != nil {
		t.Fatalf("resolveLauncher failed: %v", err)
	}
	if got.Display != "multicodex" {
		t.Fatalf("expected multicodex launcher to win when available, got %+v", got)
	}
	if got.Command != filepath.Join(fakeBin, "multicodex") {
		t.Fatalf("expected multicodex path, got %q", got.Command)
	}
}

func TestCodexRunnerResolveLauncherUsesExplicitCodexFallbackWhenMulticodexMissing(t *testing.T) {
	t.Setenv(envRequireMulticodex, "")
	fakeBin := t.TempDir()
	codexPath := filepath.Join(fakeBin, "custom-codex")
	writeExecutable(t, codexPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin)

	runner := CodexRunner{CodexBin: codexPath}
	got, err := runner.resolveLauncher()
	if err != nil {
		t.Fatalf("resolveLauncher failed: %v", err)
	}
	if got.Display != "codex" {
		t.Fatalf("expected codex fallback launcher, got %+v", got)
	}
	if got.Command != codexPath {
		t.Fatalf("expected custom codex path, got %q", got.Command)
	}
}

func TestCodexRunnerResolveLauncherForPinnedMulticodexProfile(t *testing.T) {
	fakeBin := t.TempDir()
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", fakeBin)

	runner := CodexRunner{CodexBin: "codex"}
	got, err := runner.resolveLauncherForContext(&CodexContext{MulticodexProfile: "beta"})
	if err != nil {
		t.Fatalf("resolveLauncherForContext failed: %v", err)
	}
	if got.Display != "multicodex" {
		t.Fatalf("expected multicodex launcher, got %+v", got)
	}
	wantArgs := []string{"run", "beta", "--", "codex"}
	if !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("unexpected launcher args: got=%#v want=%#v", got.Args, wantArgs)
	}
}

func TestReadSelectedMulticodexProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "selected-profile.json")
	payload, err := json.Marshal(struct {
		Profile string `json:"profile"`
	}{Profile: "beta"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := os.WriteFile(path, append(payload, '\n'), 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	if got := readSelectedMulticodexProfile(path); got != "beta" {
		t.Fatalf("expected beta profile, got %q", got)
	}
}

func TestReadSelectedMulticodexProfileRejectsSymlinkAndLeadingDash(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "profile.json")
	if err := os.WriteFile(outsideFile, []byte("{\"profile\":\"beta\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "selected-profile.json")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Fatal(err)
	}
	if got := readSelectedMulticodexProfile(link); got != "" {
		t.Fatalf("expected symlinked profile file to be rejected, got %q", got)
	}

	flagFile := filepath.Join(dir, "flag-profile.json")
	if err := os.WriteFile(flagFile, []byte("{\"profile\":\"--evil\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readSelectedMulticodexProfile(flagFile); got != "" {
		t.Fatalf("expected leading-dash profile to be rejected, got %q", got)
	}
}

func TestCodexRunnerRejectsLeadingDashThreadIDAndProfile(t *testing.T) {
	runner, prefix := fakeCodexRunner(t, "#!/bin/sh\nexit 0\n")

	if _, err := runner.RunPrompt(t.TempDir(), "hello", &CodexContext{ThreadID: "--evil"}, prefix); err == nil || !strings.Contains(err.Error(), "invalid codex thread id") {
		t.Fatalf("expected leading-dash thread id rejection, got %v", err)
	}
	if _, err := runner.RunPrompt(t.TempDir(), "hello", &CodexContext{MulticodexProfile: "--evil"}, prefix); err == nil || !strings.Contains(err.Error(), "invalid multicodex profile") {
		t.Fatalf("expected leading-dash multicodex profile rejection, got %v", err)
	}
	if _, err := runner.resolveLauncherForContext(&CodexContext{MulticodexProfile: "-p"}); err == nil || !strings.Contains(err.Error(), "invalid multicodex profile") {
		t.Fatalf("expected resolveLauncherForContext to reject leading-dash profile, got %v", err)
	}

	parser := &codexEventParser{}
	if err := parser.push([]byte("{\"type\":\"thread.started\",\"thread_id\":\"--evil\"}\n")); err == nil || !strings.Contains(err.Error(), "invalid codex thread id") {
		t.Fatalf("expected parser to reject leading-dash thread id, got %v", err)
	}
}

func TestCodexRunnerRunPromptCapturesSelectedMulticodexProfile(t *testing.T) {
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  exec)
    profile="${FAKE_SELECTED_PROFILE:-beta}"
    if [ -n "${MULTICODEX_SELECTED_PROFILE_PATH:-}" ]; then
      printf '{"profile":"%s"}\n' "$profile" > "$MULTICODEX_SELECTED_PROFILE_PATH"
    fi
    export MULTICODEX_ACTIVE_PROFILE="$profile"
    exec codex exec "$@"
    ;;
  run)
    profile="$1"
    shift
    if [ "$1" != "--" ] || [ "$2" != "codex" ]; then
      echo "unexpected run invocation" >&2
      exit 1
    fi
    shift 2
    export MULTICODEX_ACTIVE_PROFILE="$profile"
    exec codex "$@"
    ;;
  *)
    echo "unexpected multicodex command: $cmd" >&2
    exit 1
    ;;
esac
`)
	writeExecutable(t, filepath.Join(fakeBin, "codex"), `#!/bin/sh
set -eu
cat >/dev/null
{
  printf 'profile=%s\n' "${MULTICODEX_ACTIVE_PROFILE:-}"
  i=0
  for arg in "$@"; do
    printf 'arg[%d]=%s\n' "$i" "$arg"
    i=$((i+1))
  done
} > "${FAKE_LOG_PATH}"
printf '{"type":"thread.started","thread_id":"thread-new"}\n'
printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}\n'
`)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_LOG_PATH", logPath)
	t.Setenv("FAKE_SELECTED_PROFILE", "beta")

	runner := CodexRunner{CodexBin: "codex", Timeout: time.Second}
	logPrefix := filepath.Join(t.TempDir(), "logs", "codex")
	result, err := runner.RunPrompt(t.TempDir(), "hello", nil, logPrefix)
	if err != nil {
		t.Fatalf("RunPrompt failed: %s", describeRunPromptError(err))
	}
	if !result.UsedMulticodex {
		t.Fatalf("expected multicodex launcher")
	}
	if result.MulticodexProfile != "beta" {
		t.Fatalf("expected selected profile beta, got %q", result.MulticodexProfile)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read codex log: %v", err)
	}
	log := string(data)
	if !strings.Contains(log, "profile=beta") {
		t.Fatalf("expected beta profile in codex env, got %q", log)
	}
	assertPerm(t, logPrefix+".multicodex-profile.json", privateFileMode)
	if _, err := os.Stat(logPrefix + ".stdout.jsonl"); !os.IsNotExist(err) {
		t.Fatalf("raw stdout log exists without retention, err=%v", err)
	}
}

func TestCodexRunnerRunPromptUsesPinnedMulticodexProfileForResume(t *testing.T) {
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  exec)
    profile="${FAKE_SELECTED_PROFILE:-beta}"
    if [ -n "${MULTICODEX_SELECTED_PROFILE_PATH:-}" ]; then
      printf '{"profile":"%s"}\n' "$profile" > "$MULTICODEX_SELECTED_PROFILE_PATH"
    fi
    export MULTICODEX_ACTIVE_PROFILE="$profile"
    exec codex exec "$@"
    ;;
  run)
    profile="$1"
    shift
    if [ "$1" != "--" ] || [ "$2" != "codex" ]; then
      echo "unexpected run invocation" >&2
      exit 1
    fi
    shift 2
    export MULTICODEX_ACTIVE_PROFILE="$profile"
    exec codex "$@"
    ;;
  *)
    echo "unexpected multicodex command: $cmd" >&2
    exit 1
    ;;
esac
`)
	writeExecutable(t, filepath.Join(fakeBin, "codex"), `#!/bin/sh
set -eu
cat >/dev/null
{
  printf 'profile=%s\n' "${MULTICODEX_ACTIVE_PROFILE:-}"
  i=0
  for arg in "$@"; do
    printf 'arg[%d]=%s\n' "$i" "$arg"
    i=$((i+1))
  done
} > "${FAKE_LOG_PATH}"
thread_id="thread-new"
if [ "${1:-}" = "exec" ] && [ "${2:-}" = "resume" ]; then
  thread_id="${3:-missing}"
fi
printf '{"type":"thread.started","thread_id":"%s"}\n' "$thread_id"
printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}\n'
`)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_LOG_PATH", logPath)

	runner := CodexRunner{CodexBin: "codex", Timeout: time.Second}
	result, err := runner.RunPrompt(t.TempDir(), "hello", &CodexContext{
		ThreadID:          "thread-123",
		MulticodexProfile: "beta",
	}, filepath.Join(t.TempDir(), "logs", "codex"))
	if err != nil {
		t.Fatalf("RunPrompt failed: %s", describeRunPromptError(err))
	}
	if result.MulticodexProfile != "beta" {
		t.Fatalf("expected pinned profile beta, got %q", result.MulticodexProfile)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read codex log: %v", err)
	}
	log := string(data)
	if !strings.Contains(log, "profile=beta") {
		t.Fatalf("expected beta profile in codex env, got %q", log)
	}
	if !strings.Contains(log, "arg[0]=exec") || !strings.Contains(log, "arg[1]=resume") || !strings.Contains(log, "arg[2]=thread-123") {
		t.Fatalf("expected pinned resume invocation, got %q", log)
	}
}

func TestCodexEventParserSplitsChunksAndRejectsBadEvents(t *testing.T) {
	parser := &codexEventParser{}
	parts := []string{
		`{"type":"thr`,
		`ead.started","thread_id":"thread-split"}` + "\n",
		`{"type":"item.completed","item":{"type":"agent_message","text":"hel`,
		`lo"}}` + "\n",
	}
	for _, part := range parts {
		if err := parser.push([]byte(part)); err != nil {
			t.Fatalf("push %q: %v", part, err)
		}
	}
	if err := parser.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if parser.threadID != "thread-split" {
		t.Fatalf("thread id = %q", parser.threadID)
	}

	malformed := &codexEventParser{}
	if err := malformed.push([]byte("{\"type\":\n")); err == nil || !strings.Contains(err.Error(), "failed parsing codex event json") {
		t.Fatalf("malformed error = %v", err)
	}

	oversize := &codexEventParser{}
	if err := oversize.push(bytes.Repeat([]byte("a"), maxCodexEventBytes+1)); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize error = %v", err)
	}
	if len(oversize.pending) > maxCodexEventBytes {
		t.Fatalf("oversize parser retained %d bytes", len(oversize.pending))
	}
}

func TestCodexRunPromptRejectsMalformedEventWithoutWaiting(t *testing.T) {
	assertCodexPromptFailsFast(t, "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '%s\\n' '{\"type\":'\nexec /bin/sleep 30\n", "failed parsing codex event json")
}

func TestCodexRunPromptRejectsOversizeEventWithoutWaiting(t *testing.T) {
	assertCodexPromptFailsFast(t, "#!/bin/sh\nset -eu\ncat >/dev/null\ndd if=/dev/zero bs=1024 count=1025 2>/dev/null | tr '\\0' a\nprintf '\\n'\nexec /bin/sleep 30\n", "exceeds")
}

func TestCodexRunPromptCancelsOnLogWriteFailure(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "codex.pid")
	script := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$$\" > " + shellSingleQuote(pidFile) + "\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"thread-x\"}'\nexec /bin/sleep 30\n"
	original := openPromptLogFile
	t.Cleanup(func() {
		openPromptLogFile = original
		killPIDFile(pidFile)
	})
	openPromptLogFile = func(path string) (io.WriteCloser, error) {
		return failingLogWriter{}, nil
	}
	runner, prefix := fakeCodexRunner(t, script)
	runner.RetainRawLogs = true
	started := time.Now()
	_, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
	if time.Since(started) > 5*time.Second {
		t.Fatalf("log write failure returned in %s", time.Since(started))
	}
	if err == nil || !strings.Contains(err.Error(), "codex log write failed") {
		t.Fatalf("error = %v", err)
	}
	pid := waitForPIDFile(t, pidFile)
	assertPIDGone(t, pid)
}

func TestCodexRunPromptMultiMegabyteOutputRetainsTail(t *testing.T) {
	script := `#!/bin/sh
set -eu
cat >/dev/null
pad=$(dd if=/dev/zero bs=1500 count=1 2>/dev/null | tr '\0' x)
i=0
while [ "$i" -lt 3000 ]; do
  printf '{"type":"progress","pad":"%s"}\n' "$pad"
  i=$((i+1))
done
printf '%s\n' '{"type":"thread.started","thread_id":"thread-big"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'
`
	logDir := t.TempDir()
	prefix := filepath.Join(logDir, "codex")
	runner, _ := fakeCodexRunner(t, script)
	runner.RetainRawLogs = true
	result, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
	if err != nil {
		t.Fatalf("RunPrompt failed: %s", describeRunPromptError(err))
	}
	if result.ThreadID != "thread-big" {
		t.Fatalf("thread id = %q", result.ThreadID)
	}
	if len(result.Stdout) > commandDiagnosticTailBytes || len(result.Stderr) > commandDiagnosticTailBytes {
		t.Fatalf("retained stdout=%d stderr=%d", len(result.Stdout), len(result.Stderr))
	}
	info, err := os.Stat(prefix + ".stdout.jsonl")
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}
	if info.Size() <= int64(commandDiagnosticTailBytes) {
		t.Fatalf("on-disk log is %d bytes", info.Size())
	}
	if info.Mode().Perm() != privateFileMode {
		t.Fatalf("log mode = %o", info.Mode().Perm())
	}
}

func TestCodexRunPromptOmitsRawLogsByDefault(t *testing.T) {
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"thread-quiet\"}'\nprintf '%s\\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}'\n"
	runner, prefix := fakeCodexRunner(t, script)
	result, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
	if err != nil {
		t.Fatalf("RunPrompt failed: %s", describeRunPromptError(err))
	}
	if result.ThreadID != "thread-quiet" {
		t.Fatalf("thread id = %q", result.ThreadID)
	}
	if len(result.Stdout) > commandDiagnosticTailBytes {
		t.Fatalf("retained stdout = %d", len(result.Stdout))
	}
	for _, path := range []string{prefix + ".stdout.jsonl", prefix + ".stderr.log"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("raw log %s exists without retention, err=%v", filepath.Base(path), err)
		}
	}
}

type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) {
	return 0, errors.New("disk full")
}

func (failingLogWriter) Close() error { return nil }

type failingCloseLogWriter struct {
	failClose bool
}

func (failingCloseLogWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (w failingCloseLogWriter) Close() error {
	if w.failClose {
		return errors.New("close flush failed")
	}
	return nil
}

func TestCodexRunPromptCanceledMidJSONLinePreservesCancelError(t *testing.T) {
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '{\"type\":\"thread.st'\nprintf 'ok' > " + shellSingleQuote(readyFile) + "\nexec /bin/sleep 30\n"
	runner, prefix := fakeCodexRunner(t, script)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				time.Sleep(50 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	_, err := runner.RunPromptWithHooks(t.TempDir(), "hello", nil, prefix, &CodexRunHooks{Context: ctx})
	if err == nil {
		t.Fatal("expected cancel error, got nil")
	}
	var cmdErr *CommandExecutionError
	if !errors.As(err, &cmdErr) || !cmdErr.Canceled {
		t.Fatalf("expected canceled CommandExecutionError, got %v", err)
	}
	if !isInterruptError(err) {
		t.Fatalf("expected isInterruptError(err) to be true, got %v", err)
	}
}

func TestCodexRunPromptNonZeroExitWithNonJSONStdoutPreservesExitError(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "no trailing newline",
			script: "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf 'fatal stderr detail' >&2\nprintf 'plain non-json error'\nexit 7\n",
		},
		{
			name:   "with trailing newline",
			script: "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf 'fatal stderr detail' >&2\nprintf 'plain non-json error\\n'\nexit 7\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, prefix := fakeCodexRunner(t, tc.script)
			_, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
			if err == nil {
				t.Fatal("expected non-zero exit error, got nil")
			}
			var cmdErr *CommandExecutionError
			if !errors.As(err, &cmdErr) {
				t.Fatalf("expected CommandExecutionError, got %v", err)
			}
			if cmdErr.Canceled || cmdErr.TimedOut {
				t.Fatalf("expected plain exit error, got %+v", cmdErr)
			}
			if cmdErr.Code != 7 {
				t.Fatalf("expected exit code 7, got %d (%v)", cmdErr.Code, err)
			}
			if !strings.Contains(cmdErr.Stderr, "fatal stderr detail") {
				t.Fatalf("expected stderr to be preserved, got %q", cmdErr.Stderr)
			}
			if !strings.Contains(err.Error(), "codex stdout parse diagnostic") {
				t.Fatalf("expected parse diagnostic context in error message, got %q", err.Error())
			}
		})
	}
}

func TestCodexRunPromptTimedOutMidJSONLinePreservesTimeoutError(t *testing.T) {
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '{\"type\":\"thread.st'\nexec /bin/sleep 30\n"
	runner, prefix := fakeCodexRunner(t, script)
	runner.Timeout = 200 * time.Millisecond

	_, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	var cmdErr *CommandExecutionError
	if !errors.As(err, &cmdErr) || !cmdErr.TimedOut {
		t.Fatalf("expected timed-out CommandExecutionError, got %v", err)
	}
	if cmdErr.Canceled {
		t.Fatalf("timeout must not be classified as canceled: %+v", cmdErr)
	}
}

func TestCodexEventParserMultiEventSingleChunk(t *testing.T) {
	parser := &codexEventParser{}
	chunk := strings.Join([]string{
		`{"type":"progress","step":1}`,
		`{"type":"thread.started","thread_id":"thread-multi"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}`,
		`{"type":"trail`,
	}, "\n")
	if err := parser.push([]byte(chunk)); err != nil {
		t.Fatalf("push multi-event chunk: %v", err)
	}
	if parser.threadID != "thread-multi" {
		t.Fatalf("expected thread-multi, got %q", parser.threadID)
	}
	if string(parser.pending) != `{"type":"trail` {
		t.Fatalf("unexpected compacted pending tail: %q", string(parser.pending))
	}
	if err := parser.push([]byte(`ing"}` + "\n")); err != nil {
		t.Fatalf("push final tail: %v", err)
	}
	if len(parser.pending) != 0 {
		t.Fatalf("expected empty pending buffer, got %q", string(parser.pending))
	}
	if err := parser.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
}

func TestCodexRunPromptReportsLogCloseFailure(t *testing.T) {
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"thread-close\"}'\n"
	original := openPromptLogFile
	t.Cleanup(func() { openPromptLogFile = original })
	openPromptLogFile = func(path string) (io.WriteCloser, error) {
		return failingCloseLogWriter{failClose: strings.HasSuffix(path, ".stdout.jsonl")}, nil
	}

	runner, prefix := fakeCodexRunner(t, script)
	runner.RetainRawLogs = true
	_, err := runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
	if err == nil || !strings.Contains(err.Error(), "codex log write failed") || !strings.Contains(err.Error(), "close flush failed") {
		t.Fatalf("expected log close error, got %v", err)
	}
}

func assertCodexPromptFailsFast(t *testing.T, script, want string) {
	t.Helper()
	started := time.Now()
	_, err := runFakeCodexPrompt(t, script)
	if time.Since(started) > 5*time.Second {
		t.Fatalf("returned in %s", time.Since(started))
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v", err)
	}
}

func runFakeCodexPrompt(t *testing.T, script string) (CodexRunResult, error) {
	t.Helper()
	runner, prefix := fakeCodexRunner(t, script)
	return runner.RunPrompt(t.TempDir(), "hello", nil, prefix)
}

func fakeCodexRunner(t *testing.T, script string) (CodexRunner, string) {
	t.Helper()
	fakeBin := t.TempDir()
	writeExecutable(t, filepath.Join(fakeBin, "codex"), script)
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), "#!/bin/sh\nset -eu\ncmd=\"$1\"\nshift\ncase \"$cmd\" in\n  exec) exec codex exec \"$@\" ;;\n  *) echo unexpected >&2; exit 1 ;;\nesac\n")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return CodexRunner{CodexBin: "codex", Timeout: 20 * time.Second}, filepath.Join(t.TempDir(), "logs", "codex")
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
}

func describeRunPromptError(err error) string {
	if err == nil {
		return ""
	}
	var builder strings.Builder
	builder.WriteString(err.Error())
	var execErr *CommandExecutionError
	if errors.As(err, &execErr) {
		if strings.TrimSpace(execErr.Stdout) != "" {
			builder.WriteString("\nstdout:\n")
			builder.WriteString(execErr.Stdout)
		}
		if strings.TrimSpace(execErr.Stderr) != "" {
			builder.WriteString("\nstderr:\n")
			builder.WriteString(execErr.Stderr)
		}
	}
	return builder.String()
}

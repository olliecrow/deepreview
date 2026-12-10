package deepreview

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func runCmd(t *testing.T, cwd string, env []string, cmd ...string) string {
	t.Helper()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir = cwd
	if env != nil {
		c.Env = env
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		t.Fatalf("command failed: %v\ncmd=%v\nstdout=\n%s\nstderr=\n%s", err, cmd, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func runCmdCapture(t *testing.T, cwd string, env []string, cmd ...string) (string, string) {
	t.Helper()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir = cwd
	if env != nil {
		c.Env = env
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		t.Fatalf("command failed: %v\ncmd=%v\nstdout=\n%s\nstderr=\n%s", err, cmd, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
}

func runCmdExpectFailure(t *testing.T, cwd string, env []string, cmd ...string) string {
	t.Helper()
	return runCmdExpectExit(t, 1, cwd, env, cmd...)
}

func runCmdExpectExit(t *testing.T, wantExit int, cwd string, env []string, cmd ...string) string {
	t.Helper()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir = cwd
	if env != nil {
		c.Env = env
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("command failed: %v\ncmd=%v\nstdout=\n%s\nstderr=\n%s", err, cmd, stdout.String(), stderr.String())
		}
		code = exitErr.ExitCode()
	}
	if code != wantExit {
		t.Fatalf("exit %d, want %d\ncmd=%v\nstdout=\n%s\nstderr=\n%s", code, wantExit, cmd, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String() + "\n" + stderr.String())
}

func remoteDeepreviewRefCount(t *testing.T, repo string) int {
	t.Helper()
	out := strings.TrimSpace(runCmd(t, repo, nil, "git", "-C", repo, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview"))
	if out == "" {
		return 0
	}
	return len(strings.Split(out, "\n"))
}

func startCmd(t *testing.T, cwd string, env []string, cmd ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir = cwd
	if env != nil {
		c.Env = env
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		t.Fatalf("command start failed: %v\ncmd=%v", err, cmd)
	}
	return c, &stdout, &stderr
}

func waitForPath(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("path stat failed for %s: %v", path, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for path %s", path)
}

func waitForNoWorktreeDirs(t *testing.T, root string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() && filepath.Base(path) == "worktree" {
				return NewDeepReviewError("unexpected leftover worktree: %s", path)
			}
			return nil
		})
		if lastErr == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected worktree cleanup after interrupt: %v", lastErr)
}

func runCmdWithInterrupt(t *testing.T, cwd string, env []string, interruptAfter time.Duration, cmd ...string) (stdout string, stderr string, exitCode int) {
	t.Helper()
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Dir = cwd
	if env != nil {
		c.Env = env
	}
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	c.Stdout = &stdoutBuf
	c.Stderr = &stderrBuf

	if err := c.Start(); err != nil {
		t.Fatalf("command start failed: %v\ncmd=%v", err, cmd)
	}
	time.Sleep(interruptAfter)
	if err := c.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("failed to send interrupt: %v", err)
	}
	err := c.Wait()
	if err == nil {
		return strings.TrimSpace(stdoutBuf.String()), strings.TrimSpace(stderrBuf.String()), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.TrimSpace(stdoutBuf.String()), strings.TrimSpace(stderrBuf.String()), exitErr.ExitCode()
	}
	t.Fatalf("command wait failed unexpectedly: %v\ncmd=%v\nstdout=\n%s\nstderr=\n%s", err, cmd, stdoutBuf.String(), stderrBuf.String())
	return "", "", -1
}

func buildBinary(t *testing.T, root string) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "deepreview")
	runCmd(t, root, nil, "go", "build", "-o", binPath, "./cmd/deepreview")
	return binPath
}

func buildFakeBinaries(t *testing.T, root string) (string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	fakeCodex := filepath.Join(tmpDir, "fake-codex")
	fakeGH := filepath.Join(tmpDir, "fake-gh")
	runCmd(t, root, nil, "go", "build", "-o", fakeCodex, "./cmd/fake-codex")
	runCmd(t, root, nil, "go", "build", "-o", fakeGH, "./cmd/fake-gh")
	if err := os.Symlink(fakeCodex, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink fake multicodex: %v", err)
	}
	return fakeCodex, fakeGH
}

func buildStallCodexWrapperScript(fakeCodex, body string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
prompt_file="$(mktemp "${TMPDIR:-/tmp}/deepreview-stall-prompt.XXXXXX")"
trap 'rm -f "$prompt_file"' EXIT
cat > "$prompt_file"
marker_path="${STALL_MARKER_PATH:?}"
%s
exec %q "$@" < "$prompt_file"
`, body, fakeCodex)
}

func buildExecuteStallCodexWrapper(t *testing.T, fakeCodex string) string {
	t.Helper()
	tmpDir := t.TempDir()
	wrapperPath := filepath.Join(tmpDir, "stalling-codex")
	script := buildStallCodexWrapperScript(fakeCodex, `if grep -q "prompt 2 of 2" "$prompt_file" && [ ! -f "$marker_path" ]; then
  mkdir -p "$(dirname "$marker_path")"
  : > "$marker_path"
  printf 'stale stalled attempt\n' > stale_execute_attempt.txt
  git add stale_execute_attempt.txt
  git commit -m "stale stalled attempt" >/dev/null 2>&1 || true
  sleep "${STALL_SECONDS:-15}"
fi`)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write stalling codex wrapper: %v", err)
	}
	if err := os.Symlink(wrapperPath, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink stalling multicodex: %v", err)
	}
	return wrapperPath
}

func buildExecuteStallCodexWrapperWithInvocationLog(t *testing.T, fakeCodex string) string {
	t.Helper()
	tmpDir := t.TempDir()
	wrapperPath := filepath.Join(tmpDir, "logging-stalling-codex")
	script := buildStallCodexWrapperScript(fakeCodex, `capture_path="${INVOCATIONS_LOG_PATH:?}"
printf 'ARGS:%s\n' "$*" >> "$capture_path"
if grep -q "prompt 2 of 2" "$prompt_file" && [ ! -f "$marker_path" ]; then
  mkdir -p "$(dirname "$marker_path")"
  : > "$marker_path"
  sleep "${STALL_SECONDS:-15}"
fi`)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write logging stalling codex wrapper: %v", err)
	}
	if err := os.Symlink(wrapperPath, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink logging stalling multicodex: %v", err)
	}
	return wrapperPath
}

func buildExecuteArtifactStallCodexWrapper(t *testing.T, fakeCodex string) string {
	t.Helper()
	tmpDir := t.TempDir()
	wrapperPath := filepath.Join(tmpDir, "artifact-stalling-codex")
	script := buildStallCodexWrapperScript(fakeCodex, `if grep -q "prompt 2 of 2" "$prompt_file" && [ ! -f "$marker_path" ]; then
  mkdir -p "$(dirname "$marker_path")"
  : > "$marker_path"
  mkdir -p .deepreview/artifacts
  cat > .deepreview/artifacts/round-status.json <<'EOF'
{
  "decision": "continue",
  "reason": "stale status from stalled prompt 2"
}
EOF
  printf '# Stale Round Summary\n\n- from killed prompt 2\n' > .deepreview/artifacts/round-summary.md
  sleep "${STALL_SECONDS:-15}"
fi
if grep -q "prompt 2 of 2" "$prompt_file"; then
  thread_id="thread-skip-finalize"
  if [ "${1:-}" = "exec" ] && [ "${2:-}" = "resume" ] && [ -n "${3:-}" ]; then
    thread_id="$3"
  fi
  printf '{"type":"thread.started","thread_id":"%s"}\n' "$thread_id"
  printf '{"type":"turn.started"}\n'
  printf '{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"finalize complete"}}\n'
  printf '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}\n'
  exit 0
fi`)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write execute artifact stalling codex wrapper: %v", err)
	}
	if err := os.Symlink(wrapperPath, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink execute artifact stalling multicodex: %v", err)
	}
	return wrapperPath
}

func buildReviewArtifactStallCodexWrapper(t *testing.T, fakeCodex string) string {
	t.Helper()
	tmpDir := t.TempDir()
	wrapperPath := filepath.Join(tmpDir, "review-artifact-stalling-codex")
	script := buildStallCodexWrapperScript(fakeCodex, `if grep -q "independent deepreview reviewer" "$prompt_file" && [ ! -f "$marker_path" ]; then
  mkdir -p "$(dirname "$marker_path")"
  : > "$marker_path"
  mkdir -p .deepreview
  cat > .deepreview/review-01.md <<'EOF'
# Independent Review 1

## Verdict
- material_findings_found: yes
- merge_readiness: needs_fixes

## Material Findings
### stale review artifact
- Category: bug
- Impact: material
- Location: stale worker output
- Why it matters: stale artifact should not be reused
- Evidence: injected by test wrapper
- Recommendation: reset before retry
- Confidence: high

## Verification ideas
- ensure stale artifact is not reused
EOF
  sleep "${STALL_SECONDS:-15}"
fi
if grep -q "independent deepreview reviewer" "$prompt_file"; then
  thread_id="thread-skip-review-output"
  if [ "${1:-}" = "exec" ] && [ "${2:-}" = "resume" ] && [ -n "${3:-}" ]; then
    thread_id="$3"
  fi
  printf '{"type":"thread.started","thread_id":"%s"}\n' "$thread_id"
  printf '{"type":"turn.started"}\n'
  printf '{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"review complete"}}\n'
  printf '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}\n'
  exit 0
fi
`)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write review artifact stalling codex wrapper: %v", err)
	}
	if err := os.Symlink(wrapperPath, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink review artifact stalling multicodex: %v", err)
	}
	return wrapperPath
}

func buildStageCommitStallCodexWrapper(t *testing.T, fakeCodex, promptNeedle, staleFile, commitMessage string) string {
	t.Helper()
	tmpDir := t.TempDir()
	wrapperPath := filepath.Join(tmpDir, "stage-stalling-codex")
	script := buildStallCodexWrapperScript(fakeCodex, fmt.Sprintf(`if grep -q %q "$prompt_file" && [ ! -f "$marker_path" ]; then
  mkdir -p "$(dirname "$marker_path")"
  : > "$marker_path"
  printf %q > %q
  git add %q
  git commit -m %q >/dev/null 2>&1 || true
  sleep "${STALL_SECONDS:-15}"
fi`, promptNeedle, "stale staged attempt\n", staleFile, staleFile, commitMessage))
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write stage stalling codex wrapper: %v", err)
	}
	if err := os.Symlink(wrapperPath, filepath.Join(tmpDir, "multicodex")); err != nil {
		t.Fatalf("symlink stage stalling multicodex: %v", err)
	}
	return wrapperPath
}

func cloneUserRepoWithGitHubOrigin(t *testing.T, td, remote, userClone string) string {
	t.Helper()
	githubURL := githubSCPLikeCloneURL("example-org", "example-repo")
	configureGitHubURLRewrite(t, githubURL, remote)
	runCmd(t, td, nil, "git", "clone", remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "remote", "set-url", "origin", githubURL)
	runCmd(t, td, nil, "git", "-C", userClone, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", userClone, "config", "user.name", "Test User")
	return githubURL
}

func baseEnv(t *testing.T, root, workspace, codexBin, ghBin string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+16)
	for _, entry := range os.Environ() {
		if entry == "GIT_CONFIG_COUNT" ||
			strings.HasPrefix(entry, "GIT_CONFIG_COUNT=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(entry, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, entry)
	}
	pathPrefix := filepath.Dir(codexBin)
	currentPath := os.Getenv("PATH")
	if currentPath != "" {
		pathPrefix += string(os.PathListSeparator) + currentPath
	}
	env = append(env,
		"TMPDIR="+t.TempDir(),
		"DEEPREVIEW_WORKSPACE_ROOT="+workspace,
		"DEEPREVIEW_CODEX_BIN="+codexBin,
		"DEEPREVIEW_GH_BIN="+ghBin,
		"DEEPREVIEW_PROMPTS_ROOT="+filepath.Join(root, "prompts"),
		"PATH="+pathPrefix,
		"GIT_AUTHOR_NAME=DeepReview Bot",
		"GIT_AUTHOR_EMAIL=deepreview@example.com",
		"GIT_COMMITTER_NAME=DeepReview Bot",
		"GIT_COMMITTER_EMAIL=deepreview@example.com",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=user.name",
		"GIT_CONFIG_VALUE_0=DeepReview Bot",
		"GIT_CONFIG_KEY_1=user.email",
		"GIT_CONFIG_VALUE_1=deepreview@example.com",
	)
	return env
}

func TestEndToEndYoloWithFakeCodex(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	runCmd(t, td, nil, "git", "clone", remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_WRITE_OPERATIONAL_TMP=1")
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "2",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "deepreview completed:") {
		t.Fatalf("expected completion summary output, got: %s", output)
	}
	if !strings.Contains(output, "delivery completed in YOLO mode.") {
		t.Fatalf("expected yolo completion output without fabricated GitHub URL, got: %s", output)
	}
	if strings.Contains(output, "https://github.com/filesystem/") {
		t.Fatalf("yolo delivery must not fabricate GitHub URL for filesystem remote, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
	if before == after {
		t.Fatalf("expected yolo delivery push to update remote source branch")
	}
	deliveredTree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", "origin/feature/test")
	if strings.Contains(deliveredTree, ".deepreview/") {
		t.Fatalf("yolo delivery must not include .deepreview artifacts, tree:\n%s", deliveredTree)
	}
	if strings.Contains(deliveredTree, ".tmp/") {
		t.Fatalf("yolo delivery must not include .tmp artifacts, tree:\n%s", deliveredTree)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "final-summary.md")); err != nil {
		t.Fatalf("final-summary.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-status.json")); err != nil {
		t.Fatalf("round-status.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-summary.md")); err != nil {
		t.Fatalf("round-summary.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round.json")); err != nil {
		t.Fatalf("round.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-triage.md")); err != nil {
		t.Fatalf("round-triage.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-plan.md")); err != nil {
		t.Fatalf("round-plan.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-verification.md")); err != nil {
		t.Fatalf("round-verification.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review-01.md")); err != nil {
		t.Fatalf("review-01.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review", "worker-01", "worktree")); !os.IsNotExist(err) {
		t.Fatalf("expected review worker worktree cleanup")
	}
}

func TestEndToEndYOLOModeRejectsIncompletePromptResult(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	runCmd(t, td, nil, "git", "clone", remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := strings.TrimSpace(runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test"))

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_DELIVERY_INCOMPLETE=1",
		"FAKE_CODEX_DELIVERY_INCOMPLETE_REASON=yolo should not publish",
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	if strings.Contains(output, "changes pushed:") {
		t.Fatalf("did not expect yolo push output, got: %s", output)
	}
	if !strings.Contains(output, "delivery status: incomplete (yolo should not publish)") {
		t.Fatalf("expected incomplete yolo status output, got: %s", output)
	}
	if !strings.Contains(output, "outcome: incomplete") {
		t.Fatalf("expected incomplete outcome, got: %s", output)
	}
	if strings.Contains(output, "deepreview completed:") {
		t.Fatalf("incomplete yolo run reported success: %s", output)
	}
	if strings.Contains(output, "delivery commits:") || strings.Contains(output, "latest delivery commits:") {
		t.Fatalf("incomplete yolo run advertised a commits URL: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := strings.TrimSpace(runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test"))
	if before != after {
		t.Fatalf("expected incomplete yolo delivery to avoid pushing")
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runsGlob[0], "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final summary: %v", err)
	}
	finalSummary := string(finalSummaryBytes)
	if !strings.Contains(finalSummary, "- delivery: `incomplete`") {
		t.Fatalf("expected incomplete yolo marker in final summary, got:\n%s", finalSummary)
	}
	if strings.Contains(finalSummary, "- push refspec:") {
		t.Fatalf("did not expect push refspec for incomplete yolo delivery, got:\n%s", finalSummary)
	}
}

func TestConcurrentRunsSameRepoDifferentBranchesSucceed(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/a")
	if err := os.WriteFile(filepath.Join(seed, "branch-a.txt"), []byte("branch a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "branch-a.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature a")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/a")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "main")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/b")
	if err := os.WriteFile(filepath.Join(seed, "branch-b.txt"), []byte("branch b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "branch-b.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature b")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/b")

	runCmd(t, td, nil, "git", "clone", remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/a")

	beforeA := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/a")
	beforeB := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/b")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_SLEEP_MS=200")

	cmdA, stdoutA, stderrA := startCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/a",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, userClone)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	lockA := filepath.Join(append([]string{workspace, "locks"}, append(identity.NamespaceSegments(), FilesystemSafeKey("feature/a")+".lock")...)...)
	waitForPath(t, lockA, 5*time.Second)

	cmdB, stdoutB, stderrB := startCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/b",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)

	if err := cmdA.Wait(); err != nil {
		t.Fatalf("first concurrent run failed: %v\nstdout=\n%s\nstderr=\n%s", err, stdoutA.String(), stderrA.String())
	}
	if err := cmdB.Wait(); err != nil {
		t.Fatalf("second concurrent run failed: %v\nstdout=\n%s\nstderr=\n%s", err, stdoutB.String(), stderrB.String())
	}
	if !strings.Contains(stdoutA.String(), "deepreview completed:") {
		t.Fatalf("expected first run completion summary, got stdout:\n%s\nstderr:\n%s", stdoutA.String(), stderrA.String())
	}
	if !strings.Contains(stdoutB.String(), "deepreview completed:") {
		t.Fatalf("expected second run completion summary, got stdout:\n%s\nstderr:\n%s", stdoutB.String(), stderrB.String())
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	afterA := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/a")
	afterB := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/b")
	if beforeA == afterA {
		t.Fatalf("expected concurrent branch-a run to update remote branch")
	}
	if beforeB == afterB {
		t.Fatalf("expected concurrent branch-b run to update remote branch")
	}

	managedA := filepath.Join(append([]string{workspace, "repos"}, append(identity.NamespaceSegments(), "branches", FilesystemSafeKey("feature/a"))...)...)
	managedB := filepath.Join(append([]string{workspace, "repos"}, append(identity.NamespaceSegments(), "branches", FilesystemSafeKey("feature/b"))...)...)
	if _, err := os.Stat(filepath.Join(managedA, ".git")); err != nil {
		t.Fatalf("expected branch-a managed repo to exist, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(managedB, ".git")); err != nil {
		t.Fatalf("expected branch-b managed repo to exist, got %v", err)
	}
}

func TestEndToEndPRModeWithFakeGH(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_WRITE_OPERATIONAL_TMP=1",
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"FAKE_CODEX_REQUIRE_SKIP_GIT_REPO_CHECK=1",
		"FAKE_CODEX_STALL_ONCE_CONTAINS=deepreview final delivery stage",
		"FAKE_CODEX_STALL_ONCE_MS_MATCH=15000",
	)
	output, logs := runCmdCapture(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "deepreview completed:") {
		t.Fatalf("expected completion summary output, got: %s", output)
	}
	if !strings.Contains(logs, "delivery / merge-ready publish inactive for") {
		t.Fatalf("expected delivery inactivity restart evidence in logs, got:\n%s", logs)
	}
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected pr created summary output, got: %s", output)
	}
	if !strings.Contains(output, "delivery commits: https://github.com/example-org/example-repo/commits/deepreview/feature/test/") {
		t.Fatalf("expected delivery commits summary output, got: %s", output)
	}
	if !strings.Contains(output, "repository reviewed: `example-org/example-repo`") {
		t.Fatalf("expected repository context in completion summary, got: %s", output)
	}
	if !strings.Contains(output, "source branch reviewed: `feature/test`") {
		t.Fatalf("expected source branch context in completion summary, got: %s", output)
	}
	if !strings.Contains(output, "reviewed directory:") {
		t.Fatalf("expected reviewed directory context in completion summary, got: %s", output)
	}
	if !strings.Contains(output, "final review status: decision `stop`") {
		t.Fatalf("expected final review status context in completion summary, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
	if before != after {
		t.Fatalf("source branch should not be updated in pr mode")
	}

	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if !strings.Contains(refsOut, "origin/deepreview/feature/test/") {
		t.Fatalf("expected deepreview remote branch ref, got: %s", refsOut)
	}
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		tree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", ref)
		if strings.Contains(tree, ".deepreview/") {
			t.Fatalf("pr delivery branch must not include .deepreview artifacts, ref=%s tree:\n%s", ref, tree)
		}
		if strings.Contains(tree, ".tmp/") {
			t.Fatalf("pr delivery branch must not include .tmp artifacts, ref=%s tree:\n%s", ref, tree)
		}
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(runsGlob)
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runDir, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- mode: `pr`") {
		t.Fatalf("final summary missing pr mode line")
	}
	if !strings.Contains(string(finalSummaryBytes), "## round decisions") {
		t.Fatalf("final summary missing round decisions section")
	}
	if _, err := os.Stat(filepath.Join(runDir, "pr-body.md")); err != nil {
		t.Fatalf("pr-body.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "pr-title.txt")); err != nil {
		t.Fatalf("pr-title.txt missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "delivery", "delivery-result.json")); err != nil {
		t.Fatalf("delivery-result.json missing: %v", err)
	}
	prTitleBytes, err := os.ReadFile(filepath.Join(runDir, "pr-title.txt"))
	if err != nil {
		t.Fatalf("missing pr-title.txt: %v", err)
	}
	prTitle := strings.TrimSpace(string(prTitleBytes))
	if !strings.HasPrefix(strings.ToLower(prTitle), "deepreview:") {
		t.Fatalf("pr title should keep deepreview prefix, got: %q", prTitle)
	}
	if strings.Contains(prTitle, "/Users/") {
		t.Fatalf("pr title must not contain local absolute user paths")
	}
	prBodyBytes, err := os.ReadFile(filepath.Join(runDir, "pr-body.md"))
	if err != nil {
		t.Fatalf("missing pr-body.md: %v", err)
	}
	prBody := string(prBodyBytes)
	if !strings.HasPrefix(strings.TrimSpace(prBody), "## summary") {
		t.Fatalf("pr body should be codex-generated detailed summary, got:\n%s", prBody)
	}
	if strings.Contains(prBody, "\n\n---\n\n") {
		t.Fatalf("pr body must not append deterministic base body below a separator")
	}
	if strings.Contains(prBody, "/Users/") {
		t.Fatalf("pr body must not contain local absolute user paths")
	}
	if !strings.Contains(prBody, "## what changed and why") {
		t.Fatalf("pr body missing what changed and why section")
	}
	if !strings.Contains(prBody, "## round outcomes") {
		t.Fatalf("pr body missing round outcomes section")
	}
	if !strings.Contains(prBody, "## verification") {
		t.Fatalf("pr body missing verification section")
	}
	if !strings.Contains(prBody, "## risks and follow-ups") {
		t.Fatalf("pr body missing risks and follow-ups section")
	}
	if !strings.Contains(prBody, "## final status") {
		t.Fatalf("pr body missing final status section")
	}
	if strings.Contains(prBody, "### independent reviews") {
		t.Fatalf("pr body should not include embedded independent review details")
	}
	if strings.Contains(prBody, "### execute artifacts") {
		t.Fatalf("pr body should not include embedded execute artifact dumps")
	}
	if strings.Contains(prBody, "## deepreview report") {
		t.Fatalf("pr body must not include old deterministic deepreview report sections")
	}
	if strings.Contains(string(finalSummaryBytes), "/Users/") {
		t.Fatalf("final summary must not contain local absolute user paths")
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-status.json")); err != nil {
		t.Fatalf("round-status.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-summary.md")); err != nil {
		t.Fatalf("round-summary.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round.json")); err != nil {
		t.Fatalf("round.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-triage.md")); err != nil {
		t.Fatalf("round-triage.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-plan.md")); err != nil {
		t.Fatalf("round-plan.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-verification.md")); err != nil {
		t.Fatalf("round-verification.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review-01.md")); err != nil {
		t.Fatalf("review-01.md missing: %v", err)
	}
}

func TestEndToEndPRModeRecoversIncompleteDraftWhenPRURLMissingAfterPush(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_GH_PR_CREATE_SILENT=1",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "Draft PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected incomplete draft PR recovery output, got: %s", output)
	}
	if !strings.Contains(output, "delivery status: incomplete (gh pr create did not return a pull request URL)") {
		t.Fatalf("expected incomplete delivery reason in output, got: %s", output)
	}
	if !strings.Contains(output, "delivery commits: https://github.com/example-org/example-repo/commits/deepreview/feature/test/") {
		t.Fatalf("expected delivery commits summary output, got: %s", output)
	}
	if !strings.Contains(output, "outcome: incomplete") || strings.Contains(output, "deepreview completed:") {
		t.Fatalf("expected incomplete outcome rather than success, got: %s", output)
	}
	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	if got := remoteDeepreviewRefCount(t, userClone); got != 1 {
		t.Fatalf("expected 1 delivery ref after incomplete recovery, got %d", got)
	}
	argsBytes, err := os.ReadFile(ghArgsPath)
	if err != nil {
		t.Fatalf("missing gh args capture: %v", err)
	}
	if !strings.Contains(string(argsBytes), "--draft") {
		t.Fatalf("expected recovery pr create call to use --draft, got:\n%s", string(argsBytes))
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runsGlob[0], "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- delivery: `incomplete-draft`") {
		t.Fatalf("expected incomplete draft marker in final summary, got:\n%s", string(finalSummaryBytes))
	}
}

func TestEndToEndPRModeSupportsIncompletePromptResult(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_DELIVERY_INCOMPLETE=1",
		"FAKE_CODEX_DELIVERY_INCOMPLETE_REASON=waiting on mergeability signal",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "Draft PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected incomplete draft PR summary output, got: %s", output)
	}
	if !strings.Contains(output, "delivery status: incomplete (waiting on mergeability signal)") {
		t.Fatalf("expected incomplete prompt reason in output, got: %s", output)
	}
	if !strings.Contains(output, "outcome: incomplete") || strings.Contains(output, "deepreview completed:") {
		t.Fatalf("expected incomplete outcome rather than success, got: %s", output)
	}

	argsBytes, err := os.ReadFile(ghArgsPath)
	if err != nil {
		t.Fatalf("missing gh args capture: %v", err)
	}
	if !strings.Contains(string(argsBytes), "--draft") {
		t.Fatalf("expected incomplete prompt result to create a draft PR, got:\n%s", string(argsBytes))
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runsGlob[0], "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- delivery: `incomplete-draft`") {
		t.Fatalf("expected incomplete draft marker in final summary, got:\n%s", string(finalSummaryBytes))
	}
}

func TestEndToEndPRModeFailsBeforePublishingSecretChange(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_WRITE_SECRET_PATTERN_CHANGE=1",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "privacy scan failed: secret-like pattern matched in deepreview_test_round.txt") {
		t.Fatalf("expected delivery privacy failure before publish, got:\n%s", output)
	}
	if strings.Contains(output, "delivery commits:") || strings.Contains(output, "latest delivery commits:") {
		t.Fatalf("publication failure advertised a commits URL: %s", output)
	}
	if _, err := os.Stat(ghArgsPath); !os.IsNotExist(err) {
		t.Fatalf("did not expect gh pr create to run before privacy validation, err=%v", err)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) != "" {
		t.Fatalf("expected no delivery refs after blocked publish, got: %s", refsOut)
	}
}

func TestEndToEndPRModeRejectsDeliveryMutationAndPublishesReviewedDraft(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_DELIVERY_RESET_TO_MAIN=1",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery prompt must not mutate tracked content or history; resolve the blocker before a new run instead") {
		t.Fatalf("expected delivery mutation failure before publish, got:\n%s", output)
	}
	if !strings.Contains(output, "Draft PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected incomplete draft PR to preserve reviewed work, got:\n%s", output)
	}
	if _, err := os.Stat(ghArgsPath); err != nil {
		t.Fatalf("expected gh pr create to run during incomplete draft recovery, err=%v", err)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if !strings.Contains(refsOut, "origin/deepreview/main/") {
		t.Fatalf("expected delivery ref after incomplete draft recovery, got: %s", refsOut)
	}
}

func TestEndToEndYoloFailsBeforePublishingSecretChange(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_WRITE_SECRET_PATTERN_CHANGE=1")
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "privacy scan failed: secret-like pattern matched in deepreview_test_round.txt") {
		t.Fatalf("expected yolo privacy failure before push, got:\n%s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
	if before != after {
		t.Fatalf("expected source branch to remain unchanged when delivery validation fails")
	}
}

func TestEndToEndPRModeRejectsSeparatePreparedDeliveryBranch(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_DELIVERY_BRANCH_SECRET=1",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "Draft PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected incomplete draft recovery output, got:\n%s", output)
	}
	if !strings.Contains(output, "delivery status: incomplete (delivery prompt must not select a separate publish ref; resolve the blocker before a new run instead") {
		t.Fatalf("expected separate publish-ref failure to be surfaced, got:\n%s", output)
	}
	argsBytes, err := os.ReadFile(ghArgsPath)
	if err != nil {
		t.Fatalf("missing gh args capture: %v", err)
	}
	if !strings.Contains(string(argsBytes), "--draft") {
		t.Fatalf("expected safe fallback draft PR creation, got:\n%s", string(argsBytes))
	}
}

func TestEndToEndPRModeDoesNotFallbackPublishHistoryBlockedCandidateBranch(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "scripts", "security"), 0o755); err != nil {
		t.Fatal(err)
	}
	checkSensitiveText, err := os.ReadFile(filepath.Join(root, "scripts", "security", "check-sensitive-text.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-sensitive-text.sh"), checkSensitiveText, 0o755); err != nil {
		t.Fatal(err)
	}
	checkPushRange, err := os.ReadFile(filepath.Join(root, "scripts", "security", "check-push-range.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-push-range.sh"), checkPushRange, 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "add", "scripts/security/check-sensitive-text.sh", "scripts/security/check-push-range.sh")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_WRITE_LOCAL_PATH_CHANGE=1",
		"FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS=2",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery push-range policy failed") {
		t.Fatalf("expected range-scoped delivery blocker to prevent fallback publish, got:\n%s", output)
	}
	if _, err := os.Stat(ghArgsPath); !os.IsNotExist(err) {
		t.Fatalf("did not expect gh pr create after blocked incomplete fallback, err=%v", err)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) != "" {
		t.Fatalf("expected no delivery refs after blocked incomplete fallback, got: %s", refsOut)
	}
}

func TestEndToEndPRModeUsesTrustedPublishRangeScript(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "scripts", "security"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-sensitive-text.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-push-range.sh"), []byte("#!/usr/bin/env bash\necho MAIN-PASS\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "add", "scripts/security/check-sensitive-text.sh", "scripts/security/check-push-range.sh")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-push-range.sh"), []byte("#!/usr/bin/env bash\necho FEATURE-FAIL >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt", "scripts/security/check-push-range.sh")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "tighten delivery policy")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS=2",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected trusted base publish-range policy to allow publish, got:\n%s", output)
	}
	if _, err := os.Stat(ghArgsPath); err != nil {
		t.Fatalf("expected gh pr create when trusted base policy passes, err=%v", err)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) == "" {
		t.Fatalf("expected delivery ref after trusted publish-range validation, got: %s", refsOut)
	}
}

func TestEndToEndPRModeRejectsCandidateDeletingTrustedPushRangePolicy(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "scripts", "security"), 0o755); err != nil {
		t.Fatal(err)
	}
	checkSensitiveText, err := os.ReadFile(filepath.Join(root, "scripts", "security", "check-sensitive-text.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-sensitive-text.sh"), checkSensitiveText, 0o755); err != nil {
		t.Fatal(err)
	}
	checkPushRange, err := os.ReadFile(filepath.Join(root, "scripts", "security", "check-push-range.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "scripts", "security", "check-push-range.sh"), checkPushRange, 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", "scripts/security/check-sensitive-text.sh", "scripts/security/check-push-range.sh")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	runCmd(t, td, nil, "git", "-C", seed, "rm", "scripts/security/check-push-range.sh")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "delete push-range policy")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_WRITE_LOCAL_PATH_CHANGE=1",
		"FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS=2",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery push-range policy failed") {
		t.Fatalf("expected trusted base push-range policy to reject candidate bypass after script deletion, got:\n%s", output)
	}
	if _, err := os.Stat(ghArgsPath); !os.IsNotExist(err) {
		t.Fatalf("did not expect gh pr create when trusted base policy blocks publish, err=%v", err)
	}
}

func TestEndToEndPRModeReportsExistingPRAfterMergeabilityFailure(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_GH_PR_VIEW_MERGEABLE=CONFLICTING")
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	for _, want := range []string{
		"pull request is not mergeable yet (CONFLICTING): https://example.com/example/test/pull/123",
		"run failed after delivery artifacts were created.",
		"latest PR: https://example.com/example/test/pull/123",
		"latest delivery commits: https://github.com/example-org/example-repo/commits/deepreview/feature/test/",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected mergeability failure summary to include %q, got:\n%s", want, output)
		}
	}
	if strings.Contains(output, "run exited before delivery; no push or PR was created.") {
		t.Fatalf("expected delivery-aware failure summary, got:\n%s", output)
	}
	if !strings.Contains(output, "outcome: failed") {
		t.Fatalf("expected failed outcome, got:\n%s", output)
	}
	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	if got := remoteDeepreviewRefCount(t, userClone); got != 1 {
		t.Fatalf("expected 1 delivery ref after mergeability failure, got %d", got)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	bodyBytes, err := os.ReadFile(filepath.Join(runsGlob[0], "pr-body.md"))
	if err != nil {
		t.Fatalf("missing pr-body.md after published PR failure: %v", err)
	}
	body := string(bodyBytes)
	if strings.Contains(body, "after final delivery validation passed") {
		t.Fatalf("pr body should not claim validation already passed before mergeability failure, got:\n%s", body)
	}
	if strings.Contains(body, "ready for review and merge") {
		t.Fatalf("pr body should not advertise merge readiness on failure path, got:\n%s", body)
	}
}

func TestEndToEndPRModeWaitsForTransientMergeabilityState(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	sequenceStatePath := filepath.Join(td, "gh-pr-view-sequence-state.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_GH_PR_VIEW_SEQUENCE_STATE_PATH="+sequenceStatePath,
		"FAKE_GH_PR_VIEW_MERGEABLE_SEQUENCE=UNKNOWN,MERGEABLE",
		"FAKE_GH_PR_VIEW_MERGE_STATE_STATUS_SEQUENCE=UNKNOWN,CLEAN",
	)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected successful pr delivery output, got: %s", output)
	}

	sequenceBytes, err := os.ReadFile(sequenceStatePath)
	if err != nil {
		t.Fatalf("missing mergeability poll sequence state: %v", err)
	}
	polls, err := strconv.Atoi(strings.TrimSpace(string(sequenceBytes)))
	if err != nil {
		t.Fatalf("invalid mergeability poll count %q: %v", string(sequenceBytes), err)
	}
	if polls < 2 {
		t.Fatalf("expected mergeability validation to poll more than once, got %d", polls)
	}
}

func TestInterruptCancelsRunAndCleansUp(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_SLEEP_MS=2000")
	stdout, stderr, exitCode := runCmdWithInterrupt(
		t,
		root,
		env,
		350*time.Millisecond,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	if exitCode != 130 {
		t.Fatalf("expected interrupt exit code 130, got %d\nstdout=\n%s\nstderr=\n%s", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "run canceled by user; cleanup completed") {
		t.Fatalf("expected cancellation completion message, stderr:\n%s", stderr)
	}
	if !strings.Contains(stderr, "deepreview failure summary:") {
		t.Fatalf("expected artifact summary on interrupt, stderr:\n%s", stderr)
	}
	if !strings.Contains(stderr, "run exited before delivery; no push or PR was created.") {
		t.Fatalf("expected delivery guidance in interrupt summary, stderr:\n%s", stderr)
	}
	if strings.Contains(stdout, "deepreview completed:") {
		t.Fatalf("run should not report successful completion after interrupt")
	}

	var lockFiles []string
	err := filepath.Walk(filepath.Join(workspace, "locks"), func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if !info.IsDir() && strings.HasSuffix(path, ".lock") {
			lockFiles = append(lockFiles, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(lockFiles) != 0 {
		t.Fatalf("expected lock cleanup, found: %v", lockFiles)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected one run directory, got %d", len(runsGlob))
	}
	// Interrupt cleanup can lag a bit behind process exit when the full package
	// is under load, so allow a slightly longer window before declaring failure.
	waitForNoWorktreeDirs(t, runsGlob[0], 15*time.Second)

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
	if before != after {
		t.Fatalf("source branch should remain unchanged after interrupt")
	}
}

func TestReviewStageRestartsStalledWorkerAndRequiresFullCoverage(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"FAKE_CODEX_REQUIRE_SELF_AUDIT_REVIEW_PROMPT=1",
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"FAKE_CODEX_STALL_ONCE_MS_WORKER_2=15000",
	)

	output, logs := runCmdCapture(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "2",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery skipped: no deliverable repository changes were produced") {
		t.Fatalf("expected skipped-delivery summary output, got: %s", output)
	}
	if !strings.Contains(logs, "worker-02 inactive for") {
		t.Fatalf("expected worker-02 inactivity restart evidence in logs, got:\n%s", logs)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review-01.md")); err != nil {
		t.Fatalf("expected worker-01 review artifact, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review-02.md")); err != nil {
		t.Fatalf("expected worker-02 review artifact after restart, got: %v", err)
	}
}

func TestReviewStageDoesNotReuseStaleArtifactsFromKilledWorker(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)
	stallingCodex := buildReviewArtifactStallCodexWrapper(t, fakeCodex)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	stallMarkerPath := filepath.Join(td, "stall-once.marker")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, stallingCodex, fakeGH)
	env = append(env,
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"STALL_MARKER_PATH="+stallMarkerPath,
		"STALL_SECONDS=15",
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "independent review report missing") {
		t.Fatalf("expected review-stage stale artifact rejection, got: %s", output)
	}
	if strings.Contains(output, "requires another review round") {
		t.Fatalf("did not expect stale review artifact reuse to drive max-round flow, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "review-01.md")); !os.IsNotExist(err) {
		t.Fatalf("did not expect canonical review-01.md after stale-artifact rejection, err=%v", err)
	}
}

func TestEndToEndPRModeUsesNormalInheritedCodexEnvironment(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module example.com/testrepo\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "hello"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "hello", "hello.go"), []byte("package hello\n\nfunc Value() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "hello", "hello_test.go"), []byte("package hello\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatalf(\"unexpected value\")\n\t}\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", "go.mod", "hello/hello.go", "hello/hello_test.go")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"FAKE_CODEX_REQUIRE_PROMPT_OUTPUTS_WITHIN_CWD=1",
		"FAKE_CODEX_RUN_GO_TEST_WITH_INHERITED_ENV=1",
	)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery skipped: no deliverable repository changes were produced") {
		t.Fatalf("expected skipped-delivery summary output, got: %s", output)
	}
}

func TestEndToEndPRModeIgnoresUntrackedOperationalArtifactsDuringRoundChangeDetection(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"FAKE_CODEX_WRITE_OPERATIONAL_TMP=1",
	)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery skipped: no deliverable repository changes were produced") {
		t.Fatalf("expected skipped-delivery summary output, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-02")); !os.IsNotExist(err) {
		t.Fatalf("did not expect a redundant second round after a clean stop, err=%v", err)
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runDir, "final-summary.md"))
	if err != nil {
		t.Fatalf("expected final-summary.md after skipped delivery: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- delivery: `skipped`") {
		t.Fatalf("expected skipped delivery marker in final summary, got:\n%s", string(finalSummaryBytes))
	}
	if _, err := os.Stat(filepath.Join(runDir, "pr-body.md")); !os.IsNotExist(err) {
		t.Fatalf("pr-body.md should not be created on skipped delivery")
	}
}

func TestEndToEndPRModeAllowsNewTrackedFilesUnderRepoOwnedOperationalPath(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, ".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".tmp", "tracked.txt"), []byte("repo-owned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", ".tmp/tracked.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_ADD_REPO_TMP_FILE=1",
		"FAKE_CODEX_WRITE_OPERATIONAL_TMP=1",
	)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected pr delivery output, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	var deliveryRef string
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if strings.Contains(ref, "origin/deepreview/main/") {
			deliveryRef = ref
			break
		}
	}
	if deliveryRef == "" {
		t.Fatalf("expected deepreview delivery ref, got: %s", refsOut)
	}
	tree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", deliveryRef)
	if !strings.Contains(tree, ".tmp/repo-added.txt") {
		t.Fatalf("expected repo-owned .tmp file to be delivered, ref=%s tree:\n%s", deliveryRef, tree)
	}
	if strings.Contains(tree, ".tmp/go-build-cache/") {
		t.Fatalf("did not expect operational go-build-cache under repo-owned .tmp path, ref=%s tree:\n%s", deliveryRef, tree)
	}
}

func TestEndToEndPRModeReservesDeepreviewTmpArtifactsInsideRepoOwnedTmp(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed main")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.MkdirAll(filepath.Join(seed, ".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".tmp", "tracked.txt"), []byte("repo-owned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", ".tmp/tracked.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected PR delivery output, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	var deliveryRef string
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if strings.Contains(ref, "origin/deepreview/feature/test/") {
			deliveryRef = ref
			break
		}
	}
	if deliveryRef == "" {
		t.Fatalf("expected deepreview delivery ref, got: %s", refsOut)
	}
	tree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", deliveryRef)
	if !strings.Contains(tree, ".tmp/tracked.txt") {
		t.Fatalf("expected repo-owned .tmp baseline content to remain deliverable, ref=%s tree:\n%s", deliveryRef, tree)
	}
	if strings.Contains(tree, ".tmp/deepreview/") {
		t.Fatalf("did not expect reserved deepreview tmp artifacts to be delivered, ref=%s tree:\n%s", deliveryRef, tree)
	}
}

func TestRunFailsWhenExecuteForceCommitsNewOperationalArtifacts(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_FORCE_ADD_OPERATIONAL_TMP=1")
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "operational artifacts must not be committed: .tmp/go-build-cache/forced-cache.txt") {
		t.Fatalf("expected operational artifact validation failure, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "final-summary.md")); !os.IsNotExist(err) {
		t.Fatalf("did not expect final-summary.md after execute-stage validation failure")
	}
}

func TestEndToEndPRModeFailsWhenNoChangesButCodexStillRequestsAnotherRound(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"FAKE_CODEX_DECISION=continue",
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"FAKE_CODEX_STALL_ONCE_CONTAINS=prompt 2 of 2",
		"FAKE_CODEX_STALL_ONCE_MS_MATCH=15000",
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "requires another review round") {
		t.Fatalf("expected max-round failure output, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "final-summary.md")); !os.IsNotExist(err) {
		t.Fatalf("did not expect final-summary.md after max-round failure")
	}
}

func TestEndToEndPRModeRecreatesExecuteWorktreeBeforeRetryAfterStall(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)
	stallingCodex := buildExecuteStallCodexWrapper(t, fakeCodex)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	stallMarkerPath := filepath.Join(td, "stall-once.marker")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, stallingCodex, fakeGH)
	env = append(env,
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"STALL_MARKER_PATH="+stallMarkerPath,
		"STALL_SECONDS=15",
	)
	output, logs := runCmdCapture(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected PR delivery output, got: %s", output)
	}
	if !strings.Contains(logs, "execute / implement, verify, finalize inactive for") {
		t.Fatalf("expected execute-stage inactivity restart evidence in logs, got:\n%s", logs)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	var deliveryRef string
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if strings.Contains(ref, "origin/deepreview/main/") {
			deliveryRef = ref
			break
		}
	}
	if deliveryRef == "" {
		t.Fatalf("expected deepreview delivery ref, got: %s", refsOut)
	}
	tree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", deliveryRef)
	if strings.Contains(tree, "stale_execute_attempt.txt") {
		t.Fatalf("stalled execute attempt file leaked into delivery ref %s:\n%s", deliveryRef, tree)
	}
	logOut := runCmd(t, td, nil, "git", "-C", userClone, "log", "--format=%s", deliveryRef)
	if strings.Contains(logOut, "stale stalled attempt") {
		t.Fatalf("stalled execute attempt commit leaked into delivery history for %s:\n%s", deliveryRef, logOut)
	}
}

func TestEndToEndPRModeRetriesExecutePromptWithFreshContextAfterStall(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)
	stallingCodex := buildExecuteStallCodexWrapperWithInvocationLog(t, fakeCodex)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	stallMarkerPath := filepath.Join(td, "stall-once.marker")
	invocationsLogPath := filepath.Join(td, "invocations.log")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, stallingCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"FAKE_CODEX_DECISION=continue",
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"STALL_MARKER_PATH="+stallMarkerPath,
		"STALL_SECONDS=15",
		"INVOCATIONS_LOG_PATH="+invocationsLogPath,
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "requires another review round") {
		t.Fatalf("expected max-round failure output, got: %s", output)
	}

	logBytes, err := os.ReadFile(invocationsLogPath)
	if err != nil {
		t.Fatalf("read invocation log: %v", err)
	}
	lines := strings.FieldsFunc(strings.TrimSpace(string(logBytes)), func(r rune) bool { return r == '\n' || r == '\r' })
	if len(lines) != 4 {
		t.Fatalf("expected 4 prompt invocations, got %d:\n%s", len(lines), string(logBytes))
	}
	if lines[0] != "ARGS:exec --skip-git-repo-check --json -" {
		t.Fatalf("expected review worker to start fresh, got %q", lines[0])
	}
	if lines[1] != "ARGS:exec --skip-git-repo-check --json -" {
		t.Fatalf("expected execute prompt 1 to start fresh, got %q", lines[1])
	}
	if !strings.Contains(lines[2], "ARGS:run fake-profile -- codex exec resume ") {
		t.Fatalf("expected first execute prompt 2 attempt to resume the prompt 1 thread, got %q", lines[2])
	}
	if lines[3] != "ARGS:exec --skip-git-repo-check --json -" {
		t.Fatalf("expected retried execute prompt 2 attempt to restart fresh, got %q", lines[3])
	}
}

func TestEndToEndPRModeDoesNotReuseStaleExecuteStatusArtifactsFromKilledPrompt(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)
	stallingCodex := buildExecuteArtifactStallCodexWrapper(t, fakeCodex)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	stallMarkerPath := filepath.Join(td, "stall-once.marker")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, stallingCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"STALL_MARKER_PATH="+stallMarkerPath,
		"STALL_SECONDS=15",
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "file does not exist") {
		t.Fatalf("expected execute-stage failure from missing fresh status/summary outputs, got: %s", output)
	}
	if strings.Contains(output, "requires another review round") {
		t.Fatalf("did not expect stale round status to drive max-round failure, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-status.json")); !os.IsNotExist(err) {
		t.Fatalf("did not expect canonical round-status.json after stale-artifact rejection, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-summary.md")); !os.IsNotExist(err) {
		t.Fatalf("did not expect canonical round-summary.md after stale-artifact rejection, err=%v", err)
	}
}

func TestEndToEndPRModeCompletesAfterOneCleanStopDecision(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env, "FAKE_CODEX_SKIP_CODE_CHANGE=1")
	output := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "delivery skipped: no deliverable repository changes were produced") {
		t.Fatalf("expected skipped-delivery summary output, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/main")
	if before != after {
		t.Fatalf("source branch should remain unchanged after skipped delivery")
	}

	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) != "" {
		t.Fatalf("expected no delivery branch refs after no-deliverable failure, got: %s", refsOut)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-02")); !os.IsNotExist(err) {
		t.Fatalf("did not expect a redundant second round after a clean stop, err=%v", err)
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runDir, "final-summary.md"))
	if err != nil {
		t.Fatalf("expected final-summary.md after skipped delivery: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- delivery: `skipped`") {
		t.Fatalf("expected skipped delivery marker in final summary, got:\n%s", string(finalSummaryBytes))
	}
	if _, err := os.Stat(filepath.Join(runDir, "pr-body.md")); !os.IsNotExist(err) {
		t.Fatalf("pr-body.md should not be created on skipped delivery")
	}
}

func TestRunReviewsChangedRoundThenStopsOnCleanRound(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_CHANGE_CONTENT_BY_ROUND=1",
		"FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS=2",
	)
	out := runCmd(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "yolo",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(out, "deepreview completed:") {
		t.Fatalf("expected successful completion output, got: %s", out)
	}
	if !strings.Contains(out, "changes pushed:") {
		t.Fatalf("expected yolo delivery output, got: %s", out)
	}
	if !strings.Contains(out, "final review status: decision `stop`") {
		t.Fatalf("expected final review status context, got: %s", out)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
	if before == after {
		t.Fatalf("expected change-driven review flow to complete delivery and update remote source branch")
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-02", "round-summary.md")); err != nil {
		t.Fatalf("expected second-round artifacts, missing round-02 summary: %v", err)
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runDir, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	if !strings.Contains(string(finalSummaryBytes), "- rounds: `2`") {
		t.Fatalf("expected final summary to record both execute rounds, got:\n%s", string(finalSummaryBytes))
	}
}

func TestEndToEndPRModeDiscardsStaleDeliveryCommitBeforeRetry(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)
	stallingCodex := buildStageCommitStallCodexWrapper(
		t,
		fakeCodex,
		"deepreview final delivery stage",
		"stale_delivery_attempt.txt",
		"stale delivery attempt",
	)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	stallMarkerPath := filepath.Join(td, "stall-once.marker")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, stallingCodex, fakeGH)
	env = append(env,
		"DEEPREVIEW_REVIEW_INACTIVITY_SECONDS=2",
		"DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS=1",
		"DEEPREVIEW_REVIEW_MAX_RESTARTS=1",
		"STALL_MARKER_PATH="+stallMarkerPath,
		"STALL_SECONDS=15",
	)
	output, logs := runCmdCapture(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected PR delivery output, got: %s", output)
	}
	if !strings.Contains(logs, "delivery / merge-ready publish inactive for") {
		t.Fatalf("expected delivery retry evidence in logs, got:\n%s", logs)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	var deliveryRef string
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if strings.Contains(ref, "origin/deepreview/main/") {
			deliveryRef = ref
			break
		}
	}
	if deliveryRef == "" {
		t.Fatalf("expected deepreview delivery ref, got: %s", refsOut)
	}
	tree := runCmd(t, td, nil, "git", "-C", userClone, "ls-tree", "-r", "--name-only", deliveryRef)
	if strings.Contains(tree, "stale_delivery_attempt.txt") {
		t.Fatalf("stale delivery file leaked into delivery ref %s:\n%s", deliveryRef, tree)
	}
	logOut := runCmd(t, td, nil, "git", "-C", userClone, "log", "--format=%s", deliveryRef)
	if strings.Contains(logOut, "stale delivery attempt") {
		t.Fatalf("stale delivery commit leaked into delivery history for %s:\n%s", deliveryRef, logOut)
	}
}

func TestRunPRModePublishesIncompleteDraftPRWhenAnotherRoundIsStillRequiredAtMax(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")
	ghArgsPath := filepath.Join(td, "gh-create-args.txt")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_DECISION=continue",
		"FAKE_GH_CAPTURE_ARGS_PATH="+ghArgsPath,
	)
	output := runCmdExpectExit(t, 2, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "2",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "Draft PR created: https://example.com/example/test/pull/123") {
		t.Fatalf("expected incomplete draft PR summary output, got: %s", output)
	}
	if !strings.Contains(output, "delivery status: incomplete") {
		t.Fatalf("expected incomplete delivery status output, got: %s", output)
	}
	if !strings.Contains(output, "requires another review round") {
		t.Fatalf("expected the original max-rounds blocker, got: %s", output)
	}
	if strings.Contains(output, "deepreview completed:") {
		t.Fatalf("max-rounds incomplete draft reported success: %s", output)
	}

	argsBytes, err := os.ReadFile(ghArgsPath)
	if err != nil {
		t.Fatalf("missing gh args capture: %v", err)
	}
	argsText := string(argsBytes)
	if !strings.Contains(argsText, "--draft") {
		t.Fatalf("expected draft flag in gh pr create args, got:\n%s", argsText)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	titleBytes, err := os.ReadFile(filepath.Join(runDir, "pr-title.txt"))
	if err != nil {
		t.Fatalf("missing pr-title.txt: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(titleBytes)), "[INCOMPLETE] deepreview:") {
		t.Fatalf("expected incomplete title prefix, got: %s", string(titleBytes))
	}
	bodyBytes, err := os.ReadFile(filepath.Join(runDir, "pr-body.md"))
	if err != nil {
		t.Fatalf("missing pr-body.md: %v", err)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "do not merge this PR as-is") {
		t.Fatalf("expected incomplete warning in pr body, got:\n%s", body)
	}
	if !strings.Contains(body, "latest decision: `continue`") {
		t.Fatalf("expected latest continue status in pr body, got:\n%s", body)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	var deliveryRef string
	for _, ref := range strings.Split(strings.TrimSpace(refsOut), "\n") {
		ref = strings.TrimSpace(ref)
		if strings.Contains(ref, "origin/deepreview/feature/test/") {
			deliveryRef = ref
			break
		}
	}
	if deliveryRef == "" {
		t.Fatalf("expected deepreview delivery ref, got: %s", refsOut)
	}
	if got := remoteDeepreviewRefCount(t, userClone); got != 1 {
		t.Fatalf("expected 1 delivery ref at max rounds, got %d", got)
	}
	finalSummaryBytes, err := os.ReadFile(filepath.Join(runDir, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	finalSummary := string(finalSummaryBytes)
	if !strings.Contains(finalSummary, "- delivery: `incomplete-draft`") {
		t.Fatalf("expected incomplete draft marker in final summary, got:\n%s", finalSummary)
	}
	if !strings.Contains(finalSummary, "## pull request") {
		t.Fatalf("expected pull request section in final summary, got:\n%s", finalSummary)
	}
}

func TestRunPRModeDoesNotPublishInvalidExecuteRound(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, ".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".tmp", "tracked.txt"), []byte("repo-owned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", ".tmp/tracked.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "main")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_ADD_REPO_TMP_FILE=1",
		"FAKE_CODEX_DECISION=continue",
		"FAKE_CODEX_WRITE_INVALID_ROUND_STATUS=1",
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "main",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "round status must be a JSON object") {
		t.Fatalf("expected invalid round status failure, got: %s", output)
	}

	runsGlob, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runsGlob) != 1 {
		t.Fatalf("expected 1 run dir, got %d", len(runsGlob))
	}
	runDir := runsGlob[0]
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-summary.md")); err != nil {
		t.Fatalf("missing round-summary.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round-status.json")); err != nil {
		t.Fatalf("missing round-status.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "round-01", "round.json")); !os.IsNotExist(err) {
		t.Fatalf("did not expect round.json for failed round, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "pr-body.md")); !os.IsNotExist(err) {
		t.Fatalf("did not expect PR body for invalid execute round, got err=%v", err)
	}
	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) != "" {
		t.Fatalf("did not expect delivery ref for invalid execute round, got: %s", refsOut)
	}
}

func TestRunPRModeIncompleteDraftRejectsPrivacyBlockedDocsWithoutAutoSanitizing(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")
	workspace := filepath.Join(td, "workspace")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "docs", "generated.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md", "docs/generated.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")

	env := baseEnv(t, root, workspace, fakeCodex, fakeGH)
	env = append(env,
		"FAKE_CODEX_WRITE_DOC_LOCAL_PATH_CHANGE=1",
		"FAKE_CODEX_DECISION=continue",
	)
	output := runCmdExpectFailure(t, root, env,
		bin,
		"review",
		userClone,
		"--source-branch", "feature/test",
		"--concurrency", "1",
		"--max-rounds", "1",
		"--mode", "pr",
		"--trust-repo",
		"--no-tui",
	)
	if !strings.Contains(output, "privacy scan failed: local path pattern matched in docs/generated.md") {
		t.Fatalf("expected privacy-blocked incomplete draft failure, got: %s", output)
	}

	runCmd(t, td, nil, "git", "-C", userClone, "fetch", "origin")
	refsOut := runCmd(t, td, nil, "git", "-C", userClone, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin/deepreview")
	if strings.TrimSpace(refsOut) != "" {
		t.Fatalf("did not expect delivery ref after privacy-blocked incomplete draft failure, got: %s", refsOut)
	}
}

func TestInvalidStageOutputsStopBeforePromptTwo(t *testing.T) {
	root := repoRoot(t)
	bin := buildBinary(t, root)
	fakeCodex, fakeGH := buildFakeBinaries(t, root)

	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	userClone := filepath.Join(td, "user")

	runCmd(t, td, nil, "git", "init", "--bare", remote)
	runCmd(t, td, nil, "git", "clone", remote, seed)
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.email", "test@example.com")
	runCmd(t, td, nil, "git", "-C", seed, "config", "user.name", "Test User")
	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "README.md")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "seed")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "main")

	runCmd(t, td, nil, "git", "-C", seed, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, td, nil, "git", "-C", seed, "add", "feature.txt")
	runCmd(t, td, nil, "git", "-C", seed, "commit", "-m", "feature")
	runCmd(t, td, nil, "git", "-C", seed, "push", "-u", "origin", "feature/test")

	cloneUserRepoWithGitHubOrigin(t, td, remote, userClone)
	runCmd(t, td, nil, "git", "-C", userClone, "checkout", "feature/test")
	sourceSHA := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")

	cases := []struct {
		name           string
		env            []string
		wantOutput     string
		wantPrompt1    bool
		wantTriageJSON bool
	}{
		{
			name:           "malformed triage",
			env:            []string{"FAKE_CODEX_TRIAGE_FIXTURE=malformed"},
			wantOutput:     "triage decision is malformed",
			wantPrompt1:    true,
			wantTriageJSON: true,
		},
		{
			name:           "weak accept",
			env:            []string{"FAKE_CODEX_TRIAGE_FIXTURE=low"},
			wantOutput:     "weak-item",
			wantPrompt1:    true,
			wantTriageJSON: true,
		},
		{
			name:        "missing triage",
			env:         []string{"FAKE_CODEX_TRIAGE_FIXTURE=missing"},
			wantOutput:  "triage decision missing",
			wantPrompt1: true,
		},
		{
			name:           "empty triage",
			env:            []string{"FAKE_CODEX_TRIAGE_FIXTURE=empty"},
			wantOutput:     "triage decision is empty",
			wantPrompt1:    true,
			wantTriageJSON: true,
		},
		{
			name:       "empty review",
			env:        []string{"FAKE_CODEX_REVIEW_FIXTURE=empty"},
			wantOutput: "independent review report is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			env := append(baseEnv(t, root, workspace, fakeCodex, fakeGH), tc.env...)
			before := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
			output := runCmdExpectFailure(t, root, env,
				bin,
				"review",
				userClone,
				"--source-branch", "feature/test",
				"--concurrency", "1",
				"--max-rounds", "1",
				"--mode", "pr",
				"--trust-repo",
				"--retain-raw-logs",
				"--no-tui",
			)
			if !strings.Contains(output, tc.wantOutput) {
				t.Fatalf("expected %q in output, got: %s", tc.wantOutput, output)
			}
			after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
			if before != after {
				t.Fatalf("source branch moved from %s to %s", before, after)
			}
			runDir := singleRunDir(t, workspace)
			assertNoExecutePromptTwo(t, runDir)
			prompt1 := filepath.Join(runDir, "round-01", "execute", "prompt-01.stdout.jsonl")
			if tc.wantPrompt1 {
				if _, err := os.Stat(prompt1); err != nil {
					t.Fatalf("expected prompt 1 log: %v", err)
				}
			} else if _, err := os.Stat(prompt1); !os.IsNotExist(err) {
				t.Fatalf("did not expect prompt 1 log, err=%v", err)
			}
			triageJSON := filepath.Join(runDir, "round-01", "round-triage.json")
			if tc.wantTriageJSON {
				if _, err := os.Stat(triageJSON); err != nil {
					t.Fatalf("expected canonical triage decision: %v", err)
				}
			} else if _, err := os.Stat(triageJSON); !os.IsNotExist(err) {
				t.Fatalf("did not expect canonical triage decision, err=%v", err)
			}
			assertCandidateAtSource(t, workspace, userClone, "feature/test", sourceSHA, runDir)
		})
	}

	t.Run("explicit no-op reaches prompt 2", func(t *testing.T) {
		workspace := t.TempDir()
		env := append(baseEnv(t, root, workspace, fakeCodex, fakeGH),
			"FAKE_CODEX_TRIAGE_FIXTURE=noop",
			"FAKE_CODEX_SKIP_CODE_CHANGE=1",
		)
		output := runCmd(t, root, env,
			bin,
			"review",
			userClone,
			"--source-branch", "feature/test",
			"--concurrency", "1",
			"--max-rounds", "1",
			"--mode", "pr",
			"--trust-repo",
			"--retain-raw-logs",
			"--no-tui",
		)
		if !strings.Contains(output, "delivery skipped: no deliverable repository changes were produced") {
			t.Fatalf("expected skipped delivery after explicit no-op, got: %s", output)
		}
		runDir := singleRunDir(t, workspace)
		if _, err := os.Stat(filepath.Join(runDir, "round-01", "execute", "prompt-02.stdout.jsonl")); err != nil {
			t.Fatalf("expected prompt 2 log after explicit no-op: %v", err)
		}
		body, err := os.ReadFile(filepath.Join(runDir, "round-01", "round-triage.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"no_op":true`) {
			t.Fatalf("expected explicit no_op decision, got: %s", string(body))
		}
		after := runCmd(t, td, nil, "git", "-C", userClone, "rev-parse", "origin/feature/test")
		if after != sourceSHA {
			t.Fatalf("source branch moved from %s to %s", sourceSHA, after)
		}
		assertCandidateAtSource(t, workspace, userClone, "feature/test", sourceSHA, runDir)
	})
}

func singleRunDir(t *testing.T, workspace string) string {
	t.Helper()
	runs, err := filepath.Glob(filepath.Join(workspace, "runs", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run dir, got %d (%v)", len(runs), runs)
	}
	return runs[0]
}

func assertNoExecutePromptTwo(t *testing.T, runDir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(runDir, "round-01", "execute", "prompt-02*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("prompt 2 started: %v", matches)
	}
}

func assertCandidateAtSource(t *testing.T, workspace, userClone, sourceBranch, sourceSHA, runDir string) {
	t.Helper()
	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, userClone)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	managed := filepath.Join(append([]string{workspace, "repos"}, append(identity.NamespaceSegments(), "branches", FilesystemSafeKey(sourceBranch))...)...)
	ref := "refs/heads/deepreview/candidate/" + SanitizeSegment(sourceBranch) + "/" + SanitizeSegment(filepath.Base(runDir))
	got := runCmd(t, workspace, nil, "git", "-C", managed, "rev-parse", ref)
	if got != sourceSHA {
		t.Fatalf("candidate %s is %s, source is %s", ref, got, sourceSHA)
	}
}

func TestInstalledBinaryDryRunUsesEmbeddedPrompts(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal("go is required to build the installed binary")
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	repo := createSyncedGitHubLikeRepo(t, "feature/test")
	root := repoRoot(t)
	binPath := filepath.Join(t.TempDir(), "deepreview")
	build := exec.Command(goBin, "build", "-trimpath", "-o", binPath, "./cmd/deepreview")
	build.Dir = root
	build.Env = replaceEnv(os.Environ(), "GOTOOLCHAIN", "local")
	buildOut, err := build.CombinedOutput()
	if err != nil {
		t.Fatalf("build failed: %v\n%s", err, buildOut)
	}

	workspace := t.TempDir()
	outside := t.TempDir()
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
	t.Setenv("DEEPREVIEW_WORKSPACE_ROOT", workspace)

	help := exec.Command(binPath, "--help")
	help.Dir = outside
	helpOut, err := help.CombinedOutput()
	if err != nil {
		t.Fatalf("help failed: %v\n%s", err, helpOut)
	}

	before := gitContentSnapshot(t, gitBin, repo)
	dry := exec.Command(binPath, "dry-run", repo, "--source-branch", "feature/test")
	dry.Dir = outside
	dryOut, err := dry.CombinedOutput()
	if err != nil {
		t.Fatalf("dry-run failed: %v\n%s", err, dryOut)
	}
	if !strings.Contains(string(dryOut), "triage and plan") {
		t.Fatalf("expected embedded queue step, got:\n%s", dryOut)
	}
	after := gitContentSnapshot(t, gitBin, repo)
	if before != after {
		t.Fatalf("dry-run changed git state\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(workspace, "runs")); !os.IsNotExist(err) {
		t.Fatalf("installed dry-run created a run directory: %v", err)
	}
}

func replaceEnv(base []string, key, value string) []string {
	prefix := key + "="
	next := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		next = append(next, entry)
	}
	return append(next, prefix+value)
}

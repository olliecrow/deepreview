package deepreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const envRequireMulticodex = "DEEPREVIEW_REQUIRE_MULTICODEX"
const envMulticodexSelectedProfilePath = "MULTICODEX_SELECTED_PROFILE_PATH"
const maxCodexEventBytes = 1 << 20

var openPromptLogFile = func(path string) (io.WriteCloser, error) {
	return openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
}

type CodexRunner struct {
	CodexBin      string
	Timeout       time.Duration
	RetainRawLogs bool
}

func (c CodexRunner) rawLogPaths(prefix string) []string {
	if !c.RetainRawLogs || strings.TrimSpace(prefix) == "" {
		return nil
	}
	return []string{prefix + ".stdout.jsonl", prefix + ".stderr.log"}
}

type codexLauncher struct {
	Command string
	Args    []string
	Display string
}

func (l codexLauncher) withArgs(args ...string) []string {
	command := make([]string, 0, 1+len(l.Args)+len(args))
	command = append(command, l.Command)
	command = append(command, l.Args...)
	command = append(command, args...)
	return command
}

type CodexRunHooks struct {
	Context       context.Context
	OnStdoutChunk func(chunk []byte)
	OnStderrChunk func(chunk []byte)
}

func (c *CodexRunner) buildCommand(ctx *CodexContext) []string {
	return c.buildCommandWithLauncher(codexLauncher{Command: c.CodexBin, Display: "codex"}, ctx)
}

func (c *CodexRunner) buildCommandWithLauncher(launcher codexLauncher, ctx *CodexContext) []string {
	command := launcher.withArgs("exec")
	if ctx != nil && strings.TrimSpace(ctx.ThreadID) != "" {
		command = append(command, "resume", ctx.ThreadID)
	}
	command = append(command,
		// deepreview may run codex from non-repo run directories during delivery.
		"--skip-git-repo-check",
		"--json", "-",
	)
	return command
}

func (c *CodexRunner) resolveLauncher() (codexLauncher, error) {
	if multicodexPath, err := exec.LookPath("multicodex"); err == nil {
		return codexLauncher{Command: multicodexPath, Display: "multicodex"}, nil
	}
	if requireMulticodex() {
		return codexLauncher{}, NewDeepReviewError("%s is set but multicodex is not available on PATH", envRequireMulticodex)
	}

	codexBin := strings.TrimSpace(c.CodexBin)
	if codexBin == "" {
		codexBin = "codex"
	}
	codexPath, err := exec.LookPath(codexBin)
	if err != nil {
		return codexLauncher{}, NewDeepReviewError("resolve codex executable: %v", err)
	}
	return codexLauncher{Command: codexPath, Display: "codex"}, nil
}

func (c *CodexRunner) resolveLauncherForContext(ctx *CodexContext) (codexLauncher, error) {
	if ctx != nil {
		profile := strings.TrimSpace(ctx.MulticodexProfile)
		if strings.HasPrefix(profile, "-") {
			return codexLauncher{}, NewDeepReviewError("invalid multicodex profile: %q", ctx.MulticodexProfile)
		}
		if profile != "" {
			multicodexPath, err := exec.LookPath("multicodex")
			if err != nil {
				return codexLauncher{}, NewDeepReviewError(
					"resume requires multicodex profile %q but multicodex is not available on PATH",
					profile,
				)
			}
			return codexLauncher{
				Command: multicodexPath,
				Args:    []string{"run", profile, "--", "codex"},
				Display: "multicodex",
			}, nil
		}
	}
	return c.resolveLauncher()
}

func requireMulticodex() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envRequireMulticodex))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (c *CodexRunner) RunPrompt(cwd, prompt string, ctx *CodexContext, logPrefixPath string) (CodexRunResult, error) {
	return c.RunPromptWithHooks(cwd, prompt, ctx, logPrefixPath, nil)
}

func (c *CodexRunner) RunPromptWithHooks(cwd, prompt string, ctx *CodexContext, logPrefixPath string, hooks *CodexRunHooks) (CodexRunResult, error) {
	if strings.TrimSpace(c.CodexBin) == "" {
		return CodexRunResult{}, NewDeepReviewError("codex binary must be configured")
	}
	if ctx != nil {
		if strings.HasPrefix(strings.TrimSpace(ctx.ThreadID), "-") {
			return CodexRunResult{}, NewDeepReviewError("invalid codex thread id: %q", ctx.ThreadID)
		}
		if strings.HasPrefix(strings.TrimSpace(ctx.MulticodexProfile), "-") {
			return CodexRunResult{}, NewDeepReviewError("invalid multicodex profile: %q", ctx.MulticodexProfile)
		}
	}
	parentCtx := context.Background()
	if hooks != nil && hooks.Context != nil {
		parentCtx = hooks.Context
	}
	runCtx, cancelRun := context.WithCancel(parentCtx)
	defer cancelRun()
	launcher, err := c.resolveLauncherForContext(ctx)
	if err != nil {
		return CodexRunResult{}, err
	}
	command := c.buildCommandWithLauncher(launcher, ctx)

	needsProfileFile := launcher.Display == "multicodex" && (ctx == nil || strings.TrimSpace(ctx.MulticodexProfile) == "")
	if (c.RetainRawLogs || needsProfileFile) && strings.TrimSpace(logPrefixPath) == "" {
		return CodexRunResult{}, NewDeepReviewError("raw log prefix is required")
	}
	stdoutPath := logPrefixPath + ".stdout.jsonl"
	stderrPath := logPrefixPath + ".stderr.log"
	selectedProfilePath := logPrefixPath + ".multicodex-profile.json"
	if c.RetainRawLogs || needsProfileFile {
		if err := mkdirPrivate(filepath.Dir(stdoutPath)); err != nil {
			return CodexRunResult{}, err
		}
	}
	var stdoutFile io.WriteCloser = discardWriteCloser{}
	var stderrFile io.WriteCloser = discardWriteCloser{}
	var openedStdout, openedStderr io.WriteCloser
	closeLogFiles := func() error {
		var closeErr error
		if openedStdout != nil {
			err := openedStdout.Close()
			openedStdout = nil
			if err != nil {
				closeErr = WrapDeepReviewError("codex log write failed: %w", err)
			}
		}
		if openedStderr != nil {
			err := openedStderr.Close()
			openedStderr = nil
			if err != nil && closeErr == nil {
				closeErr = WrapDeepReviewError("codex log write failed: %w", err)
			}
		}
		return closeErr
	}
	defer func() {
		_ = closeLogFiles()
	}()
	if c.RetainRawLogs {
		stdout, err := openPromptLogFile(stdoutPath)
		if err != nil {
			return CodexRunResult{}, err
		}
		openedStdout = stdout
		stdoutFile = stdout
		stderr, err := openPromptLogFile(stderrPath)
		if err != nil {
			return CodexRunResult{}, err
		}
		openedStderr = stderr
		stderrFile = stderr
	}

	parser := &codexEventParser{}
	if ctx != nil {
		parser.threadID = ctx.ThreadID
	}
	var streamMu sync.Mutex
	var streamErr error
	setStreamErr := func(err error) {
		if err == nil {
			return
		}
		streamMu.Lock()
		if streamErr == nil {
			streamErr = err
		}
		streamMu.Unlock()
		cancelRun()
	}
	writeStream := func(file io.Writer, chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		_, err := file.Write(chunk)
		if err != nil {
			return NewDeepReviewError("codex log write failed: %v", err)
		}
		return nil
	}
	streamCallbacks := &CommandStreamCallbacks{
		OnStdoutChunk: func(chunk []byte) {
			copied := append([]byte(nil), chunk...)
			streamMu.Lock()
			err := writeStream(stdoutFile, copied)
			if err == nil {
				err = parser.push(copied)
			}
			streamMu.Unlock()
			setStreamErr(err)
			if hooks != nil && hooks.OnStdoutChunk != nil {
				hooks.OnStdoutChunk(copied)
			}
		},
		OnStderrChunk: func(chunk []byte) {
			copied := append([]byte(nil), chunk...)
			streamMu.Lock()
			err := writeStream(stderrFile, copied)
			streamMu.Unlock()
			setStreamErr(err)
			if hooks != nil && hooks.OnStderrChunk != nil {
				hooks.OnStderrChunk(copied)
			}
		},
	}
	commandEnv := withEnvOverride(os.Environ(), envMulticodexSelectedProfilePath, "")
	if launcher.Display == "multicodex" && (ctx == nil || strings.TrimSpace(ctx.MulticodexProfile) == "") {
		commandEnv = withEnvOverride(commandEnv, envMulticodexSelectedProfilePath, selectedProfilePath)
	}
	completed, err := RunCommandContextWithEnvAndCallbacks(runCtx, command, cwd, commandEnv, prompt, true, c.Timeout, streamCallbacks)
	var profileModeErr error
	if needsProfileFile {
		profileModeErr = chmodRegularPrivateFile(selectedProfilePath)
	}
	streamMu.Lock()
	stdoutFile = discardWriteCloser{}
	stderrFile = discardWriteCloser{}
	closeErr := closeLogFiles()
	if streamErr == nil && closeErr != nil {
		streamErr = closeErr
	}
	capturedStreamErr := streamErr
	finishErr := parser.finish()
	threadID := parser.threadID
	streamMu.Unlock()

	if err != nil {
		var cmdErr *CommandExecutionError
		isCmdErr := errors.As(err, &cmdErr)
		internalAbortOnly := capturedStreamErr != nil &&
			parentCtx.Err() == nil &&
			isCmdErr && cmdErr.Canceled && !cmdErr.TimedOut
		if internalAbortOnly {
			var parseErr *codexEventParseError
			if completed.ReturnCode > 0 && errors.As(capturedStreamErr, &parseErr) {
				exitErr := &CommandExecutionError{
					Message:  "command failed: " + strings.Join(command, " "),
					Command:  command,
					Code:     completed.ReturnCode,
					Stdout:   completed.Stdout,
					Stderr:   completed.Stderr,
					TimedOut: false,
					Canceled: false,
				}
				return CodexRunResult{}, WrapDeepReviewError("%w (codex stdout parse diagnostic: %s)", exitErr, capturedStreamErr.Error())
			}
			return CodexRunResult{}, capturedStreamErr
		}
		diagErr := capturedStreamErr
		if diagErr == nil {
			diagErr = finishErr
		}
		if diagErr != nil {
			return CodexRunResult{}, WrapDeepReviewError("%w (codex stdout parse diagnostic: %s)", err, diagErr.Error())
		}
		return CodexRunResult{}, err
	}
	if capturedStreamErr != nil {
		return CodexRunResult{}, capturedStreamErr
	}
	if finishErr != nil {
		return CodexRunResult{}, finishErr
	}
	if profileModeErr != nil {
		return CodexRunResult{}, profileModeErr
	}

	discoveredProfile := ""
	if ctx != nil {
		discoveredProfile = strings.TrimSpace(ctx.MulticodexProfile)
	}
	if needsProfileFile {
		discoveredProfile = readSelectedMulticodexProfile(selectedProfilePath)
	}
	if threadID == "" {
		return CodexRunResult{}, NewDeepReviewError("codex run did not emit a thread id")
	}

	return CodexRunResult{
		ThreadID:          threadID,
		MulticodexProfile: discoveredProfile,
		UsedMulticodex:    launcher.Display == "multicodex",
		Stdout:            completed.Stdout,
		Stderr:            completed.Stderr,
	}, nil
}

func withEnvOverride(base []string, key, value string) []string {
	key = strings.TrimSpace(key)
	if key == "" {
		return append([]string{}, base...)
	}
	prefix := key + "="
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		env = append(env, kv)
	}
	if value != "" {
		env = append(env, prefix+value)
	}
	return env
}

type codexEventParseError struct {
	cause error
}

func (e *codexEventParseError) Error() string {
	return "failed parsing codex event json: " + e.cause.Error()
}

func (e *codexEventParseError) Unwrap() error {
	return e.cause
}

func (e *codexEventParseError) Is(target error) bool {
	return target == ErrDeepReview
}

type codexEventParser struct {
	pending  []byte
	threadID string
}

func (p *codexEventParser) push(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	p.pending = append(p.pending, chunk...)
	remaining := p.pending
	var parseErr error
	for {
		idx := bytes.IndexByte(remaining, '\n')
		if idx < 0 {
			if len(remaining) > maxCodexEventBytes {
				p.pending = nil
				return NewDeepReviewError("codex event exceeds %d bytes", maxCodexEventBytes)
			}
			break
		}
		line := remaining[:idx]
		remaining = remaining[idx+1:]
		if len(line) > maxCodexEventBytes {
			parseErr = NewDeepReviewError("codex event exceeds %d bytes", maxCodexEventBytes)
			break
		}
		if err := p.consumeLine(line); err != nil {
			parseErr = err
			break
		}
	}
	if len(remaining) == 0 {
		if cap(p.pending) > 64<<10 {
			p.pending = nil
		} else {
			p.pending = p.pending[:0]
		}
	} else if len(remaining) < len(p.pending) {
		n := copy(p.pending, remaining)
		p.pending = p.pending[:n]
	}
	if parseErr != nil {
		if len(p.pending) > maxCodexEventBytes {
			p.pending = nil
		}
		return parseErr
	}
	return nil
}

func (p *codexEventParser) finish() error {
	if len(bytes.TrimSpace(p.pending)) == 0 {
		p.pending = nil
		return nil
	}
	if len(p.pending) > maxCodexEventBytes {
		p.pending = nil
		return NewDeepReviewError("codex event exceeds %d bytes", maxCodexEventBytes)
	}
	line := p.pending
	p.pending = nil
	return p.consumeLine(line)
}

func (p *codexEventParser) consumeLine(line []byte) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	var event map[string]any
	if err := json.Unmarshal(trimmed, &event); err != nil {
		return &codexEventParseError{cause: err}
	}
	eventType, _ := event["type"].(string)
	if eventType == "thread.started" {
		if tid, ok := event["thread_id"].(string); ok && tid != "" {
			trimmedTID := strings.TrimSpace(tid)
			if strings.HasPrefix(trimmedTID, "-") {
				return NewDeepReviewError("invalid codex thread id: %q", tid)
			}
			p.threadID = trimmedTID
		}
	}
	return nil
}

func readSelectedMulticodexProfile(path string) string {
	payload, err := readArtifactFile(path)
	if err != nil {
		return ""
	}
	var metadata struct {
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(payload, &metadata); err != nil {
		return ""
	}
	profile := strings.TrimSpace(metadata.Profile)
	if strings.HasPrefix(profile, "-") {
		return ""
	}
	return profile
}

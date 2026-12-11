package deepreview

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type promptWatchdogPolicy struct {
	inactivity   time.Duration
	pollInterval time.Duration
	maxRestarts  int
}

func (o *Orchestrator) promptWatchdogPolicy() promptWatchdogPolicy {
	inactivity := o.config.ReviewInactivity
	if inactivity < 0 {
		inactivity = 0
	}
	pollInterval := o.config.ReviewActivityPoll
	if pollInterval <= 0 {
		pollInterval = stageHeartbeatInterval
	}
	if inactivity > 0 && pollInterval > inactivity {
		pollInterval = inactivity
	}
	maxRestarts := o.config.ReviewMaxRestarts
	if maxRestarts < 0 {
		maxRestarts = 0
	}
	return promptWatchdogPolicy{
		inactivity:   inactivity,
		pollInterval: pollInterval,
		maxRestarts:  maxRestarts,
	}
}

type promptInactivityError struct {
	inactivity time.Duration
	silence    time.Duration
}

func (e *promptInactivityError) Error() string {
	inactivity := e.inactivity.Round(time.Second)
	silence := e.silence.Round(time.Second)
	if inactivity <= 0 {
		return fmt.Sprintf("prompt stalled with %s of inactivity", silence)
	}
	return fmt.Sprintf("prompt stalled with %s of inactivity (limit %s)", silence, inactivity)
}

type monitoredPromptRequest struct {
	label               string
	cwd                 string
	prompt              string
	codexContext        *CodexContext
	resetContextOnRetry bool
	logPrefix           string
	useGitStatus        bool
	monitoredPaths      []string
}
type monitoredPromptCallbacks struct {
	onHeartbeat   func(elapsed, silence time.Duration)
	onBeforeRetry func(nextAttempt, maxAttempts int, inactivityErr *promptInactivityError) error
	onRestart     func(nextAttempt, maxAttempts int, inactivityErr *promptInactivityError)
}

func (o *Orchestrator) runPromptWithWatchdog(
	parent context.Context,
	request monitoredPromptRequest,
	callbacks monitoredPromptCallbacks,
) (CodexRunResult, int, error) {
	policy := o.promptWatchdogPolicy()
	maxAttempts := policy.maxRestarts + 1
	restarts := 0
	currentRequest := request
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptRequest := currentRequest
		attemptRequest.logPrefix = logPrefixForAttempt(request.logPrefix, attempt)
		attemptRequest.monitoredPaths = retargetAttemptLogs(request.monitoredPaths, request.logPrefix, attemptRequest.logPrefix)
		result, err := o.runPromptAttemptWithWatchdog(parent, attemptRequest, policy, callbacks.onHeartbeat)
		if err == nil {
			return result, restarts, nil
		}
		var inactivityErr *promptInactivityError
		if !errors.As(err, &inactivityErr) {
			return CodexRunResult{}, restarts, err
		}
		if attempt >= maxAttempts {
			return CodexRunResult{}, restarts, WrapDeepReviewError(
				"%s stalled after %d attempt(s): %w",
				currentRequest.label,
				maxAttempts,
				inactivityErr,
			)
		}
		restarts++
		o.RecordInactivityRestart()
		if callbacks.onBeforeRetry != nil {
			if retryErr := callbacks.onBeforeRetry(attempt+1, maxAttempts, inactivityErr); retryErr != nil {
				return CodexRunResult{}, restarts, retryErr
			}
		}
		if callbacks.onRestart != nil {
			callbacks.onRestart(attempt+1, maxAttempts, inactivityErr)
		}
		currentRequest = preparePromptRetryRequest(currentRequest)
	}
	return CodexRunResult{}, restarts, NewDeepReviewError("%s failed unexpectedly", currentRequest.label)
}
func logPrefixForAttempt(base string, attempt int) string {
	if attempt <= 1 {
		return base
	}
	return fmt.Sprintf("%s.attempt-%d", base, attempt)
}
func retargetAttemptLogs(paths []string, base, next string) []string {
	if base == next {
		return paths
	}
	oldStdout := base + ".stdout.jsonl"
	oldStderr := base + ".stderr.log"
	newStdout := next + ".stdout.jsonl"
	newStderr := next + ".stderr.log"
	retargeted := make([]string, len(paths))
	for i, path := range paths {
		switch path {
		case oldStdout:
			retargeted[i] = newStdout
		case oldStderr:
			retargeted[i] = newStderr
		default:
			retargeted[i] = path
		}
	}
	return retargeted
}
func preparePromptRetryRequest(request monitoredPromptRequest) monitoredPromptRequest {
	retryRequest := request
	if retryRequest.resetContextOnRetry {
		retryRequest.codexContext = nil
	}
	return retryRequest
}
func (o *Orchestrator) runPromptAttemptWithWatchdog(
	parent context.Context,
	request monitoredPromptRequest,
	policy promptWatchdogPolicy,
	onHeartbeat func(elapsed, silence time.Duration),
) (CodexRunResult, error) {
	if parent == nil {
		parent = context.Background()
	}
	start := time.Now()
	tracker := newPromptActivityTracker(start)
	lastGitSignature := ""
	if request.useGitStatus {
		if sig, ok := o.gitStatusActivitySignature(parent, request.cwd); ok {
			lastGitSignature = sig
		}
	}
	lastPathSignature := pathsActivitySignature(request.monitoredPaths)

	attemptCtx, cancelAttempt := context.WithCancel(parent)
	defer cancelAttempt()

	type runOutcome struct {
		result CodexRunResult
		err    error
	}
	resultCh := make(chan runOutcome, 1)
	go func() {
		result, err := o.codexRunner.RunPromptWithHooks(
			request.cwd,
			request.prompt,
			request.codexContext,
			request.logPrefix,
			&CodexRunHooks{
				Context: attemptCtx,
				OnStdoutChunk: func(_ []byte) {
					tracker.Mark()
				},
				OnStderrChunk: func(_ []byte) {
					tracker.Mark()
				},
			},
		)
		resultCh <- runOutcome{result: result, err: err}
	}()

	pollTicker := time.NewTicker(policy.pollInterval)
	defer pollTicker.Stop()
	var heartbeatTicker *time.Ticker
	var heartbeatCh <-chan time.Time
	if onHeartbeat != nil {
		heartbeatTicker = time.NewTicker(stageHeartbeatInterval)
		defer heartbeatTicker.Stop()
		heartbeatCh = heartbeatTicker.C
	}

	for {
		select {
		case outcome := <-resultCh:
			return outcome.result, outcome.err
		case <-pollTicker.C:
			if parent.Err() != nil {
				cancelAttempt()
				outcome := <-resultCh
				if outcome.err != nil {
					return CodexRunResult{}, outcome.err
				}
				return CodexRunResult{}, parent.Err()
			}
			if request.useGitStatus {
				if sig, ok := o.gitStatusActivitySignature(attemptCtx, request.cwd); ok && sig != lastGitSignature {
					lastGitSignature = sig
					tracker.Mark()
				}
			}
			pathSignature := pathsActivitySignature(request.monitoredPaths)
			if pathSignature != lastPathSignature {
				lastPathSignature = pathSignature
				tracker.Mark()
			}
			silence := tracker.Silence()
			if policy.inactivity > 0 && silence >= policy.inactivity {
				cancelAttempt()
				outcome := <-resultCh
				if parent.Err() != nil {
					if outcome.err != nil {
						return CodexRunResult{}, outcome.err
					}
					return CodexRunResult{}, parent.Err()
				}
				if outcome.err == nil {
					return outcome.result, nil
				}
				return CodexRunResult{}, &promptInactivityError{
					inactivity: policy.inactivity,
					silence:    silence,
				}
			}
		case <-heartbeatCh:
			onHeartbeat(time.Since(start), tracker.Silence())
		}
	}
}

type promptActivityTracker struct {
	mu           sync.Mutex
	lastActivity time.Time
}

func newPromptActivityTracker(initial time.Time) *promptActivityTracker {
	return &promptActivityTracker{lastActivity: initial}
}
func (t *promptActivityTracker) Mark() {
	t.mu.Lock()
	t.lastActivity = time.Now()
	t.mu.Unlock()
}
func (t *promptActivityTracker) Silence() time.Duration {
	t.mu.Lock()
	last := t.lastActivity
	t.mu.Unlock()
	silence := time.Since(last)
	if silence < 0 {
		return 0
	}
	return silence
}
func (o *Orchestrator) gitStatusActivitySignature(parent context.Context, cwd string) (string, bool) {
	completed, err := RunCommandContextWithEnvAndCallbacks(
		parent,
		[]string{o.config.GitBin, "-C", cwd, "--no-optional-locks", "status", "--porcelain", "--untracked-files=all"},
		"",
		withEnvOverride(os.Environ(), "GIT_OPTIONAL_LOCKS", "0"),
		"",
		false,
		10*time.Second,
		nil,
	)
	if err != nil {
		return "", false
	}
	if completed.ReturnCode != 0 {
		return "", false
	}
	return completed.Stdout, true
}
func pathsActivitySignature(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	parts := make([]string, 0, len(paths))
	for _, path := range paths {
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			continue
		}
		parts = append(parts, trimmed+"="+pathActivitySignature(trimmed))
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}
func pathActivitySignature(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "error:" + sanitizePublicText(err.Error())
	}
	if !st.IsDir() {
		return fmt.Sprintf("file:%d:%d", st.Size(), st.ModTime().UnixNano())
	}
	entries := make([]string, 0, 16)
	walkErr := filepath.WalkDir(path, func(current string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			entries = append(entries, fmt.Sprintf("%s:error:%s", current, sanitizePublicText(walkErr.Error())))
			return nil
		}
		info, err := d.Info()
		if err != nil {
			entries = append(entries, fmt.Sprintf("%s:error:%s", current, sanitizePublicText(err.Error())))
			return nil
		}
		rel := current
		if relValue, relErr := filepath.Rel(path, current); relErr == nil {
			rel = relValue
		}
		entries = append(entries, fmt.Sprintf("%s:%t:%d:%d", rel, d.IsDir(), info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if walkErr != nil {
		return "walk-error:" + sanitizePublicText(walkErr.Error())
	}
	sort.Strings(entries)
	return strings.Join(entries, ";")
}
func stageHeartbeatMessage(base string, start time.Time) string {
	elapsed := time.Since(start).Round(time.Second)
	if elapsed < 0 {
		elapsed = 0
	}
	return fmt.Sprintf("%s (elapsed %s)", base, elapsed)
}
func (o *Orchestrator) runPromptWithHeartbeat(
	cwd, prompt string,
	codexContext *CodexContext,
	resetContextOnRetry bool,
	logPrefix string,
	monitoredPaths []string,
	round int,
	stageName, stageBaseMessage string,
	parentStageName, parentStageBaseMessage string,
	onBeforeRetry func(nextAttempt, maxAttempts int, inactivityErr *promptInactivityError) error,
) (CodexRunResult, error) {
	policy := o.promptWatchdogPolicy()
	result, _, err := o.runPromptWithWatchdog(
		o.commandContext(),
		monitoredPromptRequest{
			label:               stageName,
			cwd:                 cwd,
			prompt:              prompt,
			codexContext:        codexContext,
			resetContextOnRetry: resetContextOnRetry,
			logPrefix:           logPrefix,
			useGitStatus:        true,
			monitoredPaths:      append(append([]string{}, monitoredPaths...), o.codexRunner.rawLogPaths(logPrefix)...),
		},
		monitoredPromptCallbacks{
			onHeartbeat: func(elapsed, silence time.Duration) {
				message := fmt.Sprintf("%s (elapsed %s)", stageBaseMessage, elapsed.Round(time.Second))
				if policy.inactivity > 0 {
					remaining := policy.inactivity - silence
					if remaining < 0 {
						remaining = 0
					}
					message = fmt.Sprintf("%s | inactivity timeout in %s", message, remaining.Round(time.Second))
				}
				o.reporter.StageProgress(stageName, message, optionalRoundPtr(round))
				if parentStageName != "" {
					parentMessage := fmt.Sprintf("%s (elapsed %s)", parentStageBaseMessage, elapsed.Round(time.Second))
					if policy.inactivity > 0 {
						remaining := policy.inactivity - silence
						if remaining < 0 {
							remaining = 0
						}
						parentMessage = fmt.Sprintf("%s | inactivity timeout in %s", parentMessage, remaining.Round(time.Second))
					}
					o.reporter.StageProgress(parentStageName, parentMessage, optionalRoundPtr(round))
				}
			},
			onBeforeRetry: onBeforeRetry,
			onRestart: func(nextAttempt, maxAttempts int, inactivityErr *promptInactivityError) {
				msg := fmt.Sprintf(
					"%s inactive for %s; restarting attempt %d/%d",
					stageName,
					inactivityErr.silence.Round(time.Second),
					nextAttempt,
					maxAttempts,
				)
				o.reporter.StageProgress(stageName, msg, optionalRoundPtr(round))
				if parentStageName != "" {
					o.reporter.StageProgress(parentStageName, msg, optionalRoundPtr(round))
				}
			},
		},
	)
	if err != nil {
		return CodexRunResult{}, err
	}
	return result, nil
}

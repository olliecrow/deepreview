package deepreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type reviewPromptScope struct {
	ModeLabel    string
	ModeNote     string
	ProcessStep1 string
}

func buildReviewPromptScope(sourceBranch, defaultBranch string) reviewPromptScope {
	if strings.TrimSpace(sourceBranch) == strings.TrimSpace(defaultBranch) {
		return reviewPromptScope{
			ModeLabel: "current-state repository audit",
			ModeNote: strings.TrimSpace(`
Self-audit note:
- Source branch and default branch are the same for this run.
- Treat branch-diff inspection as orientation only; do not stop at "no diff" or "already on main".
- Continue with a current-state repository audit of the codebase as it exists now, including likely high-risk integration and verification paths.
`),
			ProcessStep1: "Use source-branch vs default-branch diff only as orientation; if it is empty, continue into a current-state repository audit rather than concluding there is nothing to review.",
		}
	}
	return reviewPromptScope{
		ModeLabel:    "source-branch change review",
		ModeNote:     "",
		ProcessStep1: "Build a concrete change map from source branch vs default branch.",
	}
}
func (o *Orchestrator) runReviewStage(round int, roundDir, candidateHead, defaultBranch string) (_ []string, err error) {
	o.reporter.StageStarted("independent review stage", roundPtr(round), "launching independent reviewers in parallel")
	if err := validateReviewLimits(&o.config); err != nil {
		o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
		return nil, err
	}
	reviewDir := filepath.Join(roundDir, "review")
	if err := mkdirPrivate(reviewDir); err != nil {
		o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
		return nil, err
	}

	templateText, err := o.readPromptFile("review/independent-review.md")
	if err != nil {
		o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
		return nil, err
	}
	policy := o.promptWatchdogPolicy()
	policyMessage := fmt.Sprintf(
		"worker policy: require %d/%d successes; inactivity timeout %s; poll interval %s; max restarts %d",
		o.config.Concurrency,
		o.config.Concurrency,
		policy.inactivity.Round(time.Second),
		policy.pollInterval.Round(time.Second),
		policy.maxRestarts,
	)
	if policy.inactivity <= 0 {
		policyMessage = fmt.Sprintf(
			"worker policy: require %d/%d successes; inactivity restart disabled; poll interval %s; max restarts %d",
			o.config.Concurrency,
			o.config.Concurrency,
			policy.pollInterval.Round(time.Second),
			policy.maxRestarts,
		)
	}
	o.reporter.StageProgress("independent review stage", policyMessage, roundPtr(round))

	parentCtx := o.commandContext()
	stageCtx, cancelStage := context.WithCancel(parentCtx)
	if err := o.ensureManagedOperationalExcludes(candidateHead); err != nil {
		cancelStage()
		o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
		return nil, err
	}

	worktrees := make([]string, 0, o.config.Concurrency)
	reviewPaths := make([]string, 0, o.config.Concurrency)
	workerReviewPaths := make([]string, 0, o.config.Concurrency)
	workerNotesPaths := make([]string, 0, o.config.Concurrency)
	var workers sync.WaitGroup
	defer func() {
		cancelStage()
		workers.Wait()
		waitForCommandsToExit(stageCtx, 5*time.Second)
		err = errors.Join(err, removeWorktrees(o.managedRepoPath, o.config.GitBin, worktrees))
	}()

	for workerID := 1; workerID <= o.config.Concurrency; workerID++ {
		workerDir := filepath.Join(reviewDir, fmt.Sprintf("worker-%02d", workerID))
		worktreePath := filepath.Join(workerDir, "worktree")
		reviewPath := filepath.Join(roundDir, fmt.Sprintf("review-%02d.md", workerID))
		workerReviewPath := filepath.Join(worktreePath, ".deepreview", fmt.Sprintf("review-%02d.md", workerID))
		workerNotesPath := filepath.Join(worktreePath, ".deepreview", fmt.Sprintf("review-%02d.notes.md", workerID))
		if err := mkdirPrivate(workerDir); err != nil {
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		if err := addDetachedWorktreeContext(stageCtx, o.managedRepoPath, o.config.GitBin, worktreePath, candidateHead); err != nil {
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		worktrees = append(worktrees, worktreePath)
		if err := mkdirAllFromRoot(worktreePath, ".deepreview"); err != nil {
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		reviewPaths = append(reviewPaths, reviewPath)
		workerReviewPaths = append(workerReviewPaths, workerReviewPath)
		workerNotesPaths = append(workerNotesPaths, workerNotesPath)
	}

	type reviewWorkerResult struct {
		workerID int
		restarts int
		err      error
	}
	resultsCh := make(chan reviewWorkerResult, o.config.Concurrency)

	for idx := range reviewPaths {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			workerID := i + 1
			worktreePath := worktrees[i]
			workerReviewPath := workerReviewPaths[i]
			workerNotesPath := workerNotesPaths[i]
			scope := buildReviewPromptScope(o.config.SourceBranch, defaultBranch)
			variables := map[string]string{
				"REPO_SLUG":          o.repoIdentity.Slug(),
				"SOURCE_BRANCH":      o.config.SourceBranch,
				"DEFAULT_BRANCH":     defaultBranch,
				"WORKER_ID":          fmt.Sprintf("%d", workerID),
				"CONCURRENCY":        fmt.Sprintf("%d", o.config.Concurrency),
				"WORKTREE_PATH":      filepath.ToSlash(worktreePath),
				"OUTPUT_REVIEW_PATH": filepath.ToSlash(workerReviewPath),
				"WORKER_NOTES_PATH":  filepath.ToSlash(workerNotesPath),
				"REVIEW_MODE_LABEL":  scope.ModeLabel,
				"REVIEW_MODE_NOTE":   scope.ModeNote,
				"REVIEW_PROCESS_1":   scope.ProcessStep1,
			}
			prompt, err := RenderTemplate(templateText, variables)
			if err != nil {
				resultsCh <- reviewWorkerResult{workerID: workerID, err: err}
				return
			}
			logPrefix := filepath.Join(reviewDir, fmt.Sprintf("worker-%02d", workerID), "codex")
			_, restarts, err := o.runPromptWithWatchdog(
				stageCtx,
				monitoredPromptRequest{
					label:        fmt.Sprintf("worker-%02d", workerID),
					cwd:          worktreePath,
					prompt:       prompt,
					codexContext: nil,
					logPrefix:    logPrefix,
					useGitStatus: true,
					monitoredPaths: append(
						[]string{workerReviewPath, workerNotesPath},
						o.codexRunner.rawLogPaths(logPrefix)...,
					),
				},
				monitoredPromptCallbacks{
					onBeforeRetry: func(_ int, _ int, _ *promptInactivityError) error {
						return prepareReviewWorkerRetryContext(
							stageCtx,
							o.managedRepoPath,
							worktreePath,
							o.config.GitBin,
							candidateHead,
							workerReviewPath,
							workerNotesPath,
						)
					},
					onRestart: func(nextAttempt, maxAttempts int, inactivityErr *promptInactivityError) {
						o.reporter.StageProgress(
							"independent review stage",
							fmt.Sprintf(
								"worker-%02d inactive for %s; restarting attempt %d/%d",
								workerID,
								inactivityErr.silence.Round(time.Second),
								nextAttempt,
								maxAttempts,
							),
							roundPtr(round),
						)
					},
				},
			)
			if err == nil {
				reviewRel := filepath.Join(".deepreview", fmt.Sprintf("review-%02d.md", workerID))
				body, readErr := readFileFromRoot(worktreePath, reviewRel)
				if readErr != nil {
					err = NewDeepReviewError("independent review report missing: %s", workerReviewPath)
				} else {
					err = validateReviewReportText(string(body))
				}
			}
			resultsCh <- reviewWorkerResult{workerID: workerID, restarts: restarts, err: err}
		}(idx)
	}

	successCount := 0
	totalRestarts := 0
	heartbeatStart := time.Now()
	heartbeatTicker := time.NewTicker(stageHeartbeatInterval)
	defer heartbeatTicker.Stop()
	for successCount < o.config.Concurrency {
		pendingCount := o.config.Concurrency - successCount
		select {
		case result := <-resultsCh:
			if result.err != nil {
				cancelStage()
				err := WrapDeepReviewError("independent review stage failed: worker-%02d error: %w", result.workerID, result.err)
				o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
				return nil, err
			}
			successCount++
			totalRestarts += result.restarts
			o.reporter.StageProgress(
				"independent review stage",
				fmt.Sprintf(
					"completed reviewer worker-%02d (%d/%d complete, %d total restarts)",
					result.workerID,
					successCount,
					o.config.Concurrency,
					totalRestarts,
				),
				roundPtr(round),
			)
		case <-heartbeatTicker.C:
			if pendingCount > 0 {
				waitingMessage := fmt.Sprintf(
					"waiting on reviewer workers: %d/%d complete, %d pending, %d restarts",
					successCount,
					o.config.Concurrency,
					pendingCount,
					totalRestarts,
				)
				o.reporter.StageProgress("independent review stage", stageHeartbeatMessage(waitingMessage, heartbeatStart), roundPtr(round))
			}
		}
	}

	selectedReviewPaths := make([]string, 0, o.config.Concurrency)
	for workerID := 1; workerID <= o.config.Concurrency; workerID++ {
		idx := workerID - 1
		reviewPath := reviewPaths[idx]
		reviewName := fmt.Sprintf("review-%02d.md", workerID)
		reviewRel := filepath.Join(".deepreview", reviewName)
		if err := copyBoundedArtifact(roundDir, reviewName, worktrees[idx], reviewRel); err != nil {
			err := NewDeepReviewError("independent review output missing: %s", reviewPath)
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		copied, err := readFileFromRoot(roundDir, reviewName)
		if err != nil {
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		if err := validateReviewReportText(string(copied)); err != nil {
			o.reporter.StageFinished("independent review stage", roundPtr(round), false, progressMessage(err))
			return nil, err
		}
		selectedReviewPaths = append(selectedReviewPaths, reviewPath)
	}

	o.reporter.StageFinished(
		"independent review stage",
		roundPtr(round),
		true,
		fmt.Sprintf(
			"generated %d/%d independent review report(s); inactivity restarts: %d",
			len(selectedReviewPaths),
			o.config.Concurrency,
			totalRestarts,
		),
	)
	return selectedReviewPaths, nil
}
func prepareReviewWorkerRetry(repoPath, worktreePath, gitBin, baselineRef, reviewPath, notesPath string) error {
	return prepareReviewWorkerRetryContext(currentRunCommandContext(), repoPath, worktreePath, gitBin, baselineRef, reviewPath, notesPath)
}
func prepareReviewWorkerRetryContext(ctx context.Context, repoPath, worktreePath, gitBin, baselineRef, reviewPath, notesPath string) error {
	if err := recreateDetachedPromptWorktreeContext(ctx, repoPath, worktreePath, gitBin, baselineRef, nil); err != nil {
		return err
	}
	for _, path := range []string{reviewPath, notesPath} {
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			continue
		}
		rel, err := filepath.Rel(worktreePath, trimmed)
		if err != nil {
			return err
		}
		if _, err := artifactParts(rel); err != nil {
			return err
		}
		if dir := filepath.Dir(rel); dir != "." {
			if err := mkdirAllFromRoot(worktreePath, dir); err != nil {
				return err
			}
		}
		if err := removePathFromRoot(worktreePath, rel); err != nil {
			return err
		}
	}
	return nil
}
func (o *Orchestrator) runExecuteStage(
	round int,
	roundDir, candidateBranch, candidateHead, defaultBranch string,
	reviewReports []string,
	maxRounds int,
) (_ RoundStatus, _ string, err error) {
	o.reporter.StageStarted("execute stage", roundPtr(round), "running execute workflow (triage+plan, implement+verify+finalize)")
	executeDir := filepath.Join(roundDir, "execute")
	executeWorktree := filepath.Join(executeDir, "worktree")
	if err := mkdirPrivate(executeDir); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := AddDetachedWorktree(o.managedRepoPath, o.config.GitBin, executeWorktree, candidateHead); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	defer func() {
		err = errors.Join(err, RemoveWorktree(o.managedRepoPath, o.config.GitBin, executeWorktree))
	}()
	if err := o.ensureManagedOperationalExcludes(candidateHead); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}

	roundStatusPath := filepath.Join(roundDir, "round-status.json")
	roundSummaryPath := filepath.Join(roundDir, "round-summary.md")
	roundRecordPath := filepath.Join(roundDir, "round.json")
	executeArtifactsDir := filepath.Join(executeWorktree, ".deepreview", "artifacts")
	roundStatusWorktreePath := filepath.Join(executeArtifactsDir, "round-status.json")
	roundSummaryWorktreePath := filepath.Join(executeArtifactsDir, "round-summary.md")
	roundTriageWorktreePath := filepath.Join(executeArtifactsDir, "round-triage.md")
	roundTriageJSONWorktreePath := filepath.Join(executeArtifactsDir, "round-triage.json")
	roundPlanWorktreePath := filepath.Join(executeArtifactsDir, "round-plan.md")
	roundVerificationWorktreePath := filepath.Join(executeArtifactsDir, "round-verification.md")
	if err := mkdirAllFromRoot(executeWorktree, filepath.Join(".deepreview", "artifacts")); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}

	queue, err := o.readExecuteQueue()
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}

	reviewInputsDir := filepath.Join(executeArtifactsDir, "review-inputs")
	if err := mkdirAllFromRoot(executeWorktree, filepath.Join(".deepreview", "artifacts", "review-inputs")); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	localReviewReports := make([]string, 0, len(reviewReports))
	for idx, src := range reviewReports {
		name := fmt.Sprintf("review-%02d.md", idx+1)
		dstRel := filepath.Join(".deepreview", "artifacts", "review-inputs", name)
		dst := filepath.Join(reviewInputsDir, name)
		content, err := readArtifactFile(src)
		if err != nil {
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		if err := writeFileAtomicFromRoot(executeWorktree, dstRel, content, privateFileMode); err != nil {
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		localReviewReports = append(localReviewReports, filepath.ToSlash(dst))
	}
	reviewReportPathsBullet := ""
	for _, p := range localReviewReports {
		reviewReportPathsBullet += "- " + p + "\n"
	}
	reviewReportPathsBullet = strings.TrimSpace(reviewReportPathsBullet)
	reviewInputManifest, err := buildReviewInputManifest(localReviewReports)
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	variables := map[string]string{
		"REPO_SLUG":               o.repoIdentity.Slug(),
		"SOURCE_BRANCH":           o.config.SourceBranch,
		"DEFAULT_BRANCH":          defaultBranch,
		"ROUND_NUMBER":            fmt.Sprintf("%d", round),
		"MAX_ROUNDS":              fmt.Sprintf("%d", maxRounds),
		"WORKTREE_PATH":           filepath.ToSlash(executeWorktree),
		"REVIEW_REPORT_PATHS":     reviewReportPathsBullet,
		"REVIEW_INPUT_MANIFEST":   reviewInputManifest,
		"ROUND_TRIAGE_PATH":       filepath.ToSlash(roundTriageWorktreePath),
		"ROUND_TRIAGE_JSON_PATH":  filepath.ToSlash(roundTriageJSONWorktreePath),
		"ROUND_PLAN_PATH":         filepath.ToSlash(roundPlanWorktreePath),
		"ROUND_VERIFICATION_PATH": filepath.ToSlash(roundVerificationWorktreePath),
		"ROUND_STATUS_PATH":       filepath.ToSlash(roundStatusWorktreePath),
		"ROUND_SUMMARY_PATH":      filepath.ToSlash(roundSummaryWorktreePath),
	}

	var codexContext *CodexContext
	for idx, templateName := range queue {
		label := executePromptLabel(templateName)
		stageName := "execute / " + label
		o.reporter.StageStarted(stageName, roundPtr(round), fmt.Sprintf("running execute step %d of %d", idx+1, len(queue)))

		templateText, err := o.readPromptFile("execute/" + templateName)
		if err != nil {
			o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		prompt, err := RenderTemplate(templateText, variables)
		if err != nil {
			o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		logPrefix := filepath.Join(executeDir, fmt.Sprintf("prompt-%02d", idx+1))
		preservePaths := executeRetryPreservePathsForPrompt(
			idx,
			reviewInputsDir,
			roundTriageWorktreePath,
			roundTriageJSONWorktreePath,
			roundPlanWorktreePath,
			roundVerificationWorktreePath,
		)
		result, err := o.runPromptWithHeartbeat(
			executeWorktree,
			prompt,
			codexContext,
			true,
			logPrefix,
			[]string{
				roundTriageWorktreePath,
				roundTriageJSONWorktreePath,
				roundPlanWorktreePath,
				roundVerificationWorktreePath,
				roundStatusWorktreePath,
				roundSummaryWorktreePath,
			},
			round,
			stageName,
			fmt.Sprintf("running execute step %d of %d", idx+1, len(queue)),
			"execute stage",
			fmt.Sprintf("running execute workflow (step %d/%d: %s)", idx+1, len(queue), label),
			func(_ int, _ int, _ *promptInactivityError) error {
				return recreateDetachedPromptWorktree(
					o.managedRepoPath,
					executeWorktree,
					o.config.GitBin,
					candidateHead,
					preservePaths,
				)
			},
		)
		if err != nil {
			o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		nextContext := &CodexContext{
			ThreadID:          result.ThreadID,
			MulticodexProfile: strings.TrimSpace(result.MulticodexProfile),
		}
		if result.UsedMulticodex && idx+1 < len(queue) && nextContext.MulticodexProfile == "" {
			err := NewDeepReviewError(
				"multicodex did not report the selected profile for execute step %d; cannot safely resume thread %q. upgrade multicodex to a version that supports selected-profile metadata handoff",
				idx+1,
				result.ThreadID,
			)
			o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
		codexContext = nextContext
		if templateName == "01-triage-plan.md" {
			if err := persistValidatedTriageAndPlan(executeWorktree, roundDir); err != nil {
				o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
				o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
				return RoundStatus{}, "", err
			}
			if err := verifyExecutePromptOneReadOnly(executeWorktree, o.config.GitBin, candidateHead); err != nil {
				o.reporter.StageFinished(stageName, roundPtr(round), false, progressMessage(err))
				o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
				return RoundStatus{}, "", err
			}
		}
		o.reporter.StageFinished(stageName, roundPtr(round), true, "completed")
	}

	if err := copyBoundedArtifact(roundDir, "round-status.json", executeWorktree, filepath.Join(".deepreview", "artifacts", "round-status.json")); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := copyBoundedArtifact(roundDir, "round-summary.md", executeWorktree, filepath.Join(".deepreview", "artifacts", "round-summary.md")); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := requireNonEmptyRoundArtifact(roundDir, "round-summary.md", "round summary"); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := copyBoundedArtifact(roundDir, "round-verification.md", executeWorktree, filepath.Join(".deepreview", "artifacts", "round-verification.md")); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := requireNonEmptyRoundArtifact(roundDir, "round-verification.md", "round verification"); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	// Internal deepreview prompt artifacts must never end up in candidate commits.
	if err := removePathFromRoot(executeWorktree, ".deepreview"); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := CleanupUntrackedOperationalArtifacts(executeWorktree, o.config.GitBin); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}

	changed, err := HasUncommittedChanges(executeWorktree, o.config.GitBin)
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if changed {
		err := NewDeepReviewError("execute worktree has uncommitted changes after prompt completion; prompt 2 must finish with a clean worktree: %s", executeWorktree)
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}

	candidateHeadAfter, err := RevParse(executeWorktree, o.config.GitBin, "HEAD")
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	forward, err := RefContainsCommit(o.managedRepoPath, o.config.GitBin, candidateHead, candidateHeadAfter)
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if !forward {
		err := NewDeepReviewError("execute stage must preserve forward-only history from candidate head %s", candidateHead)
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if err := o.validateNoManagedOperationalArtifactChanges(candidateHead, candidateHeadAfter); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	status, err := readRoundStatus(roundStatusPath)
	if err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	if candidateHeadAfter != candidateHead {
		if err := FastForwardBranch(o.managedRepoPath, o.config.GitBin, candidateBranch, candidateHeadAfter); err != nil {
			o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
			return RoundStatus{}, "", err
		}
	}
	if err := writeRoundRecord(roundRecordPath, RoundRecord{
		Round:   round,
		Status:  status,
		Summary: filepath.Base(roundSummaryPath),
	}); err != nil {
		o.reporter.StageFinished("execute stage", roundPtr(round), false, progressMessage(err))
		return RoundStatus{}, "", err
	}
	o.reporter.StageFinished("execute stage", roundPtr(round), true, fmt.Sprintf("round status recorded (decision=%s)", status.Decision))
	return status, roundSummaryPath, nil
}
func writeRoundRecord(path string, record RoundRecord) error {
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(path, append(payload, '\n'))
}
func readRoundRecord(path string) (RoundRecord, error) {
	body, err := readArtifactFile(path)
	if err != nil {
		return RoundRecord{}, err
	}
	var record RoundRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return RoundRecord{}, WrapDeepReviewError("invalid round record %s: %w", path, err)
	}
	if record.Round < 1 {
		return RoundRecord{}, NewDeepReviewError("invalid round record %s: missing positive round number", path)
	}
	if record.Summary != "round-summary.md" {
		return RoundRecord{}, NewDeepReviewError("invalid round record %s: summary must be round-summary.md", path)
	}
	statusPayload, err := json.Marshal(record.Status)
	if err != nil {
		return RoundRecord{}, WrapDeepReviewError("invalid round record %s: %w", path, err)
	}
	status, err := readRoundStatusFromBytes(statusPayload)
	if err != nil {
		return RoundRecord{}, WrapDeepReviewError("invalid round record %s: %w", path, err)
	}
	record.Status = status
	return record, nil
}
func isInternalArtifactPath(path string) bool {
	normalized := filepath.ToSlash(strings.TrimSpace(path))
	return strings.HasPrefix(normalized, ".deepreview/") || strings.HasPrefix(normalized, ".tmp/deepreview/")
}
func managedOperationalArtifactRoot(path string) (string, bool) {
	normalized := filepath.ToSlash(strings.TrimSpace(path))
	longest := ""
	for _, pattern := range worktreeOperationalExcludePatterns {
		root := strings.TrimSuffix(strings.TrimSpace(pattern), "/")
		if root == "" {
			continue
		}
		if normalized == root || strings.HasPrefix(normalized, root+"/") {
			if len(root) > len(longest) {
				longest = root
			}
		}
	}
	if longest == "" {
		return "", false
	}
	return longest, true
}
func (o *Orchestrator) commitsBetween(baseRef, headRef string) ([]string, error) {
	out, err := Git(o.managedRepoPath, o.config.GitBin, true, "rev-list", "--reverse", "--end-of-options", baseRef+".."+headRef, "--")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}
func (o *Orchestrator) validateNoManagedOperationalArtifactChanges(baseRef, headRef string) error {
	commits, err := o.commitsBetween(baseRef, headRef)
	if err != nil {
		return err
	}
	for _, commit := range commits {
		parent, err := RevParse(o.managedRepoPath, o.config.GitBin, commit+"^1")
		if err != nil {
			return err
		}
		if err := o.validateNoManagedOperationalArtifactChangesInDiff(parent, commit); err != nil {
			return err
		}
	}
	return nil
}
func (o *Orchestrator) validateFilesForBlockedArtifacts(baseRef, headRef, internalErrFmt, operationalErrFmt string) ([]string, error) {
	files, err := ListChangedFiles(o.managedRepoPath, o.config.GitBin, baseRef, headRef)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if isInternalArtifactPath(file) {
			return nil, NewDeepReviewError(internalErrFmt, file)
		}
		root, ok := managedOperationalArtifactRoot(file)
		if !ok {
			continue
		}
		trackedAtBase, err := RefHasTrackedEntries(o.managedRepoPath, o.config.GitBin, baseRef, root)
		if err != nil {
			return nil, err
		}
		if trackedAtBase {
			continue
		}
		return nil, NewDeepReviewError(operationalErrFmt, file)
	}
	return files, nil
}
func (o *Orchestrator) validateNoManagedOperationalArtifactChangesInDiff(baseRef, headRef string) error {
	_, err := o.validateFilesForBlockedArtifacts(
		baseRef,
		headRef,
		"internal deepreview artifacts must not be committed: %s",
		"operational artifacts must not be committed: %s",
	)
	return err
}
func (o *Orchestrator) validateDeliveryFiles(candidateBranch string) ([]string, error) {
	return o.validateDeliveryFilesBetween("origin/"+o.config.SourceBranch, candidateBranch)
}
func (o *Orchestrator) validateDeliveryFilesBetween(baseRef, headRef string) ([]string, error) {
	return o.validateFilesForBlockedArtifacts(
		baseRef,
		headRef,
		"delivery blocked: internal deepreview artifacts detected in branch diff: %s",
		"delivery blocked: operational artifacts detected in branch diff: %s",
	)
}
func (o *Orchestrator) ensureManagedOperationalExcludes(ref string) error {
	o.stateMu.Lock()
	ready := o.operationalExcludesReady
	o.stateMu.Unlock()
	if ready {
		return nil
	}
	if err := ensureWorktreeOperationalExcludesForRef(o.managedRepoPath, o.config.GitBin, ref); err != nil {
		return err
	}
	o.stateMu.Lock()
	o.operationalExcludesReady = true
	o.stateMu.Unlock()
	return nil
}
func recreateDetachedPromptWorktree(repoPath, worktreePath, gitBin, baselineRef string, preservePaths []string) error {
	return recreateDetachedPromptWorktreeContext(currentRunCommandContext(), repoPath, worktreePath, gitBin, baselineRef, preservePaths)
}
func recreateDetachedPromptWorktreeContext(ctx context.Context, repoPath, worktreePath, gitBin, baselineRef string, preservePaths []string) error {
	snapshot, err := snapshotPaths(worktreePath, preservePaths)
	if err != nil {
		return err
	}
	if err := RemoveWorktree(repoPath, gitBin, worktreePath); err != nil {
		return err
	}
	if err := addDetachedWorktreeContext(ctx, repoPath, gitBin, worktreePath, baselineRef); err != nil {
		return err
	}
	return restoreSnapshot(worktreePath, snapshot)
}
func executeRetryPreservePathsForPrompt(promptIdx int, reviewInputsDir, roundTriagePath, roundTriageJSONPath, roundPlanPath, roundVerificationPath string) []string {
	// Preserve only artifacts from earlier successful prompts. Final round
	// status and summary must be rewritten by the successful final prompt attempt.
	paths := []string{reviewInputsDir}
	if promptIdx >= 1 {
		paths = append(paths, roundTriagePath, roundTriageJSONPath, roundPlanPath)
	}
	if promptIdx >= 2 {
		paths = append(paths, roundVerificationPath)
	}
	return paths
}
func executePromptLabel(templateName string) string {
	switch templateName {
	case "01-triage-plan.md":
		return "triage and plan"
	case "02-implement-verify-finalize.md":
		return "implement, verify, finalize"
	default:
		return templateName
	}
}
func buildReviewInputManifest(reportPaths []string) (string, error) {
	chunks := make([]string, 0, len(reportPaths))
	for _, path := range reportPaths {
		b, err := readArtifactFile(path)
		if err != nil {
			return "", err
		}
		chunks = append(chunks, summarizeReviewVerdict(filepath.Base(path), string(b)))
	}
	return strings.TrimSpace(strings.Join(chunks, "\n")), nil
}
func summarizeReviewVerdict(reportName, markdown string) string {
	lines := strings.Split(markdown, "\n")
	summary := []string{fmt.Sprintf("- `%s`", reportName)}
	section := ""
	findingCount := 0
	inFence := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			section = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		if strings.EqualFold(section, "Verdict") && strings.HasPrefix(line, "- ") {
			summary = append(summary, "  "+trimForDisplay(line, 280))
		}
		if strings.EqualFold(section, "Material Findings") && strings.HasPrefix(line, "### ") {
			findingCount++
		}
	}
	summary = append(summary, fmt.Sprintf("  - material findings listed: %d", findingCount))
	return strings.Join(summary, "\n")
}
func readRoundStatus(path string) (RoundStatus, error) {
	b, err := readFileFromRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return RoundStatus{}, err
	}
	return readRoundStatusFromBytes(b)
}
func readRoundStatusFromBytes(b []byte) (RoundStatus, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil || raw == nil {
		return RoundStatus{}, NewDeepReviewError("round status must be a JSON object")
	}

	decisionRaw, ok := raw["decision"]
	if !ok {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: decision field is required")
	}
	if isJSONNull(decisionRaw) {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: decision must be a string")
	}
	var decision string
	if err := json.Unmarshal(decisionRaw, &decision); err != nil {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: decision must be a string")
	}
	if decision != "continue" && decision != "stop" {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: decision must be 'continue' or 'stop'")
	}

	reasonRaw, ok := raw["reason"]
	if !ok {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: reason field is required")
	}
	if isJSONNull(reasonRaw) {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: reason must be a string")
	}
	var reason string
	if err := json.Unmarshal(reasonRaw, &reason); err != nil {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: reason must be a string")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return RoundStatus{}, NewDeepReviewError("round status validation failed: reason must be a non-empty string")
	}

	status := RoundStatus{
		Decision: decision,
		Reason:   reason,
	}

	if confidenceRaw, ok := raw["confidence"]; ok {
		if isJSONNull(confidenceRaw) {
			return RoundStatus{}, NewDeepReviewError("round status validation failed: confidence must be numeric")
		}
		var confidence float64
		if err := json.Unmarshal(confidenceRaw, &confidence); err != nil {
			return RoundStatus{}, NewDeepReviewError("round status validation failed: confidence must be numeric")
		}
		if math.IsNaN(confidence) || math.IsInf(confidence, 0) || confidence < 0.0 || confidence > 1.0 {
			return RoundStatus{}, NewDeepReviewError("round status validation failed: confidence must be between 0.0 and 1.0")
		}
		status.Confidence = &confidence
	}

	if nextFocusRaw, ok := raw["next_focus"]; ok {
		if isJSONNull(nextFocusRaw) {
			return RoundStatus{}, NewDeepReviewError("round status validation failed: next_focus must be a string")
		}
		var nextFocus string
		if err := json.Unmarshal(nextFocusRaw, &nextFocus); err != nil {
			return RoundStatus{}, NewDeepReviewError("round status validation failed: next_focus must be a string")
		}
		status.NextFocus = &nextFocus
	}

	return status, nil
}
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
func markdownBulletList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	lines := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		lines = append(lines, "- `"+sanitizePublicText(trimmed)+"`")
	}
	if len(lines) == 0 {
		return "none"
	}
	return strings.Join(lines, "\n")
}
func localPathBulletList(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	lines := make([]string, 0, len(paths))
	for _, path := range paths {
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			continue
		}
		lines = append(lines, "- `"+filepath.ToSlash(trimmed)+"`")
	}
	if len(lines) == 0 {
		return "none"
	}
	return strings.Join(lines, "\n")
}

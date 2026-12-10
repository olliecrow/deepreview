package deepreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	promptpack "deepreview/prompts"
)

type Orchestrator struct {
	config                   ReviewConfig
	promptsRoot              string
	workspaceRoot            string
	runRoot                  string
	repoIdentity             RepoIdentity
	managedRepoPath          string
	codexRunner              CodexRunner
	reporter                 ProgressReporter
	stateMu                  sync.RWMutex
	pushCount                int
	lastDelivery             *DeliveryResult
	outcome                  terminalOutcome
	summaryDiagnostic        error
	prDelivery               prDeliveryState
	runLockPath              string
	runLockInfo              os.FileInfo
	commitIdentity           CommitIdentity
	reviewedCandidateHead    string
	preparedSourceSHA        string
	preparedDefaultSHA       string
	preparedDefaultBranch    string
	publicationEndpoint      string
	commandCtx               context.Context
	operationalExcludesReady bool
	validatedDelivery        *validatedPublishableDelivery
	inactivityRestarts       atomic.Int64
}

func (o *Orchestrator) RecordInactivityRestart() {
	o.inactivityRestarts.Add(1)
	if reporter, ok := o.reporter.(InactivityRestartAwareProgressReporter); ok {
		reporter.RecordInactivityRestart()
	}
}

func (o *Orchestrator) InactivityRestarts() int {
	return int(o.inactivityRestarts.Load())
}

func (o *Orchestrator) collectRunHealth(mode string) (runHealthReport, error) {
	report, err := collectRunHealth(o.runRoot, o.config.RunID, mode)
	report.InactivityRestarts = o.InactivityRestarts()
	return report, err
}

func NewOrchestrator(config ReviewConfig, reporter ProgressReporter) (*Orchestrator, error) {
	if !validPathSegment(config.RunID) {
		return nil, NewDeepReviewError("run id must be one safe path segment")
	}
	if err := validateReviewLimits(&config); err != nil {
		return nil, err
	}
	workspaceRoot, err := filepath.Abs(config.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	promptsRoot, err := findPromptsRoot()
	if err != nil {
		return nil, err
	}

	repoIdentity, err := resolveRepoIdentity(config, config.Repo)
	if err != nil {
		return nil, err
	}
	if err := validateDeliveryModeRepoIdentity(config.Mode, repoIdentity); err != nil {
		return nil, err
	}

	if reporter == nil {
		reporter = &NullProgressReporter{}
	}

	runRoot := filepath.Join(workspaceRoot, "runs", config.RunID)
	managedRepoPath := filepath.Join(
		append(
			[]string{workspaceRoot, "repos"},
			append(repoIdentity.NamespaceSegments(), "branches", FilesystemSafeKey(config.SourceBranch))...,
		)...,
	)
	return &Orchestrator{
		config:          config,
		promptsRoot:     promptsRoot,
		workspaceRoot:   workspaceRoot,
		runRoot:         runRoot,
		repoIdentity:    repoIdentity,
		managedRepoPath: managedRepoPath,
		codexRunner: CodexRunner{
			CodexBin:      config.CodexBin,
			Timeout:       config.CodexTimeout,
			RetainRawLogs: config.RetainRawLogs,
		},
		reporter: reporter,
	}, nil
}
func (o *Orchestrator) RunRoot() string {
	return o.runRoot
}
func (o *Orchestrator) ensureRunRoot() error {
	if err := mkdirPrivate(filepath.Dir(o.runRoot)); err != nil {
		return err
	}
	return mkdirPrivate(o.runRoot)
}
func (o *Orchestrator) RepoSlug() string {
	return o.repoIdentity.Slug()
}
func (o *Orchestrator) ManagedRepoPath() string {
	return o.managedRepoPath
}
func (o *Orchestrator) LastDelivery() *DeliveryResult {
	if o == nil {
		return nil
	}
	o.stateMu.RLock()
	defer o.stateMu.RUnlock()
	if o.lastDelivery == nil {
		return nil
	}
	copyValue := *o.lastDelivery
	return &copyValue
}
func findPromptsRoot() (string, error) {
	override := strings.TrimSpace(os.Getenv("DEEPREVIEW_PROMPTS_ROOT"))
	if override == "" {
		return "", nil
	}
	prompts := filepath.Clean(override)
	st, err := os.Stat(prompts)
	if err != nil || !st.IsDir() {
		return "", NewDeepReviewError("prompts root not found")
	}
	abs, err := filepath.Abs(prompts)
	if err != nil {
		return "", err
	}
	return abs, nil
}
func (o *Orchestrator) readPromptFile(rel string) (string, error) {
	rel = filepath.ToSlash(rel)
	if o.promptsRoot == "" {
		body, err := promptpack.Files.ReadFile(rel)
		if err != nil {
			return "", NewDeepReviewError("prompt template missing")
		}
		return string(body), nil
	}
	return ReadTemplate(filepath.Join(o.promptsRoot, filepath.FromSlash(rel)))
}
func (o *Orchestrator) readExecuteQueue() ([]string, error) {
	if o.promptsRoot == "" {
		body, err := promptpack.Files.ReadFile("execute/queue.txt")
		if err != nil {
			return nil, NewDeepReviewError("execute queue file not found")
		}
		return parseQueue(string(body), "")
	}
	return ReadQueue(filepath.Join(o.promptsRoot, "execute", "queue.txt"))
}
func (o *Orchestrator) checkPromptTemplates() error {
	queue, err := o.readExecuteQueue()
	if err != nil {
		return err
	}
	for _, templateName := range queue {
		if _, err := o.readPromptFile("execute/" + templateName); err != nil {
			if o.promptsRoot == "" {
				return NewDeepReviewError("execute template file not found")
			}
			return NewDeepReviewError("execute template file not found: %s", filepath.Join(o.promptsRoot, "execute", templateName))
		}
	}
	if _, err := o.readPromptFile("review/independent-review.md"); err != nil {
		return NewDeepReviewError("independent review prompt template missing")
	}
	if _, err := o.readPromptFile("delivery/01-deliver.md"); err != nil {
		if o.promptsRoot == "" {
			return NewDeepReviewError("delivery prompt template missing")
		}
		return NewDeepReviewError("delivery prompt template missing: %s", filepath.Join(o.promptsRoot, "delivery", "01-deliver.md"))
	}
	return nil
}
func (o *Orchestrator) commandContext() context.Context {
	if o != nil && o.commandCtx != nil {
		return o.commandCtx
	}
	return currentRunCommandContext()
}
func (o *Orchestrator) Run() (retErr error) {
	if !o.config.TrustRepo {
		return NewDeepReviewError("%s", repositoryTrustRequiredMessage)
	}
	if err := validateReviewLimits(&o.config); err != nil {
		return err
	}
	if err := o.ensureRunRoot(); err != nil {
		return err
	}
	if o.commandCtx == nil {
		o.commandCtx = currentRunCommandContext()
	}
	if err := o.preflight(); err != nil {
		return err
	}
	if err := o.acquireRunLock(); err != nil {
		return err
	}
	defer o.releaseRunLock()
	if err := mkdirPrivate(filepath.Join(o.runRoot, "logs")); err != nil {
		return err
	}
	if err := o.writeRunConfig(); err != nil {
		return err
	}
	if reporterWithMaxRounds, ok := o.reporter.(MaxRoundsAwareProgressReporter); ok {
		reporterWithMaxRounds.SetMaxRounds(o.config.MaxRounds)
	}
	o.reporter.RunStarted(o.config.RunID, o.repoIdentity.Slug(), o.config.SourceBranch, o.config.Mode, o.runRoot)

	var (
		defaultBranch   string
		candidateBranch string
		roundSummaries  []string
		successMessage  string
	)
	defer func() {
		if isInterruptError(retErr) {
			o.setOutcome(outcomeCanceled)
			o.reporter.RunFinished(false, "run canceled by user")
			return
		}
		if isIncompleteRunError(retErr) {
			if summaryErr := o.ensureTerminalFinalSummary(defaultBranch, candidateBranch, roundSummaries); summaryErr != nil {
				o.noteSummaryDiagnostic(summaryErr)
			}
			o.setOutcome(outcomeIncomplete)
			o.reporter.RunFinished(false, "run ended incomplete: "+progressMessage(retErr))
			return
		}
		if retErr != nil {
			published, publishErr := o.tryPublishIncompleteDraftPR(defaultBranch, candidateBranch, roundSummaries, retErr)
			switch {
			case publishErr != nil:
				retErr = errors.Join(retErr, publishErr)
				if o.LastDelivery() != nil {
					if summaryErr := o.ensureTerminalFinalSummary(defaultBranch, candidateBranch, roundSummaries); summaryErr != nil {
						o.noteSummaryDiagnostic(summaryErr)
					}
				}
				o.setOutcome(outcomeFailed)
				o.reporter.RunFinished(false, retErr.Error())
			case published:
				retErr = newIncompleteRunError(retErr)
				if summaryErr := o.ensureTerminalFinalSummary(defaultBranch, candidateBranch, roundSummaries); summaryErr != nil {
					o.noteSummaryDiagnostic(summaryErr)
				}
				o.setOutcome(outcomeIncomplete)
				o.reporter.RunFinished(false, "run ended incomplete: "+progressMessage(retErr))
			default:
				if o.LastDelivery() != nil {
					if summaryErr := o.ensureTerminalFinalSummary(defaultBranch, candidateBranch, roundSummaries); summaryErr != nil {
						o.noteSummaryDiagnostic(summaryErr)
					}
				}
				o.setOutcome(outcomeFailed)
				o.reporter.RunFinished(false, retErr.Error())
			}
			return
		}
		if summaryErr := o.ensureTerminalFinalSummary(defaultBranch, candidateBranch, roundSummaries); summaryErr != nil {
			if kept := o.noteObservationalSummaryError(summaryErr); kept != nil {
				retErr = kept
				o.setOutcome(outcomeFailed)
				o.reporter.RunFinished(false, retErr.Error())
				return
			}
		}
		if delivery := o.LastDelivery(); delivery != nil && delivery.Skipped {
			o.setOutcome(outcomeNoChange)
		} else {
			o.setOutcome(outcomeComplete)
		}
		if successMessage != "" {
			o.reporter.RunFinished(true, successMessage)
		}
	}()

	prepareStage := "prepare"
	o.reporter.StageStarted(prepareStage, nil, "syncing branch-scoped managed repository copy")
	if err := validatePublicationLocator(o.repoIdentity.CloneSource); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	if err := CloneFresh(o.managedRepoPath, o.repoIdentity.CloneSource, o.config.GitBin); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	identity := o.config.CommitIdentity
	if strings.TrimSpace(identity.Name) == "" || strings.TrimSpace(identity.Email) == "" {
		resolvedIdentity, resolveErr := ResolveCommitIdentity(o.config.GitBin, o.config.Repo)
		if resolveErr != nil {
			o.reporter.StageFinished(prepareStage, nil, false, progressMessage(resolveErr))
			return resolveErr
		}
		identity = resolvedIdentity
	}
	if err := validatePublicCommitIdentity(identity); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	if err := ConfigureManagedGitIdentity(o.managedRepoPath, o.config.GitBin, identity); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	o.commitIdentity = identity
	var err error
	defaultBranch, err = ResolveDefaultBranch(o.managedRepoPath, o.config.GitBin)
	if err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	sourceSHA, err := RequireRemoteBranch(o.managedRepoPath, o.config.GitBin, o.config.SourceBranch)
	if err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	if err := o.ensureManagedOperationalExcludes(sourceSHA); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	defaultSHA, err := RequireRemoteBranch(o.managedRepoPath, o.config.GitBin, defaultBranch)
	if err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	endpoint, err := readGitRemoteURL(o.managedRepoPath, o.config.GitBin, false)
	if err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	if err := validatePublicationLocator(endpoint); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	o.preparedSourceSHA = sourceSHA
	o.preparedDefaultSHA = defaultSHA
	o.preparedDefaultBranch = defaultBranch
	o.publicationEndpoint = endpoint

	candidateBranch = o.candidateBranchName(o.config.SourceBranch, o.config.RunID)
	if err := CreateBranchAtRef(o.managedRepoPath, o.config.GitBin, candidateBranch, sourceSHA); err != nil {
		o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
		return err
	}
	if o.config.Mode == ModeYolo && o.config.SourceBranch == defaultBranch {
		if err := o.verifyYoloDefaultBranchPushAllowed(candidateBranch, defaultBranch); err != nil {
			o.reporter.StageFinished(prepareStage, nil, false, progressMessage(err))
			return err
		}
	}
	o.reporter.StageFinished(
		prepareStage,
		nil,
		true,
		fmt.Sprintf("managed repo ready: default branch `%s`, source head `%s`", defaultBranch, shortSHA(sourceSHA)),
	)

	roundSummaries = make([]string, 0)

	for round := 1; round <= o.config.MaxRounds; round++ {
		roundDir := filepath.Join(o.runRoot, fmt.Sprintf("round-%02d", round))
		if err := mkdirPrivate(roundDir); err != nil {
			return err
		}

		candidateHeadBefore, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
		if err != nil {
			return err
		}

		reviewReports, err := o.runReviewStage(round, roundDir, candidateHeadBefore, defaultBranch)
		if err != nil {
			return err
		}

		status, summaryPath, err := o.runExecuteStage(
			round,
			roundDir,
			candidateBranch,
			candidateHeadBefore,
			defaultBranch,
			reviewReports,
			o.config.MaxRounds,
		)
		if err != nil {
			return err
		}
		roundSummaries = append(roundSummaries, summaryPath)

		candidateHeadAfter, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
		if err != nil {
			return err
		}

		roundChangedFiles, err := ListChangedFiles(o.managedRepoPath, o.config.GitBin, candidateHeadBefore, candidateHeadAfter)
		if err != nil {
			return err
		}
		changed := len(roundChangedFiles) > 0
		control := evaluateRoundLoopControl(status, changed, len(roundChangedFiles))
		if !control.shouldContinue {
			o.reporter.StageProgress("execute stage", control.message, roundPtr(round))
			break
		}
		if round >= o.config.MaxRounds {
			return NewDeepReviewError(
				"round %d/%d requires another review round (decision `%s`, repository changes `%d`); rerun deepreview with a higher --max-rounds",
				round,
				o.config.MaxRounds,
				status.Decision,
				len(roundChangedFiles),
			)
		}
		o.reporter.StageProgress("execute stage", control.message, roundPtr(round))
	}

	if len(roundSummaries) == 0 {
		return NewDeepReviewError("internal run state invalid: no review/execute rounds were completed")
	}
	o.reviewedCandidateHead, err = RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
	if err != nil {
		return err
	}

	deliveryStage := "delivery"
	o.reporter.StageStarted(deliveryStage, nil, "validating delivery inputs and publishing results")
	candidateHead, err := o.reviewedCandidateHeadForPublish(candidateBranch)
	if err != nil {
		o.reporter.StageFinished(deliveryStage, nil, false, progressMessage(err))
		return err
	}
	changedFiles, err := o.validatePublishableDeliveryRef(
		defaultBranch,
		"origin/"+o.config.SourceBranch,
		candidateHead,
		candidateBranch,
		candidateBranch,
	)
	if err != nil {
		o.reporter.StageFinished(deliveryStage, nil, false, progressMessage(err))
		return err
	}
	if len(changedFiles) == 0 {
		delivery := DeliveryResult{
			Mode:       o.config.Mode,
			Skipped:    true,
			SkipReason: "no deliverable repository changes were produced",
		}
		o.setLastDelivery(&delivery)
		if err := o.writeFinalSummary(delivery, roundSummaries); err != nil {
			o.reporter.StageFinished(deliveryStage, nil, false, progressMessage(err))
			return err
		}
		o.reporter.StageFinished(deliveryStage, nil, true, delivery.SkipReason)
		successMessage = "run completed successfully (no deliverable repository changes)"
		return nil
	}
	delivery, err := o.runDeliveryStage(defaultBranch, candidateBranch, roundSummaries, changedFiles)
	if err != nil {
		if isIncompleteRunError(err) && strings.TrimSpace(delivery.Mode) != "" {
			o.setLastDelivery(&delivery)
		}
		if isIncompleteRunError(err) {
			o.reporter.StageFinished(deliveryStage, nil, false, "delivery ended incomplete")
		} else {
			o.reporter.StageFinished(deliveryStage, nil, false, progressMessage(err))
		}
		return err
	}
	if err := o.acceptDeliverySummary(delivery, roundSummaries); err != nil {
		o.reporter.StageFinished(deliveryStage, nil, false, progressMessage(err))
		return err
	}
	stageMessage := fmt.Sprintf("delivery completed in `%s` mode", delivery.Mode)
	if o.SummaryDiagnostic() != nil {
		stageMessage = "delivery published; run summary diagnostic recorded"
	}
	o.reporter.StageFinished(deliveryStage, nil, true, stageMessage)
	successMessage = "run completed successfully"
	return nil
}
func (o *Orchestrator) ensureTerminalFinalSummary(defaultBranch, candidateBranch string, summaries []string) error {
	lastDelivery := o.LastDelivery()
	if lastDelivery == nil {
		return nil
	}
	summaryPath := filepath.Join(o.runRoot, "final-summary.md")
	if _, err := os.Stat(summaryPath); err == nil {
		if runHealthArtifactsExist(o.runRoot) {
			return nil
		}
		health, healthErr := o.collectRunHealth(lastDelivery.Mode)
		if healthErr != nil {
			return healthErr
		}
		return writeRunHealthArtifacts(o.runRoot, health)
	} else if !os.IsNotExist(err) {
		return err
	}
	if len(summaries) == 0 {
		discovered, err := o.discoverCompletedRoundSummaries()
		if err != nil {
			return err
		}
		summaries = discovered
	}
	if len(summaries) == 0 {
		health, healthErr := o.collectRunHealth(lastDelivery.Mode)
		if healthErr == nil {
			_ = writeRunHealthArtifacts(o.runRoot, health)
		}
		return NewDeepReviewError("cannot write final summary: no completed round records are available")
	}
	return o.writeFinalSummary(*lastDelivery, summaries)
}
func (o *Orchestrator) preflight() error {
	for _, tool := range requiredHostTools(o.config) {
		ok, err := which(tool)
		if err != nil {
			return err
		}
		if !ok {
			return NewDeepReviewError("required tool not found in PATH: %s", tool)
		}
	}
	if _, err := o.codexRunner.resolveLauncher(); err != nil {
		return err
	}
	if err := o.checkPromptTemplates(); err != nil {
		return err
	}
	return nil
}
func requiredHostTools(cfg ReviewConfig) []string {
	required := []string{cfg.GitBin}
	if cfg.Mode == ModePR {
		required = append(required, cfg.GhBin)
	}
	return required
}
func which(command string) (bool, error) {
	_, err := exec.LookPath(command)
	if err == nil {
		return true, nil
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return false, nil
	}
	return false, err
}
func (o *Orchestrator) candidateBranchName(sourceBranch, runID string) string {
	return "deepreview/candidate/" + SanitizeSegment(sourceBranch) + "/" + SanitizeSegment(runID)
}
func (o *Orchestrator) verifyYoloDefaultBranchPushAllowed(candidateBranch, defaultBranch string) error {
	if err := o.confirmPreparedPublication(); err != nil {
		return err
	}
	sha, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
	if err != nil {
		return err
	}
	refspec, err := PublicationRefspec(o.config.GitBin, sha, o.config.SourceBranch)
	if err != nil {
		return err
	}
	if err := DryRunPushRefspec(o.managedRepoPath, o.config.GitBin, refspec); err != nil {
		return wrapDeepReviewErrorCause(
			err,
			"yolo preflight failed: cannot push to default branch `%s`; use --mode pr or adjust branch protections/permissions",
			defaultBranch,
		)
	}
	return nil
}

type roundLoopControl struct {
	shouldContinue bool
	message        string
}

func evaluateRoundLoopControl(status RoundStatus, changed bool, changedCount int) roundLoopControl {
	if status.Decision == "continue" {
		message := "codex requested another round; continuing review loop"
		if changed {
			message = fmt.Sprintf(
				"codex requested another round and execute produced %d repository change(s); continuing review loop",
				changedCount,
			)
		}
		return roundLoopControl{
			shouldContinue: true,
			message:        message,
		}
	}

	if changed {
		return roundLoopControl{
			shouldContinue: true,
			message: fmt.Sprintf(
				"execute produced %d repository change(s); running another review round before delivery",
				changedCount,
			),
		}
	}

	return roundLoopControl{
		shouldContinue: false,
		message:        "codex found no further material work and execute made no repository changes; stopping round loop",
	}
}
func (o *Orchestrator) writeFinalSummary(delivery DeliveryResult, summaries []string) error {
	if delivery.Skipped {
		if o.pushCount != 0 {
			return NewDeepReviewError("invalid delivery push count: expected 0 for skipped delivery, got %d", o.pushCount)
		}
	} else if !delivery.Incomplete && strings.TrimSpace(delivery.PushedRefspec) == "" {
		return NewDeepReviewError("invalid delivery state: non-skipped delivery is missing pushed refspec")
	}

	lines := []string{
		"# deepreview final summary",
		"",
		fmt.Sprintf("- run id: `%s`", o.config.RunID),
		"- repo/branch metadata omitted for privacy",
		fmt.Sprintf("- mode: `%s`", delivery.Mode),
		fmt.Sprintf("- rounds: `%d`", len(summaries)),
		fmt.Sprintf("- run artifacts: `%s`", filepath.ToSlash(filepath.Join("runs", o.config.RunID))),
	}
	if delivery.Skipped {
		lines = append(lines,
			"- delivery: `skipped`",
			fmt.Sprintf("- reason: `%s`", delivery.SkipReason),
		)
	} else if delivery.Incomplete {
		status := "incomplete"
		if delivery.Mode == ModePR {
			status = "incomplete-draft"
		}
		lines = append(lines,
			fmt.Sprintf("- delivery: `%s`", status),
			fmt.Sprintf("- reason: `%s`", sanitizePublicText(strings.TrimSpace(delivery.IncompleteReason))),
		)
	}
	if !delivery.Skipped && strings.TrimSpace(delivery.PushedRefspec) != "" {
		lines = append(lines, fmt.Sprintf("- push refspec: `%s`", delivery.PushedRefspec))
	}
	lines = append(lines, "", "## round artifacts")
	for _, path := range summaries {
		rel := path
		if relative, err := filepath.Rel(o.runRoot, path); err == nil {
			rel = filepath.ToSlash(relative)
		}
		lines = append(lines, fmt.Sprintf("- `%s`", rel))
	}
	lines = append(lines, "", "## round decisions")
	for _, path := range summaries {
		statusPath := filepath.Join(filepath.Dir(path), "round-status.json")
		status, err := readRoundStatus(statusPath)
		if err != nil {
			rel := filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(path)), "round-status.json"))
			lines = append(lines, fmt.Sprintf("- `%s`: unable to parse round status (`%v`)", rel, err))
			continue
		}
		confidence := "n/a"
		if status.Confidence != nil {
			confidence = fmt.Sprintf("%.2f", *status.Confidence)
		}
		reason := strings.TrimSpace(strings.ReplaceAll(status.Reason, "\n", " "))
		rel := filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(path)), "round-status.json"))
		lines = append(lines, fmt.Sprintf("- `%s`: decision=`%s`, confidence=`%s`, reason=%s", rel, status.Decision, confidence, sanitizePublicText(reason)))
	}
	health, healthErr := o.collectRunHealth(delivery.Mode)
	if healthErr != nil {
		lines = append(lines, "- health diagnostic: `run health collection was incomplete`")
	}
	lines = append(lines,
		"",
		"## run health",
		fmt.Sprintf("- artifact: `%s`", runHealthMDName),
		fmt.Sprintf("- inactivity restarts: `%d`", health.InactivityRestarts),
		fmt.Sprintf("- stderr logs: `%d` total, `%d` non-empty", health.Artifacts.StderrLogs, health.Stderr.NonEmptyFiles),
		fmt.Sprintf("- stderr signal counts: warnings=`%d`, errors=`%d`, long_lines=`%d`", health.Stderr.WarningLines, health.Stderr.ErrorLines, health.Stderr.LongLines),
		fmt.Sprintf(
			"- canonical artifacts: reviews=`%d`, round-summaries=`%d`, round-records=`%d`",
			health.Artifacts.ReviewReports,
			health.Artifacts.RoundSummaries,
			health.Artifacts.RoundRecords,
		),
	)
	if delivery.PRURL != "" {
		lines = append(lines, "", "## pull request", "- "+delivery.PRURL)
	}
	if delivery.CommitsURL != "" {
		lines = append(lines, "", "## commits", "- "+delivery.CommitsURL)
	}

	finalText := sanitizePublicText(strings.Join(lines, "\n") + "\n")
	if err := assertPublicTextSafe(finalText, "final summary"); err != nil {
		return err
	}
	if err := writeFinalSummaryFile(filepath.Join(o.runRoot, "final-summary.md"), []byte(finalText)); err != nil {
		return err
	}
	if healthErr != nil {
		return nil
	}
	return writeRunHealthArtifacts(o.runRoot, health)
}

var writeFinalSummaryFile = writePrivateFile

type completedRoundRecord struct {
	RecordPath string
	RoundDir   string
	Record     RoundRecord
}

func discoverCompletedRoundRecords(runRoot string) ([]completedRoundRecord, error) {
	if strings.TrimSpace(runRoot) == "" {
		return nil, nil
	}
	recordPaths, err := filepath.Glob(filepath.Join(runRoot, "round-*", "round.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(recordPaths)
	records := make([]completedRoundRecord, 0, len(recordPaths))
	for _, recordPath := range recordPaths {
		record, err := readRoundRecord(recordPath)
		if err != nil {
			continue
		}
		records = append(records, completedRoundRecord{
			RecordPath: recordPath,
			RoundDir:   filepath.Dir(recordPath),
			Record:     record,
		})
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Record.Round != records[j].Record.Round {
			return records[i].Record.Round < records[j].Record.Round
		}
		return records[i].RecordPath < records[j].RecordPath
	})
	return records, nil
}
func (o *Orchestrator) discoverCompletedRoundSummaries() ([]string, error) {
	records, err := discoverCompletedRoundRecords(o.runRoot)
	if err != nil {
		return nil, err
	}
	summaries := make([]string, 0, len(records))
	for _, item := range records {
		summaryPath := filepath.Join(item.RoundDir, item.Record.Summary)
		if _, err := readFileFromRoot(item.RoundDir, item.Record.Summary); err != nil {
			continue
		}
		summaries = append(summaries, summaryPath)
	}
	return summaries, nil
}
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
func progressMessage(err error) string {
	if err == nil {
		return ""
	}

	var commandErr *CommandExecutionError
	if errors.As(err, &commandErr) {
		if commandErr.Canceled {
			return "canceled by user interrupt"
		}
		message := commandErr.Message
		snippet := firstNonEmptyLine(commandErr.Stderr)
		if snippet == "" {
			snippet = firstNonEmptyLine(commandErr.Stdout)
		}
		snippet = strings.TrimSpace(snippet)
		if snippet != "" {
			message += " | " + trimForDisplay(snippet, 180)
		}
		return trimForDisplay(message, 220)
	}

	return trimForDisplay(err.Error(), 220)
}
func firstNonEmptyLine(text string) string {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line != "" {
			return line
		}
	}
	return ""
}
func trimForDisplay(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
func (o *Orchestrator) writeRunConfig() error {
	payload := map[string]any{
		"repo":          sanitizePublicText(o.config.Repo),
		"source_branch": sanitizePublicText(o.config.SourceBranch),
		"concurrency":   o.config.Concurrency,
		"max_rounds":    o.config.MaxRounds,
		"review_inactivity_seconds": func() int {
			if o.config.ReviewInactivitySec > 0 {
				return o.config.ReviewInactivitySec
			}
			if o.config.ReviewInactivity > 0 {
				return int(o.config.ReviewInactivity / time.Second)
			}
			return 0
		}(),
		"review_activity_poll_seconds": func() int {
			if o.config.ReviewActivityPollS > 0 {
				return o.config.ReviewActivityPollS
			}
			if o.config.ReviewActivityPoll > 0 {
				return int(o.config.ReviewActivityPoll / time.Second)
			}
			return 0
		}(),
		"review_max_restarts":   o.config.ReviewMaxRestarts,
		"mode":                  o.config.Mode,
		"trust_repo":            o.config.TrustRepo,
		"retain_raw_logs":       o.config.RetainRawLogs,
		"workspace_root":        sanitizePublicText(o.workspaceRoot),
		"run_id":                o.config.RunID,
		"git_bin":               sanitizePublicText(o.config.GitBin),
		"codex_bin":             sanitizePublicText(o.config.CodexBin),
		"gh_bin":                sanitizePublicText(o.config.GhBin),
		"codex_timeout_seconds": o.config.CodexTimeoutSeconds,
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(o.runRoot, "run-config.json"), append(b, '\n'))
}

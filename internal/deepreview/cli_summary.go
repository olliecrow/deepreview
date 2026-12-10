package deepreview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func reportCanceledRun(orchestrator *Orchestrator, config ReviewConfig, runRoot, gitBin string) {
	ctx := currentRunCommandContext()
	if orchestrator != nil {
		ctx = orchestrator.commandContext()
	}
	cleanupErr := cleanupInterruptedRunArtifactsWithContext(ctx, runRoot, gitBin)
	printFailureArtifactSummaryWithOutcome(os.Stderr, orchestrator, config, outcomeCanceled)
	if cleanupErr != nil {
		fmt.Fprintf(os.Stderr, "deepreview: cleanup incomplete: %s\n", cleanupErr)
		return
	}
	fmt.Fprintln(os.Stderr, "deepreview: run canceled by user; cleanup completed")
}
func cleanupInterruptedRunArtifacts(runRoot, gitBin string) error {
	return cleanupInterruptedRunArtifactsWithContext(currentRunCommandContext(), runRoot, gitBin)
}
func cleanupInterruptedRunArtifactsWithContext(ctx context.Context, runRoot, gitBin string) error {
	if strings.TrimSpace(runRoot) == "" {
		return nil
	}
	if strings.TrimSpace(gitBin) == "" {
		gitBin = "git"
	}
	waitForCommandsToExit(ctx, 15*time.Second)
	info, err := os.Stat(runRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), worktreeCleanupBudget)
	defer cancel()
	var lastErr error
	for {
		var cleanupErr error
		for _, path := range worktreeDirsUnder(runRoot) {
			repoPath, ownedErr := discoverWorktreeRepository(path)
			if ownedErr != nil {
				if _, err := removeEmptyWorktreeDir(runRoot, path); err != nil {
					cleanupErr = errors.Join(cleanupErr, err)
				}
				continue
			}
			if err := removeWorktreeWithContext(cleanupCtx, repoPath, gitBin, path); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		remaining := ownedWorktreeDirsUnder(runRoot)
		if cleanupErr == nil && len(remaining) == 0 {
			return nil
		}
		if cleanupErr != nil {
			lastErr = cleanupErr
		} else {
			lastErr = NewDeepReviewError("worktree cleanup left residual paths: %s", strings.Join(remaining, ", "))
		}
		if !waitForCleanupRetry(cleanupCtx) {
			return lastErr
		}
	}
}
func isManagedWorktreeDir(root, path string) bool {
	base := filepath.Base(path)
	if base == "worktree" {
		return true
	}
	if strings.HasPrefix(base, "push-range-policy-") && filepath.Base(filepath.Dir(path)) == "tmp" {
		if filepath.Clean(filepath.Dir(filepath.Dir(path))) == filepath.Clean(root) {
			return true
		}
	}
	return false
}
func worktreeDirsUnder(root string) []string {
	paths := make([]string, 0)
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == root {
			return nil
		}
		if entry.IsDir() && isManagedWorktreeDir(root, path) {
			paths = append(paths, path)
			return filepath.SkipDir
		}
		return nil
	})
	return paths
}
func ownedWorktreeDirsUnder(root string) []string {
	remaining := make([]string, 0)
	for _, path := range worktreeDirsUnder(root) {
		if _, err := discoverWorktreeRepository(path); err == nil {
			remaining = append(remaining, path)
		}
	}
	return remaining
}
func removeEmptyWorktreeDir(runRoot, path string) (bool, error) {
	if !pathIsWithinDir(runRoot, path) {
		return false, NewDeepReviewError("refusing to clean a worktree outside the run root: %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	if len(entries) != 0 {
		return false, nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	return true, nil
}
func printFailureArtifactSummary(out io.Writer, orchestrator *Orchestrator, config ReviewConfig) {
	printFailureArtifactSummaryWithOutcome(out, orchestrator, config, outcomeFailed)
}
func printFailureArtifactSummaryWithOutcome(out io.Writer, orchestrator *Orchestrator, config ReviewConfig, outcome string) {
	if out == nil {
		return
	}
	outcome = strings.TrimSpace(outcome)
	if outcome == "" {
		outcome = outcomeFailed
	}
	runRoot := ""
	repoSlug := strings.TrimSpace(config.Repo)
	if orchestrator != nil {
		runRoot = orchestrator.RunRoot()
		if candidate := strings.TrimSpace(orchestrator.RepoSlug()); strings.Trim(candidate, "/") != "" {
			repoSlug = candidate
		}
	}
	if strings.TrimSpace(runRoot) == "" {
		runRoot = filepath.Join(config.WorkspaceRoot, "runs", config.RunID)
	}
	logsPath := filepath.Join(runRoot, "logs")
	if strings.Trim(repoSlug, "/") == "" {
		repoSlug = ""
	}
	reviewSnapshot := readCompletionReviewSnapshot(runRoot)

	_, _ = fmt.Fprintln(out, "deepreview failure summary:")
	_, _ = fmt.Fprintf(out, "outcome: %s\n", outcome)
	if strings.TrimSpace(config.RunID) != "" {
		_, _ = fmt.Fprintf(out, "run: `%s`\n", config.RunID)
	}
	if repoSlug != "" {
		_, _ = fmt.Fprintf(out, "repository reviewed: `%s`\n", repoSlug)
	}
	if strings.TrimSpace(config.SourceBranch) != "" {
		_, _ = fmt.Fprintf(out, "source branch reviewed: `%s`\n", config.SourceBranch)
	}
	if reviewSnapshot.CompletedRounds > 0 {
		_, _ = fmt.Fprintf(out, "review rounds completed before exit: %d\n", reviewSnapshot.CompletedRounds)
	}
	if reviewSnapshot.HasFinalStatus {
		_, _ = fmt.Fprintf(out, "latest review decision: %s\n", formatFinalReviewStatus(reviewSnapshot.FinalStatus))
		if reason := formatFinalReviewReason(reviewSnapshot.FinalStatus); reason != "" {
			_, _ = fmt.Fprintf(out, "latest review summary: %s\n", reason)
		}
	}
	var delivery *DeliveryResult
	if orchestrator != nil {
		delivery = orchestrator.LastDelivery()
	}
	state := publicationNotAttempted
	if delivery != nil {
		state = delivery.publicationState()
	}
	switch {
	case delivery == nil || delivery.Skipped || state == publicationNotAttempted:
		_, _ = fmt.Fprintln(out, "run exited before delivery; no push or PR was created.")
	case state == publicationPushed:
		_, _ = fmt.Fprintln(out, "delivery branch was pushed; pull request was not created.")
		if delivery.showCommitsURL() {
			_, _ = fmt.Fprintf(out, "latest delivery commits: %s\n", delivery.CommitsURL)
		}
	default:
		_, _ = fmt.Fprintln(out, "run failed after delivery artifacts were created.")
		if delivery.showPRURL() {
			_, _ = fmt.Fprintf(out, "latest PR: %s\n", delivery.PRURL)
		}
		if delivery.showCommitsURL() {
			_, _ = fmt.Fprintf(out, "latest delivery commits: %s\n", delivery.CommitsURL)
		}
	}
	_, _ = fmt.Fprintln(out, "inspect these paths to review what deepreview produced:")
	_, _ = fmt.Fprintf(out, "run artifacts: %s\n", runRoot)
	_, _ = fmt.Fprintf(out, "run health: %s\n", filepath.Join(runRoot, runHealthMDName))
	_, _ = fmt.Fprintf(out, "logs: %s\n", logsPath)
	_, _ = fmt.Fprintf(out, "reviews: %s\n", filepath.Join(runRoot, "round-*", "review-*.md"))
	_, _ = fmt.Fprintf(out, "round artifacts: %s\n", filepath.Join(runRoot, "round-*", "round-*.md"))
	_, _ = fmt.Fprintf(out, "round records: %s\n", filepath.Join(runRoot, "round-*", "round.json"))
	_, _ = fmt.Fprintf(out, "round status files: %s\n", filepath.Join(runRoot, "round-*", "round-status.json"))
}
func printCompletionSummary(orchestrator *Orchestrator, config ReviewConfig) {
	if orchestrator == nil {
		return
	}
	delivery := orchestrator.LastDelivery()
	runRoot := orchestrator.RunRoot()
	if runRoot == "" {
		runRoot = filepath.Join(config.WorkspaceRoot, "runs", config.RunID)
	}
	repoSlug := strings.TrimSpace(orchestrator.RepoSlug())
	if repoSlug == "" {
		repoSlug = strings.TrimSpace(config.Repo)
	}
	managedRepoPath := strings.TrimSpace(orchestrator.ManagedRepoPath())
	reviewSnapshot := readCompletionReviewSnapshot(runRoot)
	finalSummaryPath := filepath.Join(runRoot, "final-summary.md")
	runHealthPath := filepath.Join(runRoot, runHealthMDName)
	printArtifactPaths := func() {
		_, _ = fmt.Fprintf(os.Stdout, "run artifacts: %s\n", runRoot)
		_, _ = fmt.Fprintf(os.Stdout, "final summary: %s\n", finalSummaryPath)
		_, _ = fmt.Fprintf(os.Stdout, "run health: %s\n", runHealthPath)
		if config.RetainRawLogs {
			_, _ = fmt.Fprintln(os.Stdout, "raw codex logs: retained (delete this run's directory under runs/ when no longer needed)")
		}
	}

	label := "completed"
	outcomeName := outcomeComplete
	if delivery != nil && delivery.Skipped {
		outcomeName = outcomeNoChange
	}
	if delivery != nil && delivery.Incomplete {
		label = "incomplete"
		outcomeName = outcomeIncomplete
	}
	_, _ = fmt.Fprintf(os.Stdout, "deepreview %s: run `%s`\n", label, config.RunID)
	_, _ = fmt.Fprintf(os.Stdout, "outcome: %s\n", outcomeName)
	if repoSlug != "" {
		_, _ = fmt.Fprintf(os.Stdout, "repository reviewed: `%s`\n", repoSlug)
	}
	_, _ = fmt.Fprintf(os.Stdout, "source branch reviewed: `%s`\n", config.SourceBranch)
	if managedRepoPath != "" {
		_, _ = fmt.Fprintf(os.Stdout, "reviewed directory: %s\n", managedRepoPath)
	}
	if isLocalDirectory(config.Repo) {
		_, _ = fmt.Fprintf(os.Stdout, "requested local repo: %s\n", config.Repo)
	}
	_, _ = fmt.Fprintf(os.Stdout, "delivery mode: `%s`\n", config.Mode)
	if reviewSnapshot.CompletedRounds > 0 {
		_, _ = fmt.Fprintf(os.Stdout, "review rounds completed: %d\n", reviewSnapshot.CompletedRounds)
	}
	if reviewSnapshot.HasFinalStatus {
		_, _ = fmt.Fprintf(os.Stdout, "final review status: %s\n", formatFinalReviewStatus(reviewSnapshot.FinalStatus))
		if reason := formatFinalReviewReason(reviewSnapshot.FinalStatus); reason != "" {
			_, _ = fmt.Fprintf(os.Stdout, "final review summary: %s\n", reason)
		}
		if nextFocus := formatFinalReviewNextFocus(reviewSnapshot.FinalStatus); nextFocus != "" {
			_, _ = fmt.Fprintf(os.Stdout, "next review focus: %s\n", nextFocus)
		}
	}
	if delivery == nil {
		printArtifactPaths()
		return
	}

	if delivery.Skipped {
		_, _ = fmt.Fprintf(os.Stdout, "delivery skipped: %s\n", delivery.SkipReason)
		_, _ = fmt.Fprintf(os.Stdout, "no push or PR was created because no deliverable repository changes were found.\n")
		printArtifactPaths()
		return
	}

	if delivery.Incomplete {
		if delivery.showPRURL() {
			_, _ = fmt.Fprintf(os.Stdout, "Draft PR created: %s\n", delivery.PRURL)
		}
		if strings.TrimSpace(delivery.IncompleteReason) != "" {
			_, _ = fmt.Fprintf(os.Stdout, "delivery status: incomplete (%s)\n", delivery.IncompleteReason)
		} else {
			_, _ = fmt.Fprintf(os.Stdout, "delivery status: incomplete\n")
		}
		if delivery.showCommitsURL() {
			_, _ = fmt.Fprintf(os.Stdout, "delivery commits: %s\n", delivery.CommitsURL)
		}
		printArtifactPaths()
		return
	}

	switch delivery.Mode {
	case ModePR:
		if delivery.showPRURL() {
			_, _ = fmt.Fprintf(os.Stdout, "PR created: %s\n", delivery.PRURL)
		}
		if delivery.showCommitsURL() {
			_, _ = fmt.Fprintf(os.Stdout, "delivery commits: %s\n", delivery.CommitsURL)
		}
	case ModeYolo:
		if delivery.showCommitsURL() {
			_, _ = fmt.Fprintf(os.Stdout, "changes pushed: %s\n", delivery.CommitsURL)
		} else {
			_, _ = fmt.Fprintf(os.Stdout, "delivery completed in YOLO mode.\n")
		}
	}
	printArtifactPaths()
}

type completionReviewSnapshot struct {
	CompletedRounds int
	HasFinalStatus  bool
	FinalStatus     RoundStatus
}

func readCompletionReviewSnapshot(runRoot string) completionReviewSnapshot {
	snapshot := completionReviewSnapshot{}
	records, err := discoverCompletedRoundRecords(runRoot)
	if err != nil {
		return snapshot
	}
	for _, item := range records {
		snapshot.CompletedRounds++
		snapshot.FinalStatus = item.Record.Status
		snapshot.HasFinalStatus = true
	}
	return snapshot
}
func formatFinalReviewStatus(status RoundStatus) string {
	if status.Confidence != nil {
		return fmt.Sprintf("decision `%s` (confidence %.2f)", status.Decision, *status.Confidence)
	}
	return fmt.Sprintf("decision `%s`", status.Decision)
}
func formatFinalReviewReason(status RoundStatus) string {
	reason := strings.TrimSpace(strings.ReplaceAll(status.Reason, "\n", " "))
	if reason == "" {
		return ""
	}
	return trimForDisplay(reason, 220)
}
func formatFinalReviewNextFocus(status RoundStatus) string {
	if status.NextFocus == nil {
		return ""
	}
	nextFocus := strings.TrimSpace(strings.ReplaceAll(*status.NextFocus, "\n", " "))
	if nextFocus == "" {
		return ""
	}
	return trimForDisplay(nextFocus, 180)
}

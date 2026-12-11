package deepreview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type validatedPublishableDelivery struct {
	defaultBranch   string
	baseRef         string
	baseSHA         string
	policyRefSHA    string
	candidateHead   string
	candidateBranch string
	publishRef      string
	changedFiles    []string
}
type prDeliveryState struct {
	branch  string
	refspec string
	pushed  bool
	prURL   string
}
type promptDeliveryResult struct {
	Mode             string `json:"mode"`
	DeliveryBranch   string `json:"delivery_branch,omitempty"`
	Incomplete       bool   `json:"incomplete,omitempty"`
	IncompleteReason string `json:"incomplete_reason,omitempty"`
}

const (
	mergeReadyPRPollInterval = 1 * time.Second
	ghCommandTimeout         = 2 * time.Minute
)

var (
	stageHeartbeatInterval = 15 * time.Second
	// mergeReadyPRValidationWindow bounds the whole mergeability wait, including
	// each gh pr view call.
	mergeReadyPRValidationWindow = 30 * time.Second
)

type pullRequestMergeState struct {
	URL              string `json:"url"`
	State            string `json:"state"`
	IsDraft          bool   `json:"isDraft"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
}

const (
	githubPRBodyTargetChars  = 64000
	githubPRTitleTargetChars = 240
)

func trustedPublishRangePolicyRef(defaultBranch, baseRef string) string {
	trimmedDefaultBranch := strings.TrimSpace(defaultBranch)
	if trimmedDefaultBranch != "" {
		return "origin/" + trimmedDefaultBranch
	}
	return strings.TrimSpace(baseRef)
}
func readPromptDeliveryResult(path string, expectedMode string) (promptDeliveryResult, error) {
	body, err := readArtifactFile(path)
	if err != nil {
		return promptDeliveryResult{}, err
	}
	var result promptDeliveryResult
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return promptDeliveryResult{}, WrapDeepReviewError("invalid delivery result %s: %w", path, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return promptDeliveryResult{}, NewDeepReviewError("invalid delivery result %s: unexpected trailing JSON content", path)
	}
	result.Mode = strings.TrimSpace(result.Mode)
	result.DeliveryBranch = strings.TrimSpace(result.DeliveryBranch)
	result.IncompleteReason = strings.TrimSpace(result.IncompleteReason)
	if result.Mode == "" {
		return promptDeliveryResult{}, NewDeepReviewError("invalid delivery result %s: missing mode", path)
	}
	if expectedMode != "" && result.Mode != expectedMode {
		return promptDeliveryResult{}, NewDeepReviewError("invalid delivery result %s: mode %q does not match expected %q", path, result.Mode, expectedMode)
	}
	return result, nil
}
func (o *Orchestrator) resolvePreparedDeliveryRef(candidateBranch string) (string, string, error) {
	switch o.config.Mode {
	case ModePR:
		deliveryBranch := o.deliveryBranchName()
		return candidateBranch, deliveryBranch, nil
	case ModeYolo:
		return candidateBranch, o.config.SourceBranch, nil
	default:
		return "", "", NewDeepReviewError("unsupported delivery mode: %s", o.config.Mode)
	}
}
func (o *Orchestrator) validatePreparedDeliveryRef(candidateHead, candidateBranch, preparedRef string) error {
	trimmedPreparedRef := strings.TrimSpace(preparedRef)
	if trimmedPreparedRef == "" {
		return NewDeepReviewError("delivery publish ref is required")
	}
	if strings.TrimSpace(candidateHead) == "" {
		return NewDeepReviewError("delivery candidate head is required")
	}
	trimmedCandidateBranch := strings.TrimSpace(candidateBranch)
	if trimmedCandidateBranch == "" {
		return NewDeepReviewError("delivery candidate branch is required")
	}
	currentCandidateHead, err := RevParse(o.managedRepoPath, o.config.GitBin, trimmedCandidateBranch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(currentCandidateHead) != strings.TrimSpace(candidateHead) {
		return NewDeepReviewError(
			"delivery candidate branch no longer matches the reviewed candidate tip; rerun deepreview from the intended source tip instead of preparing a different publish ref: %s",
			trimmedCandidateBranch,
		)
	}
	if trimmedPreparedRef != trimmedCandidateBranch {
		return NewDeepReviewError(
			"delivery must publish the reviewed candidate branch directly, not a separate prepared ref: %s",
			trimmedPreparedRef,
		)
	}
	return nil
}
func (o *Orchestrator) addTemporaryPolicyWorktree(ref string) (string, func() error, error) {
	worktreeRoot := filepath.Join(o.runRoot, "tmp")
	if err := mkdirPrivate(worktreeRoot); err != nil {
		return "", nil, err
	}
	worktreePath, err := os.MkdirTemp(worktreeRoot, "push-range-policy-")
	if err != nil {
		return "", nil, err
	}
	if err := os.RemoveAll(worktreePath); err != nil {
		return "", nil, err
	}
	if err := AddDetachedWorktree(o.managedRepoPath, o.config.GitBin, worktreePath, ref); err != nil {
		return "", nil, err
	}
	// Run repo-native push-range policy from a trusted base ref so the candidate
	// branch cannot weaken or remove the policy, while PRE_COMMIT_* still points
	// at the real publish range being evaluated.
	cleanup := func() error {
		return RemoveWorktree(o.managedRepoPath, o.config.GitBin, worktreePath)
	}
	return worktreePath, cleanup, nil
}
func (o *Orchestrator) validatePublishableDeliveryRef(defaultBranch, baseRef, candidateHead, candidateBranch, publishRef string) ([]string, error) {
	if err := o.validatePreparedDeliveryRef(candidateHead, candidateBranch, publishRef); err != nil {
		return nil, err
	}
	policyRef := trustedPublishRangePolicyRef(defaultBranch, baseRef)
	baseSHA, baseSHAErr := RevParse(o.managedRepoPath, o.config.GitBin, baseRef)
	policyRefSHA, policySHAErr := RevParse(o.managedRepoPath, o.config.GitBin, policyRef)
	if baseSHAErr == nil && policySHAErr == nil {
		o.stateMu.RLock()
		cached := o.validatedDelivery
		o.stateMu.RUnlock()
		if cached != nil &&
			cached.defaultBranch == defaultBranch &&
			cached.baseRef == baseRef &&
			cached.baseSHA == baseSHA &&
			cached.policyRefSHA == policyRefSHA &&
			cached.candidateHead == strings.TrimSpace(candidateHead) &&
			cached.candidateBranch == strings.TrimSpace(candidateBranch) &&
			cached.publishRef == strings.TrimSpace(publishRef) {
			return append([]string(nil), cached.changedFiles...), nil
		}
	}
	// Both complete delivery and incomplete fallback must validate the exact ref
	// that will be pushed, not just the current candidate tip.
	changedFiles, err := o.validateDeliveryFilesBetween(baseRef, publishRef)
	if err != nil {
		return nil, err
	}
	if len(changedFiles) == 0 {
		return changedFiles, nil
	}
	if err := o.validateNoManagedOperationalArtifactChanges(baseRef, publishRef); err != nil {
		return nil, err
	}
	if err := o.deliveryPushRangePolicyScanBetween(policyRef, baseRef, publishRef); err != nil {
		return nil, err
	}
	if err := o.deliveryCommitMessageScanBetween(baseRef, publishRef); err != nil {
		return nil, err
	}
	if err := o.deliveryCommitIdentityScanBetween(baseRef, publishRef); err != nil {
		return nil, err
	}
	if err := o.secretHygieneScanBetween(baseRef, publishRef); err != nil {
		return nil, err
	}
	if baseSHAErr == nil && policySHAErr == nil {
		o.stateMu.Lock()
		o.validatedDelivery = &validatedPublishableDelivery{
			defaultBranch:   defaultBranch,
			baseRef:         baseRef,
			baseSHA:         baseSHA,
			policyRefSHA:    policyRefSHA,
			candidateHead:   strings.TrimSpace(candidateHead),
			candidateBranch: strings.TrimSpace(candidateBranch),
			publishRef:      strings.TrimSpace(publishRef),
			changedFiles:    append([]string(nil), changedFiles...),
		}
		o.stateMu.Unlock()
	}
	return changedFiles, nil
}
func (o *Orchestrator) reviewedCandidateHeadForPublish(candidateBranch string) (string, error) {
	if trimmed := strings.TrimSpace(o.reviewedCandidateHead); trimmed != "" {
		return trimmed, nil
	}
	return RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
}
func (o *Orchestrator) validateMergeReadyPR(prURL string) error {
	deadline := time.Now().Add(mergeReadyPRValidationWindow)
	reportedPending := false
	for {
		state, err := o.readPullRequestMergeState(prURL, max(time.Until(deadline), time.Second))
		if err != nil {
			return err
		}
		if strings.TrimSpace(state.URL) == "" {
			return NewDeepReviewError("gh pr view returned empty url for %s", prURL)
		}
		if normalizeMergeReadyStateValue(state.State) != "OPEN" {
			return NewDeepReviewError("pull request is not open: %s", prURL)
		}
		if state.IsDraft {
			return NewDeepReviewError("pull request is still draft: %s", prURL)
		}
		if mergeReadyPRStateIsSuccess(state) {
			return nil
		}
		if mergeReadyPRStateIsPending(state) {
			if time.Now().After(deadline) {
				return NewDeepReviewError(
					"pull request mergeability did not settle within %s (mergeable=%s, mergeStateStatus=%s): %s",
					mergeReadyPRValidationWindow,
					displayMergeReadyStateValue(state.Mergeable),
					displayMergeReadyStateValue(state.MergeStateStatus),
					prURL,
				)
			}
			if !reportedPending {
				o.reporter.StageProgress(
					"delivery",
					fmt.Sprintf(
						"waiting for pull request mergeability to settle (mergeable=%s, mergeStateStatus=%s)",
						displayMergeReadyStateValue(state.Mergeable),
						displayMergeReadyStateValue(state.MergeStateStatus),
					),
					nil,
				)
				reportedPending = true
			}
			wait := time.Until(deadline)
			if wait <= 0 {
				return NewDeepReviewError(
					"pull request mergeability did not settle within %s (mergeable=%s, mergeStateStatus=%s): %s",
					mergeReadyPRValidationWindow,
					displayMergeReadyStateValue(state.Mergeable),
					displayMergeReadyStateValue(state.MergeStateStatus),
					prURL,
				)
			}
			if wait > mergeReadyPRPollInterval {
				wait = mergeReadyPRPollInterval
			}
			timer := time.NewTimer(wait)
			select {
			case <-o.commandContext().Done():
				timer.Stop()
				return o.commandContext().Err()
			case <-timer.C:
			}
			continue
		}
		if normalizeMergeReadyStateValue(state.Mergeable) != "MERGEABLE" {
			return NewDeepReviewError("pull request is not mergeable yet (%s): %s", displayMergeReadyStateValue(state.Mergeable), prURL)
		}
		return NewDeepReviewError("pull request merge state is not clean (%s): %s", displayMergeReadyStateValue(state.MergeStateStatus), prURL)
	}
}
func (o *Orchestrator) readPullRequestMergeState(prURL string, timeout time.Duration) (pullRequestMergeState, error) {
	completed, err := RunCommandContext(
		o.commandContext(),
		[]string{
			o.config.GhBin,
			"pr", "view",
			"--repo", o.repoIdentity.Slug(),
			"--json", "url,state,isDraft,mergeable,mergeStateStatus",
			"--",
			prURL,
		},
		o.managedRepoPath,
		"",
		true,
		timeout,
	)
	if err != nil {
		return pullRequestMergeState{}, err
	}
	var state pullRequestMergeState
	if err := json.Unmarshal([]byte(completed.Stdout), &state); err != nil {
		return pullRequestMergeState{}, WrapDeepReviewError("invalid gh pr view output for %s: %w", prURL, err)
	}
	return state, nil
}
func normalizeMergeReadyStateValue(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}
func displayMergeReadyStateValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "<empty>"
	}
	return trimmed
}
func mergeReadyPRStateIsSuccess(state pullRequestMergeState) bool {
	mergeState := normalizeMergeReadyStateValue(state.MergeStateStatus)
	return normalizeMergeReadyStateValue(state.Mergeable) == "MERGEABLE" && (mergeState == "CLEAN" || mergeState == "HAS_HOOKS")
}
func mergeReadyPRStateIsPending(state pullRequestMergeState) bool {
	if normalizeMergeReadyStateValue(state.Mergeable) == "UNKNOWN" {
		return true
	}
	switch normalizeMergeReadyStateValue(state.MergeStateStatus) {
	case "UNKNOWN", "UNSTABLE":
		return true
	default:
		return false
	}
}
func (o *Orchestrator) renderDeliveryPrompt(defaultBranch, candidateBranch, deliveryWorktree, resultWorktreePath string, summaries, changedFiles []string) (string, error) {
	templateText, err := o.readPromptFile("delivery/01-deliver.md")
	if err != nil {
		return "", err
	}
	variables := map[string]string{
		"REPO_SLUG":           o.repoIdentity.Slug(),
		"SOURCE_BRANCH":       o.config.SourceBranch,
		"DEFAULT_BRANCH":      defaultBranch,
		"CANDIDATE_BRANCH":    candidateBranch,
		"DELIVERY_BRANCH":     o.deliveryBranchName(),
		"MODE":                o.config.Mode,
		"RUN_ID":              o.config.RunID,
		"WORKTREE_PATH":       filepath.ToSlash(deliveryWorktree),
		"RUN_ROOT":            filepath.ToSlash(o.runRoot),
		"ROUND_SUMMARY_PATHS": localPathBulletList(summaries),
		"CHANGED_FILES":       markdownBulletList(changedFiles),
		"OUTPUT_RESULT_PATH":  filepath.ToSlash(resultWorktreePath),
	}
	return RenderTemplate(templateText, variables)
}
func (o *Orchestrator) runDeliveryStage(defaultBranch, candidateBranch string, summaries, changedFiles []string) (_ DeliveryResult, err error) {
	candidateHead, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	o.reviewedCandidateHead = candidateHead
	deliveryDir := filepath.Join(o.runRoot, "delivery")
	deliveryWorktree := filepath.Join(deliveryDir, "worktree")
	if err := mkdirPrivate(deliveryDir); err != nil {
		return DeliveryResult{}, err
	}
	if err := AddDetachedWorktree(o.managedRepoPath, o.config.GitBin, deliveryWorktree, candidateHead); err != nil {
		return DeliveryResult{}, err
	}
	defer func() {
		err = errors.Join(err, RemoveWorktree(o.managedRepoPath, o.config.GitBin, deliveryWorktree))
	}()
	if err := o.ensureManagedOperationalExcludes(candidateHead); err != nil {
		return DeliveryResult{}, err
	}

	deliveryArtifactsDir := filepath.Join(deliveryWorktree, ".deepreview", "artifacts")
	if err := mkdirAllFromRoot(deliveryWorktree, filepath.Join(".deepreview", "artifacts")); err != nil {
		return DeliveryResult{}, err
	}
	resultWorktreePath := filepath.Join(deliveryArtifactsDir, "delivery-result.json")
	resultPath := filepath.Join(deliveryDir, "delivery-result.json")

	prompt, err := o.renderDeliveryPrompt(defaultBranch, candidateBranch, deliveryWorktree, resultWorktreePath, summaries, changedFiles)
	if err != nil {
		return DeliveryResult{}, err
	}

	logPrefix := filepath.Join(deliveryDir, "deliver")
	_, err = o.runPromptWithHeartbeat(
		deliveryWorktree,
		prompt,
		nil,
		true,
		logPrefix,
		[]string{resultWorktreePath},
		0,
		"delivery / merge-ready publish",
		"running codex delivery workflow",
		"delivery",
		"getting branch and PR into merge-ready state",
		func(_ int, _ int, _ *promptInactivityError) error {
			return recreateDetachedPromptWorktree(
				o.managedRepoPath,
				deliveryWorktree,
				o.config.GitBin,
				candidateHead,
				nil,
			)
		},
	)
	if err != nil {
		return DeliveryResult{}, err
	}

	if err := copyBoundedArtifact(deliveryDir, "delivery-result.json", deliveryWorktree, filepath.Join(".deepreview", "artifacts", "delivery-result.json")); err != nil {
		return DeliveryResult{}, err
	}
	result, err := readPromptDeliveryResult(resultPath, o.config.Mode)
	if err != nil {
		return DeliveryResult{}, err
	}
	if strings.TrimSpace(result.DeliveryBranch) != "" {
		return DeliveryResult{}, NewDeepReviewError(
			"delivery prompt must not select a separate publish ref; resolve the blocker before a new run instead: %s",
			result.DeliveryBranch,
		)
	}

	if err := removePathFromRoot(deliveryWorktree, ".deepreview"); err != nil {
		return DeliveryResult{}, err
	}
	if err := CleanupUntrackedOperationalArtifacts(deliveryWorktree, o.config.GitBin); err != nil {
		return DeliveryResult{}, err
	}
	changed, err := HasUncommittedChanges(deliveryWorktree, o.config.GitBin)
	if err != nil {
		return DeliveryResult{}, err
	}
	if changed {
		return DeliveryResult{}, NewDeepReviewError("delivery worktree has uncommitted changes after prompt completion: %s", deliveryWorktree)
	}
	deliveryHeadAfterPrompt, err := RevParse(deliveryWorktree, o.config.GitBin, "HEAD")
	if err != nil {
		return DeliveryResult{}, err
	}
	candidateHeadAfterPrompt, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	if deliveryHeadAfterPrompt != candidateHead || candidateHeadAfterPrompt != candidateHead {
		return DeliveryResult{}, NewDeepReviewError(
			"delivery prompt must not mutate tracked content or history; resolve the blocker before a new run instead",
		)
	}

	baseRef := "origin/" + o.config.SourceBranch
	publishRef, commitsBranch, err := o.resolvePreparedDeliveryRef(candidateBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	// Delivery is read-only for tracked repository content, so deepreview
	// should still validate the exact candidate ref that will be published.
	deliveryChangedFiles, err := o.validatePublishableDeliveryRef(defaultBranch, baseRef, candidateHead, candidateBranch, publishRef)
	if err != nil {
		return DeliveryResult{}, err
	}
	if len(deliveryChangedFiles) == 0 {
		return DeliveryResult{}, NewDeepReviewError(
			"internal delivery state invalid: read-only delivery stage cannot remove deliverable repository changes",
		)
	}
	if o.config.Mode == ModePR {
		delivery, err := o.deliverPR(defaultBranch, publishRef, summaries, deliveryChangedFiles, prDeliveryOptions{
			draft:            result.Incomplete,
			incomplete:       result.Incomplete,
			incompleteReason: result.IncompleteReason,
		})
		if err != nil {
			return DeliveryResult{}, err
		}
		if result.Incomplete {
			reason := strings.TrimSpace(delivery.IncompleteReason)
			if reason == "" {
				reason = strings.TrimSpace(result.IncompleteReason)
			}
			if reason == "" {
				reason = "delivery preparation is incomplete"
			}
			delivery.Incomplete = true
			delivery.IncompleteReason = reason
			o.setLastDelivery(&delivery)
			return delivery, newIncompleteRunError(NewDeepReviewError("%s", reason))
		}
		if err := o.validateMergeReadyPR(delivery.PRURL); err != nil {
			return delivery, err
		}
		return delivery, nil
	}
	if result.Incomplete {
		reason := strings.TrimSpace(result.IncompleteReason)
		if reason == "" {
			reason = "delivery preparation is incomplete"
		}
		delivery := DeliveryResult{
			Mode:             result.Mode,
			Incomplete:       true,
			IncompleteReason: reason,
			Publication:      publicationNotAttempted,
		}
		o.setLastDelivery(&delivery)
		return delivery, newIncompleteRunError(NewDeepReviewError("%s", reason))
	}

	reviewedHead, err := o.reviewedCandidateHeadForPublish(candidateBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	pushRefspec, err := PublicationRefspec(o.config.GitBin, reviewedHead, commitsBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	commitsURL := ""
	if o.repoIdentity.normalizedSourceType() == RepoSourceGitHub {
		commitsURL = fmt.Sprintf("https://github.com/%s/commits/%s", o.repoIdentity.Slug(), escapeBranchForURL(commitsBranch))
	}
	if _, err := o.pushReviewedCommit(candidateBranch, commitsBranch); err != nil {
		return DeliveryResult{}, err
	}
	o.pushCount++
	delivery := DeliveryResult{
		Mode:          result.Mode,
		PushedRefspec: pushRefspec,
		CommitsURL:    commitsURL,
		Publication:   publicationPushed,
	}
	o.setLastDelivery(&delivery)
	return delivery, nil
}

type prDeliveryOptions struct {
	draft            bool
	incomplete       bool
	incompleteReason string
}

func (o *Orchestrator) deliverPR(defaultBranch, candidateBranch string, summaries, changedFiles []string, opts prDeliveryOptions) (DeliveryResult, error) {
	deliveryBranch, refspec, reusedPush, err := o.ensurePRDeliveryBranchPushed(candidateBranch)
	if err != nil {
		return DeliveryResult{}, err
	}
	if reusedPush {
		o.reporter.StageProgress("delivery", "creating pull request from existing delivery branch", nil)
	}
	partialDelivery := DeliveryResult{
		Mode:             ModePR,
		PushedRefspec:    refspec,
		CommitsURL:       fmt.Sprintf("https://github.com/%s/commits/%s", o.repoIdentity.Slug(), escapeBranchForURL(deliveryBranch)),
		Incomplete:       opts.incomplete,
		IncompleteReason: strings.TrimSpace(opts.incompleteReason),
		Publication:      publicationPushed,
	}
	o.setLastDelivery(&partialDelivery)

	prTitle := basePRTitleFromChanges(changedFiles)
	if opts.incomplete {
		prTitle = ensureIncompletePRTitlePrefix(prTitle)
	}
	if err := assertPublicTextSafe(prTitle, "pr title"); err != nil {
		return DeliveryResult{}, err
	}
	prBody := o.buildPRBody(summaries, changedFiles, opts)
	prBody = o.capPRBodyForGitHub(prBody, summaries, changedFiles, opts)
	if err := assertPublicTextSafe(prBody, "pr body"); err != nil {
		return DeliveryResult{}, err
	}
	prTitlePath := filepath.Join(o.runRoot, "pr-title.txt")
	prBodyPath := filepath.Join(o.runRoot, "pr-body.md")
	if err := writePrivateFile(prTitlePath, []byte(prTitle+"\n")); err != nil {
		return DeliveryResult{}, err
	}
	if err := writePrivateFile(prBodyPath, []byte(prBody)); err != nil {
		return DeliveryResult{}, err
	}

	createArgs := []string{
		o.config.GhBin,
		"pr", "create",
		"--repo", o.repoIdentity.Slug(),
		"--base", o.config.SourceBranch,
		"--head", deliveryBranch,
		"--title", prTitle,
		"--body-file", prBodyPath,
	}
	if opts.draft {
		createArgs = append(createArgs, "--draft")
	}
	completed, err := RunCommand(
		createArgs,
		o.managedRepoPath,
		"",
		true,
		ghCommandTimeout,
	)
	if err != nil {
		return DeliveryResult{}, err
	}
	prURL := ""
	trimmed := strings.TrimSpace(completed.Stdout)
	if trimmed != "" {
		lines := strings.Split(trimmed, "\n")
		prURL = strings.TrimSpace(lines[len(lines)-1])
	}
	if prURL == "" {
		return DeliveryResult{}, NewDeepReviewError("gh pr create did not return a pull request URL")
	}
	o.prDelivery.prURL = prURL
	delivery := DeliveryResult{
		Mode:             ModePR,
		PushedRefspec:    refspec,
		PRURL:            prURL,
		CommitsURL:       partialDelivery.CommitsURL,
		Incomplete:       opts.incomplete,
		IncompleteReason: strings.TrimSpace(opts.incompleteReason),
		Publication:      publicationPRCreated,
	}
	o.setLastDelivery(&delivery)
	return delivery, nil
}
func (o *Orchestrator) deliveryBranchName() string {
	return "deepreview/" + SanitizeSegment(o.config.SourceBranch) + "/" + SanitizeSegment(o.config.RunID)
}
func (o *Orchestrator) pushReviewedCommit(candidateBranch, destinationBranch string) (string, error) {
	if err := o.confirmPreparedPublication(); err != nil {
		return "", err
	}
	reviewed, err := o.reviewedCandidateHeadForPublish(candidateBranch)
	if err != nil {
		return "", err
	}
	current, err := RevParse(o.managedRepoPath, o.config.GitBin, candidateBranch)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(current) != strings.TrimSpace(reviewed) {
		return "", NewDeepReviewError("delivery candidate branch no longer matches the reviewed candidate tip; rerun deepreview from the intended source tip instead of publishing a moved ref")
	}
	return PushVerifiedRef(o.managedRepoPath, o.config.GitBin, reviewed, destinationBranch)
}
func (o *Orchestrator) ensurePRDeliveryBranchPushed(candidateBranch string) (string, string, bool, error) {
	if o.prDelivery.pushed {
		return o.prDelivery.branch, o.prDelivery.refspec, true, nil
	}
	deliveryBranch := o.deliveryBranchName()
	reviewedHead, err := o.reviewedCandidateHeadForPublish(candidateBranch)
	if err != nil {
		return "", "", false, err
	}
	refspec, err := PublicationRefspec(o.config.GitBin, reviewedHead, deliveryBranch)
	if err != nil {
		return "", "", false, err
	}
	o.reporter.StageProgress("delivery", "pushing delivery branch and creating pull request", nil)
	if _, err := o.pushReviewedCommit(candidateBranch, deliveryBranch); err != nil {
		return "", "", false, err
	}
	o.pushCount++
	o.prDelivery.branch = deliveryBranch
	o.prDelivery.refspec = refspec
	o.prDelivery.pushed = true
	return deliveryBranch, refspec, false, nil
}
func (o *Orchestrator) tryPublishIncompleteDraftPR(defaultBranch, candidateBranch string, summaries []string, cause error) (bool, error) {
	if o.config.Mode != ModePR || strings.TrimSpace(candidateBranch) == "" || strings.TrimSpace(o.prDelivery.prURL) != "" {
		return false, nil
	}
	if len(summaries) == 0 {
		discovered, err := o.discoverCompletedRoundSummaries()
		if err != nil {
			return false, err
		}
		summaries = discovered
	}

	o.reporter.StageStarted("delivery", nil, "publishing incomplete draft PR to preserve work")
	baseRef := "origin/" + o.config.SourceBranch
	candidateHead, err := o.reviewedCandidateHeadForPublish(candidateBranch)
	if err != nil {
		o.reporter.StageFinished("delivery", nil, false, "incomplete draft PR unavailable: "+progressMessage(err))
		return false, err
	}
	changedFiles, err := o.validatePublishableDeliveryRef(defaultBranch, baseRef, candidateHead, candidateBranch, candidateBranch)
	if err != nil {
		o.reporter.StageFinished("delivery", nil, false, "incomplete draft PR unavailable: "+progressMessage(err))
		return false, err
	}
	if len(changedFiles) == 0 {
		o.reporter.StageFinished("delivery", nil, false, "incomplete draft PR not needed: no deliverable repository changes")
		return false, nil
	}

	reason := trimForDisplay(strings.TrimSpace(strings.ReplaceAll(cause.Error(), "\n", " ")), 500)
	delivery, err := o.deliverPR(defaultBranch, candidateBranch, summaries, changedFiles, prDeliveryOptions{
		draft:            true,
		incomplete:       true,
		incompleteReason: reason,
	})
	if err != nil {
		o.reporter.StageFinished("delivery", nil, false, "incomplete draft PR delivery failed: "+progressMessage(err))
		return false, err
	}
	o.setLastDelivery(&delivery)
	if err := o.writeFinalSummary(delivery, summaries); err != nil {
		o.noteSummaryDiagnostic(err)
	}
	o.reporter.StageFinished("delivery", nil, true, "incomplete draft PR created to preserve work")
	return true, nil
}
func (o *Orchestrator) capPRBodyForGitHub(body string, summaries, changedFiles []string, opts prDeliveryOptions) string {
	if withinPRBodyTarget(body) {
		return body
	}
	compact := o.buildCompactPRBody(summaries, changedFiles, opts)
	if withinPRBodyTarget(compact) {
		return compact
	}
	return trimForDisplay(compact, githubPRBodyTargetChars)
}
func withinPRBodyTarget(body string) bool {
	return utf8.RuneCountInString(body) <= githubPRBodyTargetChars
}
func (o *Orchestrator) buildCompactPRBody(summaries, changedFiles []string, opts prDeliveryOptions) string {
	areaSummary := summarizeChangedAreas(changedFiles, 6)
	filePreview, omitted := summarizeChangedFilePreview(changedFiles, 12)

	lines := []string{
		"## summary",
		"- deepreview generated this compact body to stay within GitHub PR body limits.",
		fmt.Sprintf("- run id: `%s`", o.config.RunID),
		fmt.Sprintf("- rounds executed: `%d`", len(summaries)),
	}
	if opts.incomplete {
		lines = append(lines,
			"- status: `[INCOMPLETE]` draft PR created because the run made repository changes but did not finish cleanly.",
			fmt.Sprintf("- blocking reason: %s", sanitizePublicText(trimForDisplay(strings.TrimSpace(opts.incompleteReason), 240))),
		)
	}
	lines = append(lines, "", "## what changed and why")
	lines = append(lines,
		fmt.Sprintf("- changed files: `%d`", len(changedFiles)),
		fmt.Sprintf("- main change areas: %s", sanitizePublicText(areaSummary)),
	)
	previewLine := "- key changed files: " + sanitizePublicText(filePreview)
	if omitted > 0 {
		previewLine += fmt.Sprintf(" (+%d more)", omitted)
	}
	lines = append(lines, previewLine)

	lines = append(lines, "", "## round outcomes")
	lines = append(lines, roundDecisionLines(summaries)...)

	lines = append(lines,
		"",
		"## verification",
		"- deepreview ran execute-stage verification before delivery.",
	)

	lines = append(lines,
		"",
		"## risks and follow-ups",
		"- deepreview performs a separate post-create mergeability check before reporting successful delivery.",
	)

	lines = append(lines,
		"",
		"## final status",
		"- published by deepreview; check the terminal run summary for final delivery status.",
	)

	return sanitizePublicText(strings.Join(lines, "\n") + "\n")
}
func (o *Orchestrator) buildIncompletePRBody(summaries, changedFiles []string, blockingReason string) string {
	areaSummary := summarizeChangedAreas(changedFiles, 6)
	filePreview, omitted := summarizeChangedFilePreview(changedFiles, 12)

	lines := []string{
		"## summary",
		"- `[INCOMPLETE]` draft PR created to preserve deepreview work that made real repository changes.",
		fmt.Sprintf("- run id: `%s`", o.config.RunID),
		fmt.Sprintf("- rounds completed: `%d`", len(summaries)),
		"",
		"## what changed and why",
		fmt.Sprintf("- changed files: `%d`", len(changedFiles)),
		fmt.Sprintf("- main change areas: %s", sanitizePublicText(areaSummary)),
	}
	previewLine := "- key changed files: " + sanitizePublicText(filePreview)
	if omitted > 0 {
		previewLine += fmt.Sprintf(" (+%d more)", omitted)
	}
	lines = append(lines, previewLine)
	lines = append(lines,
		"",
		"## incomplete status",
		"- do not merge this PR as-is; deepreview ended before full completion.",
		fmt.Sprintf("- blocking reason: %s", sanitizePublicText(trimForDisplay(strings.TrimSpace(blockingReason), 500))),
	)
	if latestRound, latestStatus, ok := latestRoundStatus(summaries); ok {
		lines = append(lines,
			fmt.Sprintf("- latest round: `%s`", latestRound),
			fmt.Sprintf("- latest decision: `%s`", latestStatus.Decision),
			fmt.Sprintf("- latest reason: %s", sanitizePublicText(trimForDisplay(strings.TrimSpace(strings.ReplaceAll(latestStatus.Reason, "\n", " ")), 320))),
		)
		if latestStatus.NextFocus != nil && strings.TrimSpace(*latestStatus.NextFocus) != "" {
			lines = append(lines, fmt.Sprintf("- next focus: %s", sanitizePublicText(trimForDisplay(strings.TrimSpace(*latestStatus.NextFocus), 280))))
		}
	}
	lines = append(lines, "", "## round outcomes")
	lines = append(lines, roundDecisionLines(summaries)...)
	lines = append(lines,
		"",
		"## verification",
		"- Verification evidence was captured during the completed rounds and is reflected in the associated round summaries and verification artifacts.",
		"",
		"## risks and follow-ups",
		"- Remaining blocking work is still required before this branch is ready for normal delivery.",
		"",
		"## final status",
		"- deepreview preserved the current candidate branch as a draft PR because the run ended incomplete after tangible repository changes.",
	)

	return sanitizePublicText(strings.Join(lines, "\n") + "\n")
}
func (o *Orchestrator) buildPRBody(summaries, changedFiles []string, opts prDeliveryOptions) string {
	if opts.incomplete {
		return o.buildIncompletePRBody(summaries, changedFiles, opts.incompleteReason)
	}
	return o.buildCompactPRBody(summaries, changedFiles, opts)
}

type changedAreaCount struct {
	area  string
	count int
}

func countChangedAreas(changedFiles []string) ([]changedAreaCount, int) {
	counts := map[string]int{}
	seenFiles := map[string]struct{}{}
	for _, raw := range changedFiles {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		if _, seen := seenFiles[path]; seen {
			continue
		}
		seenFiles[path] = struct{}{}
		area := "repo root"
		if idx := strings.Index(path, "/"); idx > 0 {
			area = path[:idx]
		}
		counts[area]++
	}
	areas := make([]changedAreaCount, 0, len(counts))
	for area, count := range counts {
		areas = append(areas, changedAreaCount{area: area, count: count})
	}
	sort.Slice(areas, func(i, j int) bool {
		if areas[i].count == areas[j].count {
			return areas[i].area < areas[j].area
		}
		return areas[i].count > areas[j].count
	})
	return areas, len(seenFiles)
}
func basePRTitleFromChanges(changedFiles []string) string {
	areas, totalFiles := countChangedAreas(changedFiles)
	if len(areas) == 0 {
		return "deepreview: review updates"
	}
	top := sanitizePublicText(strings.TrimSpace(areas[0].area))
	switch top {
	case "", "repo root":
		return fmt.Sprintf("deepreview: review updates (%d files)", totalFiles)
	default:
		return fmt.Sprintf("deepreview: %s updates (%d files)", top, totalFiles)
	}
}
func normalizePRTitle(rawTitle, fallback string) string {
	title := strings.TrimSpace(strings.ReplaceAll(rawTitle, "\n", " "))
	title = strings.Join(strings.Fields(title), " ")
	title = sanitizePublicText(title)
	if title == "" {
		title = strings.TrimSpace(sanitizePublicText(fallback))
	}
	title = ensurePRTitlePrefix(title)
	return trimForDisplay(title, githubPRTitleTargetChars)
}
func ensureIncompletePRTitlePrefix(title string) string {
	normalized := normalizePRTitle(title, "deepreview: review updates")
	if strings.HasPrefix(normalized, "[INCOMPLETE] ") {
		return normalized
	}
	return trimForDisplay("[INCOMPLETE] "+normalized, githubPRTitleTargetChars)
}
func ensurePRTitlePrefix(title string) string {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return "deepreview: review updates"
	}
	for {
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "deepreview:"):
			return trimmed
		case strings.HasPrefix(lower, "deepreview "):
			trimmed = strings.TrimSpace(trimmed[len("deepreview "):])
		case strings.HasPrefix(lower, "deepreview-"):
			trimmed = strings.TrimSpace(trimmed[len("deepreview-"):])
		default:
			goto done
		}
	}
done:
	trimmed = strings.TrimLeft(trimmed, " :-")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return "deepreview: review updates"
	}
	return "deepreview: " + trimmed
}
func roundDecisionLines(summaries []string) []string {
	if len(summaries) == 0 {
		return []string{"- no round artifacts available"}
	}
	lines := make([]string, 0, len(summaries))
	for _, path := range summaries {
		roundLabel := filepath.Base(filepath.Dir(path))
		statusPath := filepath.Join(filepath.Dir(path), "round-status.json")
		status, err := readRoundStatus(statusPath)
		if err != nil {
			lines = append(lines, fmt.Sprintf("- %s: status unavailable", roundLabel))
			continue
		}
		reason := trimForDisplay(strings.TrimSpace(strings.ReplaceAll(status.Reason, "\n", " ")), 220)
		lines = append(lines, fmt.Sprintf("- %s: decision=`%s`, reason=%s", roundLabel, status.Decision, sanitizePublicText(reason)))
	}
	return lines
}
func latestRoundStatus(summaries []string) (string, RoundStatus, bool) {
	if len(summaries) == 0 {
		return "", RoundStatus{}, false
	}
	summaryPath := summaries[len(summaries)-1]
	statusPath := filepath.Join(filepath.Dir(summaryPath), "round-status.json")
	status, err := readRoundStatus(statusPath)
	if err != nil {
		return "", RoundStatus{}, false
	}
	return filepath.Base(filepath.Dir(summaryPath)), status, true
}
func summarizeChangedAreas(changedFiles []string, limit int) string {
	pairs, _ := countChangedAreas(changedFiles)
	if len(pairs) == 0 {
		return "none"
	}
	if limit <= 0 || limit > len(pairs) {
		limit = len(pairs)
	}
	parts := make([]string, 0, limit)
	for _, p := range pairs[:limit] {
		parts = append(parts, fmt.Sprintf("`%s` (%d)", p.area, p.count))
	}
	if limit < len(pairs) {
		parts = append(parts, fmt.Sprintf("+%d more area(s)", len(pairs)-limit))
	}
	return strings.Join(parts, ", ")
}
func summarizeChangedFilePreview(changedFiles []string, limit int) (string, int) {
	if len(changedFiles) == 0 {
		return "none", 0
	}
	unique := make([]string, 0, len(changedFiles))
	seen := map[string]struct{}{}
	for _, path := range changedFiles {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		unique = append(unique, path)
	}
	sort.Strings(unique)
	if limit <= 0 || limit > len(unique) {
		limit = len(unique)
	}
	preview := unique[:limit]
	parts := make([]string, 0, len(preview))
	for _, p := range preview {
		parts = append(parts, fmt.Sprintf("`%s`", p))
	}
	return strings.Join(parts, ", "), len(unique) - len(preview)
}
func escapeBranchForURL(branch string) string {
	escaped := url.PathEscape(branch)
	return strings.ReplaceAll(escaped, "%2F", "/")
}

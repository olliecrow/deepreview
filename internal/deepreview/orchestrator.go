package deepreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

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
}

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
	stageHeartbeatInterval   = 15 * time.Second
	mergeReadyPRPollInterval = 1 * time.Second
	ghCommandTimeout         = 2 * time.Minute
)

// mergeReadyPRValidationWindow bounds the whole mergeability wait, including
// each gh pr view call.
var mergeReadyPRValidationWindow = 30 * time.Second

type pullRequestMergeState struct {
	URL              string `json:"url"`
	State            string `json:"state"`
	IsDraft          bool   `json:"isDraft"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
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

func resolveRepoIdentity(config ReviewConfig, repo string) (RepoIdentity, error) {
	repoPath := filepath.Clean(repo)
	if st, err := os.Stat(repoPath); err == nil && st.IsDir() {
		if gitSt, err := os.Stat(filepath.Join(repoPath, ".git")); err == nil && gitSt != nil {
			remote, err := tryReadRemoteURL(config.GitBin, repoPath)
			if err != nil {
				return RepoIdentity{}, err
			}
			remote = strings.TrimSpace(remote)
			if remote == "" {
				return RepoIdentity{}, NewDeepReviewError("local repo input must have remote.origin.url configured: %s", repoPath)
			}
			localCloneSource, ok := localCloneSource(remote, repoPath)
			if ok {
				return RepoIdentity{
					SourceType:  RepoSourceFilesystem,
					Name:        filesystemRepoDisplayName(localCloneSource),
					CloneSource: localCloneSource,
				}, nil
			}
			owner, name, ok := parseOwnerRepo(remote)
			if ok {
				return RepoIdentity{
					SourceType:  RepoSourceGitHub,
					Owner:       owner,
					Name:        name,
					CloneSource: remote,
				}, nil
			}
			return RepoIdentity{}, NewDeepReviewError("local repo input must have a supported GitHub or local filesystem origin remote: %s", repoPath)
		}
	}

	if owner, name, ok := parseOwnerRepo(repo); ok {
		source := strings.TrimSpace(repo)
		if isOwnerRepoSlug(source) {
			source = fmt.Sprintf("https://github.com/%s/%s.git", owner, name)
		}
		return RepoIdentity{
			SourceType:  RepoSourceGitHub,
			Owner:       owner,
			Name:        name,
			CloneSource: source,
		}, nil
	}

	return RepoIdentity{}, NewDeepReviewError("unable to resolve repo locator: %s", repo)
}

func filesystemRepoDisplayName(cloneSource string) string {
	base := strings.TrimSpace(filepath.Base(filepath.Clean(cloneSource)))
	base = strings.TrimSuffix(base, ".git")
	name := SanitizeSegment(base)
	if name == "" || name == "." || name == "value" {
		return FilesystemSafeKey(cloneSource)
	}
	return name
}

func localCloneSource(remote, repoPath string) (string, bool) {
	trimmed := strings.TrimSpace(remote)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "file://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || !strings.EqualFold(parsed.Scheme, "file") || parsed.User != nil || parsed.Host != "" || parsed.RawQuery != "" || parsed.Fragment != "" || strings.TrimSpace(parsed.Path) == "" {
			return "", false
		}
		if abs, err := filepath.Abs(filepath.Clean(parsed.Path)); err == nil && abs != "" && abs != string(filepath.Separator) {
			return abs, true
		}
		return "", false
	}
	if filepath.IsAbs(trimmed) {
		if abs, err := filepath.Abs(filepath.Clean(trimmed)); err == nil {
			return abs, true
		}
		return "", false
	}
	candidate := filepath.Join(repoPath, trimmed)
	if _, err := os.Stat(candidate); err == nil {
		if abs, err := filepath.Abs(filepath.Clean(candidate)); err == nil {
			return abs, true
		}
		return "", false
	}
	return "", false
}

func validateDeliveryModeRepoIdentity(mode string, repoIdentity RepoIdentity) error {
	if strings.TrimSpace(mode) != ModePR {
		return nil
	}
	if repoIdentity.SupportsPRDelivery() {
		return nil
	}
	return NewDeepReviewError(
		"--mode pr requires a GitHub-backed repo identity; local filesystem origin remotes are not supported for PR delivery",
	)
}

var ownerRepoSlugRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)$`)
var ownerRepoSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var githubSCPLikeRemoteRe = regexp.MustCompile(`^git@github\.com:([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?$`)
var secretRiskyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])sk-(?:(?:ant-(?:oat01|api03|admin01)-|proj-|svcacct-|admin-|None-)[A-Za-z0-9_-]{20,}|[A-Za-z0-9]{20,})`),
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{3,}\.[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])xox[baprs]-[A-Za-z0-9-]{10,}`),
}
var secretAssignmentRiskyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:api[_-]?key|token|password|secret)\b[[:space:]]*[:=][[:space:]]*["']?[A-Za-z0-9_./+=-]{12,}`),
}
var emailPattern = regexp.MustCompile(`(?i)\b[A-Z0-9._%+\-]+@(?:[A-Z0-9\-]+\.)+[A-Z]{2,}\b`)
var personalRiskyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)\b\d{3}-\d{2}-\d{4}\b`),
	regexp.MustCompile(`(?m)\b(?:\+?1[-.\s]?)?(?:\(\d{3}\)|\d{3})[-.\s]\d{3}[-.\s]\d{4}\b`),
}
var privatePathPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)/Users/\S+`),
	regexp.MustCompile(`(?m)/home/\S+`),
	regexp.MustCompile(`(?mi)\b[A-Z]:\\+Users\\+\S+`),
}
var allowedPlaceholderEmailDomains = map[string]struct{}{
	"example.com": {},
	"example.org": {},
	"example.net": {},
	"localhost":   {},
	"local":       {},
	"invalid":     {},
}

const (
	githubPRBodyTargetChars  = 64000
	githubPRTitleTargetChars = 240
)

func parseOwnerRepo(text string) (string, string, bool) {
	trimmed := strings.TrimSpace(text)
	if m := githubSCPLikeRemoteRe.FindStringSubmatch(trimmed); m != nil {
		return canonicalOwnerRepoSegments(m[1], m[2])
	}
	if owner, name, ok := parseGitHubOwnerRepoURL(trimmed); ok {
		return owner, name, true
	}
	if m := ownerRepoSlugRe.FindStringSubmatch(trimmed); m != nil {
		return canonicalOwnerRepoSegments(m[1], m[2])
	}
	return "", "", false
}

func parseGitHubOwnerRepoURL(text string) (string, string, bool) {
	if !strings.Contains(text, "://") || strings.ContainsAny(text, " \t\r\n\x00") {
		return "", "", false
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return "", "", false
	}
	if !strings.EqualFold(parsed.Hostname(), "github.com") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", false
	}
	if passwordSet(parsed.User) {
		return "", "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	port := parsed.Port()
	switch scheme {
	case "https":
		if parsed.User != nil || (port != "" && port != "443") {
			return "", "", false
		}
	case "ssh":
		if parsed.User == nil || parsed.User.Username() != "git" || (port != "" && port != "22") {
			return "", "", false
		}
	default:
		return "", "", false
	}
	return parseGitHubOwnerRepoPath(parsed.Path)
}

func parseGitHubOwnerRepoPath(path string) (string, string, bool) {
	trimmed := strings.Trim(strings.TrimSpace(path), "/")
	if trimmed == "" {
		return "", "", false
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner := parts[0]
	name := strings.TrimSuffix(parts[1], ".git")
	if owner == "" || name == "" {
		return "", "", false
	}
	if !ownerRepoSegmentValid(owner) || !ownerRepoSegmentValid(name) {
		return "", "", false
	}
	return canonicalOwnerRepoSegments(owner, name)
}

func ownerRepoSegmentValid(text string) bool {
	return ownerRepoSegmentRe.MatchString(text)
}

func isOwnerRepoSlug(text string) bool {
	return ownerRepoSlugRe.MatchString(strings.TrimSpace(text))
}

var (
	defaultSecretRiskyPatterns           = secretRiskyPatterns
	defaultSecretAssignmentRiskyPatterns = secretAssignmentRiskyPatterns
	combinedSecretRiskyPatterns          = func() []*regexp.Regexp {
		patterns := make([]*regexp.Regexp, 0, len(secretRiskyPatterns)+len(secretAssignmentRiskyPatterns))
		patterns = append(patterns, secretRiskyPatterns...)
		patterns = append(patterns, secretAssignmentRiskyPatterns...)
		return patterns
	}()
)

func slicesShareBacking(a, b []*regexp.Regexp) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

func allSecretRiskyPatterns() []*regexp.Regexp {
	if slicesShareBacking(secretRiskyPatterns, defaultSecretRiskyPatterns) &&
		slicesShareBacking(secretAssignmentRiskyPatterns, defaultSecretAssignmentRiskyPatterns) {
		return combinedSecretRiskyPatterns
	}
	patterns := make([]*regexp.Regexp, 0, len(secretRiskyPatterns)+len(secretAssignmentRiskyPatterns))
	patterns = append(patterns, secretRiskyPatterns...)
	patterns = append(patterns, secretAssignmentRiskyPatterns...)
	return patterns
}

// readGitRemoteURL returns the one effective origin URL, after insteadOf and
// pushInsteadOf rewrites. Git sends a push to every configured push URL, so
// more than one URL fails.
func readGitRemoteURL(repoPath, gitBin string, push bool) (string, error) {
	args := []string{gitBin, "-C", repoPath, "remote", "get-url", "--all"}
	if push {
		args = append(args, "--push")
	}
	args = append(args, "--", "origin")
	completed, err := RunCommand(args, "", "", true, 0)
	if err != nil {
		return "", wrapDeepReviewErrorCause(err, "publication remote URL is unavailable")
	}
	var urls []string
	for _, line := range strings.Split(completed.Stdout, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		urls = append(urls, line)
	}
	if len(urls) != 1 {
		return "", NewDeepReviewError("publication remote must have exactly one URL; found %d", len(urls))
	}
	return urls[0], nil
}

func validatePublicationLocator(raw string) error {
	_, _, _, _, err := classifyPublicationLocator(raw)
	return err
}

func publicationEndpointsMatch(recorded, effective string) error {
	recordedKind, recordedOwner, recordedName, recordedPath, err := classifyPublicationLocator(recorded)
	if err != nil {
		return err
	}
	effectiveKind, effectiveOwner, effectiveName, effectivePath, err := classifyPublicationLocator(effective)
	if err != nil {
		return err
	}
	if recordedKind != effectiveKind {
		return NewDeepReviewError("publication push URL does not match the prepared endpoint")
	}
	switch recordedKind {
	case "github":
		if recordedOwner != effectiveOwner || recordedName != effectiveName {
			return NewDeepReviewError("publication push URL does not match the prepared endpoint")
		}
	case "path":
		if !samePathAfterSymlinks(recordedPath, effectivePath) {
			return NewDeepReviewError("publication push URL does not match the prepared endpoint")
		}
	default:
		return NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
	}
	return nil
}

func classifyPublicationLocator(raw string) (kind, owner, name, path string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
	}
	if m := githubSCPLikeRemoteRe.FindStringSubmatch(trimmed); m != nil {
		owner, name, ok := canonicalOwnerRepoSegments(m[1], m[2])
		if !ok {
			return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
		}
		return "github", owner, name, "", nil
	}
	if strings.Contains(trimmed, "://") {
		if owner, name, ok := parseGitHubOwnerRepoURL(trimmed); ok {
			return "github", owner, name, "", nil
		}
		parsed, parseErr := url.Parse(trimmed)
		if parseErr != nil || !strings.EqualFold(parsed.Scheme, "file") || parsed.User != nil || parsed.Host != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
		}
		abs, absErr := filepath.Abs(filepath.Clean(parsed.Path))
		if absErr != nil || abs == "" || abs == string(filepath.Separator) {
			return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
		}
		return "path", "", "", abs, nil
	}
	if filepath.IsAbs(trimmed) {
		abs, absErr := filepath.Abs(filepath.Clean(trimmed))
		if absErr != nil || abs == "" || abs == string(filepath.Separator) {
			return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
		}
		return "path", "", "", abs, nil
	}
	return "", "", "", "", NewDeepReviewError("publication URL is not an allowed GitHub or local filesystem endpoint")
}

func passwordSet(user *url.Userinfo) bool {
	if user == nil {
		return false
	}
	_, ok := user.Password()
	return ok
}

func (o *Orchestrator) confirmPreparedPublication() error {
	if strings.TrimSpace(o.publicationEndpoint) == "" || strings.TrimSpace(o.preparedSourceSHA) == "" || strings.TrimSpace(o.preparedDefaultSHA) == "" || strings.TrimSpace(o.preparedDefaultBranch) == "" {
		return NewDeepReviewError("publication endpoint was not recorded")
	}
	for _, push := range []bool{false, true} {
		effective, err := readGitRemoteURL(o.managedRepoPath, o.config.GitBin, push)
		if err != nil {
			return err
		}
		if err := publicationEndpointsMatch(o.publicationEndpoint, effective); err != nil {
			return err
		}
	}
	sourceSHA, err := remoteBranchSHA(o.managedRepoPath, o.config.GitBin, o.config.SourceBranch)
	if err != nil {
		return err
	}
	if sourceSHA != strings.ToLower(strings.TrimSpace(o.preparedSourceSHA)) {
		return NewDeepReviewError("source branch moved after preparation; rerun deepreview instead of publishing against a changed baseline")
	}
	defaultSHA, err := remoteBranchSHA(o.managedRepoPath, o.config.GitBin, o.preparedDefaultBranch)
	if err != nil {
		return err
	}
	if defaultSHA != strings.ToLower(strings.TrimSpace(o.preparedDefaultSHA)) {
		return NewDeepReviewError("default branch moved after preparation; rerun deepreview instead of publishing against a changed baseline")
	}
	return nil
}

func tryReadRemoteURL(gitBin, repoPath string) (string, error) {
	completed, err := RunCommandContextWithEnvAndCallbacks(
		currentRunCommandContext(),
		[]string{gitBin, "-C", repoPath, "--no-optional-locks", "config", "--get", "--", "remote.origin.url"},
		"",
		inspectionEnv(),
		"",
		false,
		defaultCommandTimeout,
		nil,
	)
	if err != nil {
		return "", err
	}
	if completed.ReturnCode != 0 {
		return "", nil
	}
	return strings.TrimSpace(completed.Stdout), nil
}

func canonicalOwnerRepoSegments(owner, name string) (string, string, bool) {
	trimmedOwner := strings.TrimSpace(owner)
	trimmedName := strings.TrimSpace(name)
	if trimmedOwner == "." || trimmedOwner == ".." || trimmedName == "." || trimmedName == ".." {
		return "", "", false
	}
	return SanitizeSegment(trimmedOwner), SanitizeSegment(trimmedName), true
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
		health, healthErr := collectRunHealth(o.runRoot, o.config.RunID, lastDelivery.Mode)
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
		health, healthErr := collectRunHealth(o.runRoot, o.config.RunID, lastDelivery.Mode)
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

type runLockRecord struct {
	RunID        string `json:"run_id"`
	PID          int    `json:"pid"`
	Repo         string `json:"repo"`
	SourceBranch string `json:"source_branch"`
	CreatedAt    string `json:"created_at"`
}

func (o *Orchestrator) runLockFilePath() string {
	return filepath.Join(
		append(
			[]string{o.workspaceRoot, "locks"},
			append(o.repoIdentity.NamespaceSegments(), FilesystemSafeKey(o.config.SourceBranch)+".lock")...,
		)...,
	)
}

func flockWithRetry(fd int, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if err == nil || !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func writeRunLockAtomically(lockPath string, data []byte) (os.FileInfo, error) {
	dir := filepath.Dir(lockPath)
	tmp, err := os.CreateTemp(dir, ".run-lock-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()
	if err := tmp.Chmod(privateFileMode); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmpPath, lockPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) {
			return writeRunLockExclusiveFallback(lockPath, data)
		}
		return nil, err
	}
	return os.Stat(lockPath)
}

func writeRunLockExclusiveFallback(lockPath string, data []byte) (os.FileInfo, error) {
	file, err := openPrivateFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return nil, err
	}
	removeOnFailure := true
	defer func() {
		if removeOnFailure {
			_ = os.Remove(lockPath)
		}
	}()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	info, err := os.Stat(lockPath)
	if err != nil {
		return nil, err
	}
	removeOnFailure = false
	return info, nil
}

func (o *Orchestrator) acquireRunLock() error {
	lockPath := o.runLockFilePath()
	if err := mkdirPrivate(filepath.Dir(lockPath)); err != nil {
		return err
	}
	guard, err := openPrivateFile(lockPath+".guard", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer guard.Close()
	if err := flockWithRetry(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = flockWithRetry(int(guard.Fd()), syscall.LOCK_UN)
	}()

	record := runLockRecord{
		RunID:        o.config.RunID,
		PID:          os.Getpid(),
		Repo:         o.repoIdentity.Slug(),
		SourceBranch: o.config.SourceBranch,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	data := append(payload, '\n')

	if info, err := writeRunLockAtomically(lockPath, data); err == nil {
		o.runLockPath = lockPath
		o.runLockInfo = info
		return nil
	} else if !os.IsExist(err) {
		return err
	}

	existingPayload, readErr := os.ReadFile(lockPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if lockLooksStale(lockPath, existingPayload) {
		_ = os.Remove(lockPath)
		if info, err := writeRunLockAtomically(lockPath, data); err == nil {
			o.runLockPath = lockPath
			o.runLockInfo = info
			return nil
		} else if !os.IsExist(err) {
			return err
		}
	}

	return NewDeepReviewError(
		"another deepreview run is active for repo `%s` on source branch `%s`; wait for it to finish before starting another run",
		o.repoIdentity.Slug(),
		o.config.SourceBranch,
	)
}

func (o *Orchestrator) releaseRunLock() {
	lockPath := strings.TrimSpace(o.runLockPath)
	if lockPath == "" {
		return
	}
	lockInfo := o.runLockInfo
	o.runLockPath = ""
	o.runLockInfo = nil

	guard, err := openPrivateFile(lockPath+".guard", os.O_CREATE|os.O_RDWR)
	if err == nil {
		defer guard.Close()
		if flockWithRetry(int(guard.Fd()), syscall.LOCK_EX) == nil {
			defer func() {
				_ = flockWithRetry(int(guard.Fd()), syscall.LOCK_UN)
			}()
		}
	}

	currentInfo, err := os.Stat(lockPath)
	if err != nil {
		return
	}
	if lockInfo != nil && !os.SameFile(lockInfo, currentInfo) {
		return
	}
	payload, err := os.ReadFile(lockPath)
	if err != nil {
		return
	}
	var record runLockRecord
	if err := json.Unmarshal(payload, &record); err != nil {
		return
	}
	if strings.TrimSpace(record.RunID) == "" || record.RunID != o.config.RunID {
		return
	}
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		// best-effort cleanup
	}
}

func lockLooksStale(lockPath string, payload []byte) bool {
	if len(bytes.TrimSpace(payload)) == 0 {
		return true
	}
	var record runLockRecord
	if json.Unmarshal(payload, &record) == nil && record.PID > 0 {
		return !isPIDAlive(record.PID)
	}

	info, err := os.Stat(lockPath)
	if err != nil {
		return true
	}
	return time.Since(info.ModTime()) > 12*time.Hour
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrProcessDone) {
		return false
	}
	if errno, ok := err.(syscall.Errno); ok && errno == syscall.ESRCH {
		return false
	}
	return true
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

func roundPtr(round int) *int {
	v := round
	return &v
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
				o.reporter.StageProgress(stageName, message, roundPtr(round))
				if parentStageName != "" {
					parentMessage := fmt.Sprintf("%s (elapsed %s)", parentStageBaseMessage, elapsed.Round(time.Second))
					if policy.inactivity > 0 {
						remaining := policy.inactivity - silence
						if remaining < 0 {
							remaining = 0
						}
						parentMessage = fmt.Sprintf("%s | inactivity timeout in %s", parentMessage, remaining.Round(time.Second))
					}
					o.reporter.StageProgress(parentStageName, parentMessage, roundPtr(round))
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
				o.reporter.StageProgress(stageName, msg, roundPtr(round))
				if parentStageName != "" {
					o.reporter.StageProgress(parentStageName, msg, roundPtr(round))
				}
			},
		},
	)
	if err != nil {
		return CodexRunResult{}, err
	}
	return result, nil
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

func (o *Orchestrator) validateNoManagedOperationalArtifactChangesInDiff(baseRef, headRef string) error {
	files, err := ListChangedFiles(o.managedRepoPath, o.config.GitBin, baseRef, headRef)
	if err != nil {
		return err
	}
	for _, file := range files {
		if isInternalArtifactPath(file) {
			return NewDeepReviewError("internal deepreview artifacts must not be committed: %s", file)
		}
		root, ok := managedOperationalArtifactRoot(file)
		if !ok {
			continue
		}
		trackedAtBase, err := RefHasTrackedEntries(o.managedRepoPath, o.config.GitBin, baseRef, root)
		if err != nil {
			return err
		}
		if trackedAtBase {
			continue
		}
		return NewDeepReviewError("operational artifacts must not be committed: %s", file)
	}
	return nil
}

func (o *Orchestrator) validateDeliveryFiles(candidateBranch string) ([]string, error) {
	return o.validateDeliveryFilesBetween("origin/"+o.config.SourceBranch, candidateBranch)
}

func (o *Orchestrator) validateDeliveryFilesBetween(baseRef, headRef string) ([]string, error) {
	files, err := ListChangedFiles(o.managedRepoPath, o.config.GitBin, baseRef, headRef)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if isInternalArtifactPath(file) {
			return nil, NewDeepReviewError("delivery blocked: internal deepreview artifacts detected in branch diff: %s", file)
		}
		root, ok := managedOperationalArtifactRoot(file)
		if !ok {
			continue
		}
		trackedAtSource, err := RefHasTrackedEntries(o.managedRepoPath, o.config.GitBin, baseRef, root)
		if err != nil {
			return nil, err
		}
		if trackedAtSource {
			continue
		}
		return nil, NewDeepReviewError("delivery blocked: operational artifacts detected in branch diff: %s", file)
	}
	return files, nil
}

func summarizePrivacyScanIssues(commitScanErr, fileScanErr error) string {
	issues := make([]string, 0, 2)
	if commitScanErr != nil {
		issues = append(issues, "commit-message scan: "+progressMessage(commitScanErr))
	}
	if fileScanErr != nil {
		issues = append(issues, "changed-file scan: "+progressMessage(fileScanErr))
	}
	if len(issues) == 0 {
		return "none"
	}
	return strings.Join(issues, " | ")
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
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "## "):
			section = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		if strings.EqualFold(section, "Verdict") && strings.HasPrefix(line, "- ") {
			summary = append(summary, "  "+trimForDisplay(line, 280))
		}
	}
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

func (o *Orchestrator) secretHygieneScan(candidateBranch string) error {
	return o.secretHygieneScanBetween("origin/"+o.config.SourceBranch, candidateBranch)
}

func (o *Orchestrator) secretHygieneScanBetween(baseRef, headRef string) error {
	commits, err := o.commitsBetween(baseRef, headRef)
	if err != nil {
		return err
	}
	for _, commit := range commits {
		parent, err := RevParse(o.managedRepoPath, o.config.GitBin, commit+"^1")
		if err != nil {
			return err
		}
		if err := o.secretHygieneScanDiff(parent, commit); err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) secretHygieneScanDiff(baseRef, headRef string) error {
	changedEntries, err := listChangedFileStatuses(o.managedRepoPath, o.config.GitBin, baseRef, headRef)
	if err != nil {
		return err
	}
	if len(changedEntries) == 0 {
		return nil
	}

	knownNonDeleted := make(map[string]struct{}, len(changedEntries))
	nonDeleted := make([]changedFileStatus, 0, len(changedEntries))
	for _, entry := range changedEntries {
		if err := privacyScanText(entry.Path, "changed path"); err != nil {
			return NewDeepReviewError("privacy scan failed: disallowed sensitive content detected in a changed path")
		}
		if entry.Status == "D" {
			continue
		}
		knownNonDeleted[entry.Path] = struct{}{}
		nonDeleted = append(nonDeleted, entry)
	}
	if len(nonDeleted) == 0 {
		return nil
	}

	commitDiff, diffErr := publicationDiff(
		o.managedRepoPath,
		o.config.GitBin,
		"--unified=0",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
	)
	if diffErr != nil {
		if isInterruptError(diffErr) {
			return diffErr
		}
		return o.secretHygieneScanFilesPerFile(baseRef, headRef, nonDeleted)
	}

	sections := parseUnifiedCommitDiff(commitDiff, knownNonDeleted)
	var fallbackEntries []changedFileStatus
	for _, entry := range nonDeleted {
		section, ok := sections[entry.Path]
		if !ok || section.IsBinary || section.HasNUL || len(section.AddedLines) == 0 {
			fallbackEntries = append(fallbackEntries, entry)
			continue
		}
		addedText := strings.Join(section.AddedLines, "\n")
		if err := privacyScanText(addedText, entry.Path); err != nil {
			return err
		}
	}
	if len(fallbackEntries) == 0 {
		return nil
	}
	return o.secretHygieneScanFallbackFiles(baseRef, headRef, fallbackEntries)
}

func (o *Orchestrator) secretHygieneScanFilesPerFile(baseRef, headRef string, entries []changedFileStatus) error {
	var fallbackEntries []changedFileStatus
	for _, entry := range entries {
		addedLines, err := AddedLinesBetweenRefs(o.managedRepoPath, o.config.GitBin, baseRef, headRef, entry.Path)
		if err != nil {
			return privacyScanReadFailure(entry.Path, "read added lines")
		}
		addedText := strings.Join(addedLines, "\n")
		if len(addedLines) > 0 && !strings.ContainsRune(addedText, 0) {
			if err := privacyScanText(addedText, entry.Path); err != nil {
				return err
			}
			continue
		}
		fallbackEntries = append(fallbackEntries, entry)
	}
	if len(fallbackEntries) == 0 {
		return nil
	}
	return o.secretHygieneScanFallbackFiles(baseRef, headRef, fallbackEntries)
}

func (o *Orchestrator) secretHygieneScanFallbackFiles(baseRef, headRef string, entries []changedFileStatus) error {
	var batchable []changedFileStatus
	var perFile []changedFileStatus
	for _, entry := range entries {
		if strings.ContainsAny(entry.Path, "\n\r") {
			perFile = append(perFile, entry)
		} else {
			batchable = append(batchable, entry)
		}
	}
	if len(batchable) == 1 {
		perFile = append(perFile, batchable[0])
		batchable = nil
	}

	if len(batchable) > 1 {
		type batchTarget struct {
			entry  changedFileStatus
			isBase bool
		}
		specs := make([]blobBatchSpec, 0, len(batchable)*2)
		targets := make([]batchTarget, 0, len(batchable)*2)
		for _, entry := range batchable {
			if entry.Status == "M" {
				specs = append(specs, blobBatchSpec{Ref: baseRef, Path: entry.Path})
				targets = append(targets, batchTarget{entry: entry, isBase: true})
			}
			specs = append(specs, blobBatchSpec{Ref: headRef, Path: entry.Path})
			targets = append(targets, batchTarget{entry: entry, isBase: false})
		}
		var pendingBase []byte
		err := streamBlobsBatch(o.commandContext(), o.managedRepoPath, o.config.GitBin, specs, func(idx int, content []byte) error {
			target := targets[idx]
			if target.isBase {
				pendingBase = content
				return nil
			}
			base := pendingBase
			pendingBase = nil
			if len(content) == 0 {
				return nil
			}
			return privacyScanModifiedBinaryText(string(base), string(content), target.entry.Path)
		})
		if err != nil {
			if isInterruptError(err) || strings.Contains(err.Error(), "privacy scan failed:") {
				return err
			}
			return privacyScanReadFailure(batchable[0].Path, "read candidate file contents")
		}
	}

	for _, entry := range perFile {
		// NUL-containing lines and changes without added lines use raw bytes.
		// Compare with the base so preexisting binary fixtures remain permitted.
		headContent, err := FileContentAtRef(o.managedRepoPath, o.config.GitBin, headRef, entry.Path)
		if err != nil {
			return privacyScanReadFailure(entry.Path, "read candidate file contents")
		}
		if len(headContent) == 0 {
			continue
		}
		var baseContent []byte
		if entry.Status == "M" {
			baseContent, err = FileContentAtRef(o.managedRepoPath, o.config.GitBin, baseRef, entry.Path)
			if err != nil {
				return privacyScanReadFailure(entry.Path, "read base file contents")
			}
		}
		if err := privacyScanModifiedBinaryText(string(baseContent), string(headContent), entry.Path); err != nil {
			return err
		}
	}
	return nil
}

func privacyScanReadFailure(rel, action string) error {
	return NewDeepReviewError("privacy scan failed: unable to %s for %s", action, rel)
}

func privacyScanText(text, rel string) error {
	if containsDisallowedEmail(text) {
		return NewDeepReviewError("privacy scan failed: disallowed email-like value detected in %s", rel)
	}
	for _, pattern := range allSecretRiskyPatterns() {
		if pattern.MatchString(text) {
			return NewDeepReviewError("privacy scan failed: secret-like pattern matched in %s", rel)
		}
	}
	for _, pattern := range personalRiskyPatterns {
		if pattern.MatchString(text) {
			return NewDeepReviewError("privacy scan failed: personal-info-like pattern matched in %s", rel)
		}
	}
	for _, pattern := range privatePathPatterns {
		if pattern.MatchString(text) {
			return NewDeepReviewError("privacy scan failed: local path pattern matched in %s", rel)
		}
	}
	return nil
}

func privacyScanModifiedBinaryText(baseText, headText, rel string) error {
	if hasNewDisallowedEmail(baseText, headText) {
		return NewDeepReviewError("privacy scan failed: disallowed email-like value detected in %s", rel)
	}
	if hasNewRegexMatch(baseText, headText, allSecretRiskyPatterns()) {
		return NewDeepReviewError("privacy scan failed: secret-like pattern matched in %s", rel)
	}
	if hasNewRegexMatch(baseText, headText, personalRiskyPatterns) {
		return NewDeepReviewError("privacy scan failed: personal-info-like pattern matched in %s", rel)
	}
	if hasNewRegexMatch(baseText, headText, privatePathPatterns) {
		return NewDeepReviewError("privacy scan failed: local path pattern matched in %s", rel)
	}
	return nil
}

func hasNewDisallowedEmail(baseText, headText string) bool {
	return hasNewExactMatch(disallowedEmailMatches(baseText), disallowedEmailMatches(headText))
}

func disallowedEmailMatches(text string) []string {
	allMatches := emailPattern.FindAllString(text, -1)
	matches := make([]string, 0, len(allMatches))
	for _, match := range allMatches {
		if isAllowedPlaceholderEmail(match) {
			continue
		}
		matches = append(matches, match)
	}
	return matches
}

func hasNewRegexMatch(baseText, headText string, patterns []*regexp.Regexp) bool {
	return hasNewExactMatch(regexMatchKeys(baseText, patterns), regexMatchKeys(headText, patterns))
}

func regexMatchKeys(text string, patterns []*regexp.Regexp) []string {
	var matches []string
	for idx, pattern := range patterns {
		for _, match := range pattern.FindAllString(text, -1) {
			matches = append(matches, fmt.Sprintf("%d:%s", idx, match))
		}
	}
	return matches
}

func hasNewExactMatch(baseMatches, headMatches []string) bool {
	if len(headMatches) == 0 {
		return false
	}
	counts := make(map[string]int, len(baseMatches))
	for _, match := range baseMatches {
		counts[match]++
	}
	for _, match := range headMatches {
		if counts[match] > 0 {
			counts[match]--
			continue
		}
		return true
	}
	return false
}

func (o *Orchestrator) deliveryCommitMessageScan(candidateBranch string) error {
	return o.deliveryCommitMessageScanBetween("origin/"+o.config.SourceBranch, candidateBranch)
}

func (o *Orchestrator) deliveryCommitIdentityScan(candidateBranch string) error {
	return o.deliveryCommitIdentityScanBetween("origin/"+o.config.SourceBranch, candidateBranch)
}

func (o *Orchestrator) deliveryCommitIdentityScanBetween(baseRef, headRef string) error {
	out, err := gitRawStdout(
		o.managedRepoPath,
		o.config.GitBin,
		"log",
		"-z",
		"--no-mailmap",
		// Lowercase placeholders are the raw identities stored in the
		// commits. The uppercase forms apply .mailmap, which can hide them.
		"--format=%an%n%ae%n%cn%n%ce",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
	)
	if err != nil {
		return err
	}
	records, err := parseDeliveryIdentityRecords(out)
	if err != nil {
		return err
	}
	for _, record := range records {
		if err := publicDeliveryIdentityError(record[0], record[1]); err != nil {
			return err
		}
		if err := publicDeliveryIdentityError(record[2], record[3]); err != nil {
			return err
		}
	}
	return nil
}

func parseDeliveryIdentityRecords(raw string) ([][4]string, error) {
	if raw == "" {
		return nil, nil
	}
	if !strings.HasSuffix(raw, "\x00") {
		return nil, NewDeepReviewError("privacy scan failed: delivery commit identity is incomplete")
	}
	records := strings.Split(raw[:len(raw)-1], "\x00")
	parsed := make([][4]string, 0, len(records))
	for _, record := range records {
		parts := strings.Split(record, "\n")
		if len(parts) != 4 {
			return nil, NewDeepReviewError("privacy scan failed: delivery commit identity is incomplete")
		}
		parsed = append(parsed, [4]string{parts[0], parts[1], parts[2], parts[3]})
	}
	return parsed, nil
}

type identityDisposition int

const (
	identityOK identityDisposition = iota
	identityIncomplete
	identityRejected
)

const githubNoreplyEmailDomain = "users.noreply.github.com"

func classifyPublicDeliveryIdentity(name, email string) identityDisposition {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(email) == "" {
		return identityIncomplete
	}
	if textHasDisallowedSensitivePattern(name) || !isApprovedPublicationEmail(email) || textHasNonEmailSensitivePattern(email) {
		return identityRejected
	}
	return identityOK
}

func publicDeliveryIdentityError(name, email string) error {
	switch classifyPublicDeliveryIdentity(name, email) {
	case identityOK:
		return nil
	case identityIncomplete:
		return NewDeepReviewError("privacy scan failed: delivery commit identity is incomplete")
	default:
		return NewDeepReviewError("privacy scan failed: delivery commit identity is not an approved public identity")
	}
}

func validatePublicCommitIdentity(identity CommitIdentity) error {
	switch classifyPublicDeliveryIdentity(identity.Name, identity.Email) {
	case identityOK:
		return nil
	case identityIncomplete:
		return NewDeepReviewError("git commit identity is incomplete; configure both user.name and user.email before running deepreview")
	default:
		return NewDeepReviewError("git commit identity is not approved for public delivery; use a placeholder address or a GitHub noreply address")
	}
}

func isApprovedPublicationEmail(email string) bool {
	email = strings.TrimSpace(email)
	if isAllowedPlaceholderEmail(email) {
		return true
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || strings.Contains(domain, "@") {
		return false
	}
	return strings.EqualFold(domain, githubNoreplyEmailDomain)
}

func (o *Orchestrator) deliveryCommitMessageScanBetween(baseRef, headRef string) error {
	out, err := Git(
		o.managedRepoPath,
		o.config.GitBin,
		true,
		"log",
		"--format=%s%n%b%x00",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
	)
	if err != nil {
		return err
	}
	for _, rawEntry := range strings.Split(out, "\x00") {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		if textHasDisallowedSensitivePattern(entry) {
			return NewDeepReviewError("privacy scan failed: disallowed sensitive content detected in delivery commit message")
		}
	}
	return nil
}

func (o *Orchestrator) deliveryPushRangePolicyScanBetween(policyRef, baseRef, headRef string) (err error) {
	policyWorktree, cleanup, err := o.addTemporaryPolicyWorktree(policyRef)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, cleanup())
	}()
	scriptPath := filepath.Join(policyWorktree, "scripts", "security", "check-push-range.sh")
	info, statErr := os.Lstat(scriptPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return o.writePolicyScriptRecord(policyRef, false, "")
		}
		return statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return NewDeepReviewError("policy script must be a regular file")
	}
	blobSHA, err := Git(
		o.managedRepoPath,
		o.config.GitBin,
		true,
		"rev-parse",
		strings.TrimSpace(policyRef)+":scripts/security/check-push-range.sh",
	)
	if err != nil {
		return err
	}
	if err := o.writePolicyScriptRecord(policyRef, true, blobSHA); err != nil {
		return err
	}
	env := restrictedPolicyEnviron(os.Environ())
	env = append(env,
		"PRE_COMMIT_FROM_REF="+strings.TrimSpace(baseRef),
		"PRE_COMMIT_TO_REF="+strings.TrimSpace(headRef),
	)
	completed, err := RunCommandContextWithEnvAndCallbacks(
		o.commandContext(),
		[]string{"bash", "scripts/security/check-push-range.sh"},
		policyWorktree,
		env,
		"",
		false,
		policyScriptTimeout,
		nil,
	)
	if err != nil {
		return err
	}
	if completed.ReturnCode == 0 {
		return nil
	}
	snippet := firstNonEmptyLine(completed.Stderr)
	if snippet == "" {
		snippet = firstNonEmptyLine(completed.Stdout)
	}
	snippet = sanitizePublicText(strings.TrimSpace(snippet))
	if snippet == "" {
		snippet = "repo push-range sensitive-text policy failed"
	}
	return NewDeepReviewError(
		"delivery push-range policy failed for %s..%s: %s",
		strings.TrimSpace(baseRef),
		strings.TrimSpace(headRef),
		trimForDisplay(snippet, 220),
	)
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

func (o *Orchestrator) resolvePreparedDeliveryRef(candidateBranch string) (string, string, string, error) {
	switch o.config.Mode {
	case ModePR:
		deliveryBranch := o.deliveryBranchName()
		return candidateBranch, candidateBranch + ":" + deliveryBranch, deliveryBranch, nil
	case ModeYolo:
		return candidateBranch, candidateBranch + ":" + o.config.SourceBranch, o.config.SourceBranch, nil
	default:
		return "", "", "", NewDeepReviewError("unsupported delivery mode: %s", o.config.Mode)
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

	templateText, err := o.readPromptFile("delivery/01-deliver.md")
	if err != nil {
		return DeliveryResult{}, err
	}

	deliveryArtifactsDir := filepath.Join(deliveryWorktree, ".deepreview", "artifacts")
	if err := mkdirAllFromRoot(deliveryWorktree, filepath.Join(".deepreview", "artifacts")); err != nil {
		return DeliveryResult{}, err
	}
	resultWorktreePath := filepath.Join(deliveryArtifactsDir, "delivery-result.json")
	resultPath := filepath.Join(deliveryDir, "delivery-result.json")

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
		"ROUND_SUMMARY_PATHS": markdownBulletList(summaries),
		"CHANGED_FILES":       markdownBulletList(changedFiles),
		"OUTPUT_RESULT_PATH":  filepath.ToSlash(resultWorktreePath),
	}
	prompt, err := RenderTemplate(templateText, variables)
	if err != nil {
		return DeliveryResult{}, err
	}

	logPrefix := filepath.Join(deliveryDir, "deliver")
	_, err = func() (CodexRunResult, error) {
		result, err := o.runPromptWithHeartbeat(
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
		return result, err
	}()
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
	publishRef, pushRefspec, commitsBranch, err := o.resolvePreparedDeliveryRef(candidateBranch)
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
	pushRefspec, err = PublicationRefspec(o.config.GitBin, reviewedHead, commitsBranch)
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

func basePRTitleFromChanges(changedFiles []string) string {
	if len(changedFiles) == 0 {
		return "deepreview: review updates"
	}
	type pair struct {
		area  string
		count int
	}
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
	if len(counts) == 0 {
		return "deepreview: review updates"
	}
	areas := make([]pair, 0, len(counts))
	for area, count := range counts {
		areas = append(areas, pair{area: area, count: count})
	}
	sort.Slice(areas, func(i, j int) bool {
		if areas[i].count == areas[j].count {
			return areas[i].area < areas[j].area
		}
		return areas[i].count > areas[j].count
	})
	top := sanitizePublicText(strings.TrimSpace(areas[0].area))
	totalFiles := len(seenFiles)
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
	if len(changedFiles) == 0 {
		return "none"
	}
	counts := map[string]int{}
	for _, path := range changedFiles {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		area := "repo root"
		if idx := strings.Index(path, "/"); idx > 0 {
			area = path[:idx]
		}
		counts[area]++
	}
	type pair struct {
		area  string
		count int
	}
	pairs := make([]pair, 0, len(counts))
	for area, count := range counts {
		pairs = append(pairs, pair{area: area, count: count})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].count == pairs[j].count {
			return pairs[i].area < pairs[j].area
		}
		return pairs[i].count > pairs[j].count
	})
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
	health, healthErr := collectRunHealth(o.runRoot, o.config.RunID, delivery.Mode)
	if healthErr != nil {
		lines = append(lines, "- health diagnostic: `run health collection was incomplete`")
	}
	lines = append(lines,
		"",
		"## run health",
		fmt.Sprintf("- artifact: `%s`", runHealthMDName),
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

func escapeBranchForURL(branch string) string {
	escaped := url.PathEscape(branch)
	return strings.ReplaceAll(escaped, "%2F", "/")
}

func sanitizePublicText(text string) string {
	sanitized := text
	for _, pattern := range allSecretRiskyPatterns() {
		sanitized = pattern.ReplaceAllString(sanitized, "[redacted-secret]")
	}
	for _, pattern := range privatePathPatterns {
		sanitized = pattern.ReplaceAllString(sanitized, "[redacted-path]")
	}
	for _, pattern := range personalRiskyPatterns {
		sanitized = pattern.ReplaceAllString(sanitized, "[redacted-personal]")
	}
	sanitized = emailPattern.ReplaceAllStringFunc(sanitized, func(match string) string {
		if isAllowedPlaceholderEmail(match) {
			return match
		}
		return "[redacted-email]"
	})
	return sanitized
}

func isAllowedPlaceholderEmail(email string) bool {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(email)), "@")
	if len(parts) != 2 {
		return false
	}
	domain := strings.TrimSpace(parts[1])
	if domain == "" {
		return false
	}
	if _, ok := allowedPlaceholderEmailDomains[domain]; ok {
		return true
	}
	return strings.HasSuffix(domain, ".example.com") || strings.HasSuffix(domain, ".example.org") || strings.HasSuffix(domain, ".example.net")
}

func containsDisallowedEmail(text string) bool {
	matches := emailPattern.FindAllString(text, -1)
	for _, match := range matches {
		if !isAllowedPlaceholderEmail(match) {
			return true
		}
	}
	return false
}

func textHasDisallowedSensitivePattern(text string) bool {
	return containsDisallowedEmail(text) || textHasNonEmailSensitivePattern(text)
}

func textHasNonEmailSensitivePattern(text string) bool {
	for _, pattern := range allSecretRiskyPatterns() {
		if pattern.MatchString(text) {
			return true
		}
	}
	for _, pattern := range privatePathPatterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	for _, pattern := range personalRiskyPatterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

func assertPublicTextSafe(text, surface string) error {
	if textHasDisallowedSensitivePattern(text) {
		return NewDeepReviewError("privacy guard blocked %s: disallowed sensitive content remained after sanitization", surface)
	}
	return nil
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

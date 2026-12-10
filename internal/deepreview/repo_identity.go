package deepreview

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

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

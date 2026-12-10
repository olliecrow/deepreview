package deepreview

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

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

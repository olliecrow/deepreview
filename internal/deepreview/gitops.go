package deepreview

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var (
	managedRepoLocksMu sync.Mutex
	managedRepoLocks   = map[string]*sync.Mutex{}
)

func lockManagedRepo(path string) func() {
	key := canonicalManagedRepoLockKey(path)
	managedRepoLocksMu.Lock()
	mu, ok := managedRepoLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		managedRepoLocks[key] = mu
	}
	managedRepoLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}
func canonicalManagedRepoLockKey(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := resolvePathWithParentSymlinks(cleaned); err == nil && resolved != "" {
		return resolved
	}
	if abs, err := filepath.Abs(cleaned); err == nil && abs != "" {
		return abs
	}
	return cleaned
}

var sanitizeSegmentRe = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)
var filesystemSafeKeyRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
var fullGitSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

func SanitizeSegment(text string) string {
	sanitized := sanitizeSegmentRe.ReplaceAllString(text, "-")
	sanitized = strings.Trim(sanitized, "-/")
	if sanitized == "" {
		return "value"
	}
	return sanitized
}
func FilesystemSafeKey(text string) string {
	const maxLabelLen = 48

	label := filesystemSafeKeyRe.ReplaceAllString(text, "-")
	label = strings.Trim(label, "-.")
	if label == "" {
		label = "value"
	}
	if len(label) > maxLabelLen {
		label = strings.TrimRight(label[:maxLabelLen], "-.")
		if label == "" {
			label = "value"
		}
	}
	sum := sha256.Sum256([]byte(text))
	return label + "-" + hex.EncodeToString(sum[:8])
}
func Git(repoPath, gitBin string, check bool, args ...string) (string, error) {
	command := append([]string{gitBin}, args...)
	completed, err := RunCommand(command, repoPath, "", check, 0)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(completed.Stdout), nil
}
func gitRawStdout(repoPath, gitBin string, args ...string) (string, error) {
	command := make([]string, 0, 1+len(args))
	command = append(command, gitBin)
	command = append(command, args...)
	completed, err := RunCommand(command, repoPath, "", true, 0)
	if err != nil {
		return "", err
	}
	return completed.Stdout, nil
}
func managedPreparationArgs(gitBin string, args ...string) []string {
	command := []string{
		gitBin,
		"-c", "core.hooksPath=/dev/null",
		"-c", "filter.lfs.required=false",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.clean=",
		"-c", "filter.lfs.process=",
	}
	return append(command, args...)
}
func CloneFresh(repoPath, cloneSource, gitBin string) error {
	if err := validatePublicationLocator(cloneSource); err != nil {
		return err
	}
	if _, err := os.Lstat(repoPath); err == nil {
		if err := removeAllForceWritable(repoPath); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := mkdirPrivate(filepath.Dir(repoPath)); err != nil {
		return err
	}
	if _, err := RunCommand(managedPreparationArgs(gitBin, "clone", "--", cloneSource, repoPath), "", "", true, 0); err != nil {
		return err
	}

	return chmodOwnedDirectory(repoPath)
}
func ResolveDefaultBranch(repoPath, gitBin string) (string, error) {
	if ref, err := Git(repoPath, gitBin, true, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if strings.HasPrefix(ref, "origin/") {
			parts := strings.SplitN(ref, "/", 2)
			if len(parts) == 2 {
				return parts[1], nil
			}
		}
	}

	for _, candidate := range []string{"main", "master"} {
		exists, err := remoteRefExists(repoPath, gitBin, "refs/remotes/origin/"+candidate)
		if err != nil {
			return "", err
		}
		if exists {
			return candidate, nil
		}
	}
	return "", NewDeepReviewError("unable to resolve default branch from origin/HEAD")
}
func remoteRefExists(repoPath, gitBin, ref string) (bool, error) {
	completed, err := RunCommand([]string{gitBin, "-C", repoPath, "rev-parse", "--verify", "--quiet", ref}, "", "", false, 0)
	if err != nil {
		return false, err
	}
	return completed.ReturnCode == 0 && strings.TrimSpace(completed.Stdout) != "", nil
}
func RequireRemoteBranch(repoPath, gitBin, branch string) (string, error) {
	ref := "origin/" + branch
	sha, err := Git(repoPath, gitBin, true, "rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", NewDeepReviewError("remote branch not found: %s", ref)
	}
	return sha, nil
}
func CreateBranchAtRef(repoPath, gitBin, branch, ref string) error {
	_, err := RunCommand([]string{gitBin, "-C", repoPath, "branch", "--", branch, ref}, "", "", true, 0)
	return err
}
func FastForwardBranch(repoPath, gitBin, branch, ref string) error {
	current, err := RevParse(repoPath, gitBin, branch)
	if err != nil {
		return err
	}
	forward, err := RefContainsCommit(repoPath, gitBin, current, ref)
	if err != nil {
		return err
	}
	if !forward {
		return NewDeepReviewError("branch %s cannot advance to non-descendant ref %s", branch, ref)
	}
	_, err = RunCommand(
		[]string{gitBin, "-C", repoPath, "update-ref", "refs/heads/" + branch, ref, current},
		"",
		"",
		true,
		0,
	)
	return err
}
func RevParse(repoPath, gitBin, ref string) (string, error) {
	return Git(repoPath, gitBin, true, "rev-parse", "--verify", ref)
}
func RefContainsCommit(repoPath, gitBin, ancestorRef, descendantRef string) (bool, error) {
	ancestorSHA := strings.TrimSpace(ancestorRef)
	if parsed, err := RevParse(repoPath, gitBin, ancestorRef); err == nil {
		ancestorSHA = parsed
	}
	mergeBase, err := Git(repoPath, gitBin, true, "merge-base", "--", ancestorSHA, descendantRef)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(mergeBase) == strings.TrimSpace(ancestorSHA), nil
}
func HasUncommittedChanges(repoPath, gitBin string) (bool, error) {
	status, err := Git(repoPath, gitBin, true, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(status) != "", nil
}

// publicationDiff fixes the output format and inspects raw blobs regardless of
// attributes, external drivers, or user diff configuration. Paths after "--"
// are literal, so a name like ":/README.md" or "*.md" is not pathspec magic.
func publicationDiff(repoPath, gitBin string, args ...string) (string, error) {
	command := []string{
		"--literal-pathspecs",
		"-c", "core.quotePath=false",
		"diff", "--text", "--no-textconv", "--no-ext-diff",
		"--no-color", "--no-renames", "--no-relative", "--word-diff=none",
		"--ignore-submodules=none", "--output-indicator-new=+",
		"--output-indicator-old=-", "--output-indicator-context= ",
	}
	return gitRawStdout(repoPath, gitBin, append(command, args...)...)
}

type changedFileStatus struct {
	Path   string
	Status string
}

func listChangedFileStatuses(repoPath, gitBin, baseRef, headRef string) ([]changedFileStatus, error) {
	out, err := publicationDiff(
		repoPath,
		gitBin,
		"-z",
		"--name-status",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
	)
	if err != nil {
		return nil, err
	}
	return parseNulDiffNameStatuses(out)
}
func ListChangedFiles(repoPath, gitBin, baseRef, headRef string) ([]string, error) {
	entries, err := listChangedFileStatuses(repoPath, gitBin, baseRef, headRef)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths, nil
}

// parseNulDiffNameStatus reads `git diff -z --name-status`.
// Rename and copy records contain the old path and then the new path.
func parseNulDiffNameStatus(raw string) ([]string, error) {
	entries, err := parseNulDiffNameStatuses(raw)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths, nil
}
func parseNulDiffNameStatuses(raw string) ([]changedFileStatus, error) {
	if raw == "" {
		return nil, nil
	}
	if !strings.HasSuffix(raw, "\x00") {
		return nil, NewDeepReviewError("git diff path record is truncated")
	}
	fields := strings.Split(raw[:len(raw)-1], "\x00")
	entries := make([]changedFileStatus, 0, len(fields)/2)
	for i := 0; i < len(fields); {
		status := fields[i]
		if status == "" {
			return nil, NewDeepReviewError("git diff path record is truncated")
		}
		pathCount := 1
		switch status[0] {
		case 'R', 'C':
			pathCount = 2
		}
		if i+pathCount >= len(fields) {
			return nil, NewDeepReviewError("git diff path record is truncated")
		}
		for n := 1; n <= pathCount; n++ {
			path := fields[i+n]
			if path == "" {
				return nil, NewDeepReviewError("git diff path record is truncated")
			}
			entryStatus := status
			if pathCount == 2 && n == 1 {
				entryStatus = "D"
			}
			entries = append(entries, changedFileStatus{Path: path, Status: entryStatus})
		}
		i += 1 + pathCount
	}
	return entries, nil
}
func ChangedFileStatusBetweenRefs(repoPath, gitBin, baseRef, headRef, relPath string) (string, error) {
	out, err := publicationDiff(
		repoPath,
		gitBin,
		"--name-status",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
		relPath,
	)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		return fields[0], nil
	}
	return "", nil
}
func FileContentAtRef(repoPath, gitBin, ref, relPath string) ([]byte, error) {
	completed, err := RunCommand(
		[]string{gitBin, "-C", repoPath, "show", ref + ":" + relPath},
		"",
		"",
		false,
		0,
	)
	if err != nil {
		return nil, err
	}
	if completed.ReturnCode != 0 {
		return nil, NewDeepReviewError("unable to read %s at %s", relPath, ref)
	}
	return []byte(completed.Stdout), nil
}
func AddedLinesBetweenRefs(repoPath, gitBin, baseRef, headRef, relPath string) ([]string, error) {
	out, err := publicationDiff(
		repoPath,
		gitBin,
		"--unified=0",
		"--end-of-options",
		baseRef+".."+headRef,
		"--",
		relPath,
	)
	if err != nil {
		return nil, err
	}

	var added []string
	inHunk := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case inHunk && strings.HasPrefix(line, "+"):
			added = append(added, line[1:])
		}
	}
	return added, nil
}

type parsedDiffSection struct {
	AddedLines []string
	HasNUL     bool
	IsBinary   bool
}

func parseUnifiedCommitDiff(raw string, knownPaths map[string]struct{}) map[string]*parsedDiffSection {
	sections := make(map[string]*parsedDiffSection, len(knownPaths))
	var current *parsedDiffSection
	currentPath := ""
	inHunk := false

	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			current = nil
			currentPath = ""
			inHunk = false
			continue
		}
		if !inHunk {
			if strings.HasPrefix(line, "+++ b/") {
				candidate := strings.TrimPrefix(line, "+++ b/")
				if _, ok := knownPaths[candidate]; !ok {
					if trimmed := strings.TrimSuffix(candidate, "\t"); trimmed != candidate {
						if _, ok2 := knownPaths[trimmed]; ok2 {
							candidate = trimmed
						}
					}
				}
				if _, ok := knownPaths[candidate]; ok {
					currentPath = candidate
					current = &parsedDiffSection{}
					sections[currentPath] = current
				}
				continue
			}
			if strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch" {
				if current != nil {
					current.IsBinary = true
				}
				continue
			}
			if strings.HasPrefix(line, "@@ ") {
				inHunk = true
				continue
			}
			continue
		}
		if current != nil && strings.HasPrefix(line, "+") {
			added := line[1:]
			if strings.ContainsRune(added, 0) {
				current.HasNUL = true
			}
			current.AddedLines = append(current.AddedLines, added)
		}
	}
	return sections
}

type blobBatchSpec struct {
	Ref  string
	Path string
}

func streamBlobsBatch(
	parent context.Context,
	repoPath, gitBin string,
	specs []blobBatchSpec,
	onBlob func(index int, content []byte) error,
) error {
	if len(specs) == 0 {
		return nil
	}
	if parent == nil {
		parent = context.Background()
	}
	timeout := defaultCommandTimeout
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	defer cancel()

	cmd := exec.CommandContext(ctx, gitBin, "-C", repoPath, "cat-file", "--batch")
	configureCommandForManagedCancellation(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderrWriter := newStreamCaptureWriter(false)
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return commandContextError(ctx.Err(), cmd.Args, timeout, CompletedProcess{})
		}
		return err
	}
	if session := processSessionFromContext(ctx); session != nil {
		session.register(cmd)
		defer session.unregister(cmd)
	} else {
		registerActiveCommand(cmd)
		defer unregisterActiveCommand(cmd)
	}

	writeDone := make(chan error, 1)
	go func() {
		bw := bufio.NewWriter(stdin)
		var writeErr error
		for _, spec := range specs {
			if _, err := bw.WriteString(spec.Ref + ":" + spec.Path + "\n"); err != nil {
				writeErr = err
				break
			}
		}
		if writeErr == nil {
			writeErr = bw.Flush()
		}
		if closeErr := stdin.Close(); writeErr == nil {
			writeErr = closeErr
		}
		writeDone <- writeErr
	}()

	reader := bufio.NewReader(stdout)
	var processErr error
	for idx, spec := range specs {
		headerLine, err := reader.ReadString('\n')
		if err != nil {
			processErr = NewDeepReviewError("unable to read %s at %s", spec.Path, spec.Ref)
			break
		}
		header := strings.TrimRight(headerLine, "\r\n")
		if strings.HasSuffix(header, " missing") || strings.HasSuffix(header, " ambiguous") {
			processErr = NewDeepReviewError("unable to read %s at %s", spec.Path, spec.Ref)
			break
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			processErr = NewDeepReviewError("unable to read %s at %s", spec.Path, spec.Ref)
			break
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > int64(maxRetainedCommandOutput) {
			processErr = NewDeepReviewError("blob exceeds %d bytes: %s", maxRetainedCommandOutput, spec.Path)
			break
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(reader, buf); err != nil {
			processErr = NewDeepReviewError("unable to read %s at %s", spec.Path, spec.Ref)
			break
		}
		nl, err := reader.ReadByte()
		if err != nil || nl != '\n' {
			processErr = NewDeepReviewError("unable to read %s at %s", spec.Path, spec.Ref)
			break
		}
		if err := onBlob(idx, buf); err != nil {
			processErr = err
			break
		}
	}

	if processErr != nil {
		cancel()
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	writeErr := <-writeDone

	if processErr != nil {
		return processErr
	}
	if ctx.Err() != nil {
		return commandContextError(ctx.Err(), cmd.Args, timeout, CompletedProcess{Stderr: stderrWriter.String()})
	}
	if writeErr != nil {
		return writeErr
	}
	if waitErr != nil {
		return NewDeepReviewError("git cat-file --batch failed: %s", firstNonEmptyLine(stderrWriter.String()))
	}
	return nil
}
func PushRefspec(repoPath, gitBin, refspec string) error {
	_, err := RunCommand([]string{gitBin, "-C", repoPath, "push", "--no-follow-tags", "--recurse-submodules=no", "origin", refspec}, "", "", true, 0)
	return err
}
func PublicationRefspec(gitBin, commitSHA, branch string) (string, error) {
	sha := strings.ToLower(strings.TrimSpace(commitSHA))
	if !fullGitSHARe.MatchString(sha) {
		return "", NewDeepReviewError("publication commit must be a full 40-character SHA")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, ":") {
		return "", NewDeepReviewError("publication branch is not a valid ref")
	}
	ref := "refs/heads/" + branch
	if _, err := RunCommand([]string{gitBin, "check-ref-format", ref}, "", "", true, 0); err != nil {
		return "", wrapDeepReviewErrorCause(err, "publication branch is not a valid ref")
	}
	return sha + ":" + ref, nil
}
func PushVerifiedRef(repoPath, gitBin, commitSHA, branch string) (string, error) {
	sha := strings.ToLower(strings.TrimSpace(commitSHA))
	refspec, err := PublicationRefspec(gitBin, sha, branch)
	if err != nil {
		return "", err
	}
	if err := PushRefspec(repoPath, gitBin, refspec); err != nil {
		return "", err
	}
	if err := requireRemoteBranchSHA(repoPath, gitBin, branch, sha); err != nil {
		return "", err
	}
	return refspec, nil
}
func requireRemoteBranchSHA(repoPath, gitBin, branch, want string) error {
	got, err := remoteBranchSHA(repoPath, gitBin, branch)
	if err != nil {
		return err
	}
	if got != strings.ToLower(strings.TrimSpace(want)) {
		return NewDeepReviewError("remote ref %s does not match the reviewed commit after publication", "refs/heads/"+branch)
	}
	return nil
}
func remoteBranchSHA(repoPath, gitBin, branch string) (string, error) {
	ref := "refs/heads/" + branch
	completed, err := RunCommand([]string{gitBin, "-C", repoPath, "ls-remote", "--exit-code", "--", "origin", ref}, "", "", true, 0)
	if err != nil {
		return "", wrapDeepReviewErrorCause(err, "publication could not confirm remote ref %s", ref)
	}
	for _, line := range strings.Split(completed.Stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", NewDeepReviewError("publication could not confirm remote ref %s", ref)
}
func DryRunPushRefspec(repoPath, gitBin, refspec string) error {
	_, err := RunCommand([]string{gitBin, "-C", repoPath, "push", "--dry-run", "--no-follow-tags", "--recurse-submodules=no", "origin", refspec}, "", "", true, 0)
	return err
}

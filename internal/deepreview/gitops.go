package deepreview

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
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

var worktreeOperationalExcludePatterns = []string{
	".deepreview/",
	".tmp/deepreview/",
	".tmp/go-build-cache/",
	".tmp/",
	".codex/",
	".claude/",
	".cache/",
	".pytest_cache/",
	".mypy_cache/",
	".ruff_cache/",
	".tox/",
	".nox/",
}

const (
	operationalExcludeBlockStart = "# deepreview operational artifacts: begin"
	operationalExcludeBlockEnd   = "# deepreview operational artifacts: end"
	worktreeCleanupBudget        = 15 * time.Second
	worktreeGitCommandTimeout    = 5 * time.Second
)

// worktreeNotOwnedError means the path is not a linked worktree of the
// repository. Cleanup must not delete it and must not retry.
type worktreeNotOwnedError struct {
	message string
}

func (e *worktreeNotOwnedError) Error() string {
	return e.message
}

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

func RefTree(repoPath, gitBin, ref string) (string, error) {
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef == "" {
		return "", NewDeepReviewError("tree ref is required")
	}
	return Git(repoPath, gitBin, true, "rev-parse", "--verify", trimmedRef+"^{tree}")
}

func RefsHaveSameTree(repoPath, gitBin, leftRef, rightRef string) (bool, error) {
	leftTree, err := RefTree(repoPath, gitBin, leftRef)
	if err != nil {
		return false, err
	}
	rightTree, err := RefTree(repoPath, gitBin, rightRef)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(leftTree) == strings.TrimSpace(rightTree), nil
}

func ensureWorktreeParent(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return mkdirPrivate(path)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, statErr := os.Stat(path)
		if statErr != nil {
			return statErr
		}
		if !target.IsDir() {
			return errors.New("worktree parent is not a directory")
		}
		return nil
	}
	if !info.IsDir() {
		return errors.New("worktree parent is not a directory")
	}
	return nil
}

func AddDetachedWorktree(repoPath, gitBin, worktreePath, ref string) error {
	return addDetachedWorktreeContext(currentRunCommandContext(), repoPath, gitBin, worktreePath, ref)
}

func addDetachedWorktreeContext(ctx context.Context, repoPath, gitBin, worktreePath, ref string) error {
	unlock := lockManagedRepo(repoPath)
	defer unlock()
	if err := ensureWorktreeParent(filepath.Dir(worktreePath)); err != nil {
		return err
	}
	_, err := RunCommandContext(ctx, managedPreparationArgs(gitBin, "-C", repoPath, "worktree", "add", "--detach", "--", worktreePath, ref), "", "", true, 0)
	if err != nil {
		return errors.Join(err, removeFailedWorktreeAddUnlocked(repoPath, gitBin, worktreePath))
	}
	return nil
}

func removeFailedWorktreeAddUnlocked(repoPath, gitBin, worktreePath string) error {
	info, err := os.Lstat(worktreePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return NewDeepReviewError("refusing to remove symlink left by worktree add: %s", worktreePath)
	}
	if ownedErr := assertOwnedLinkedWorktree(repoPath, worktreePath); ownedErr == nil {
		ctx, cancel := context.WithTimeout(context.Background(), worktreeCleanupBudget)
		defer cancel()
		return removeWorktreeWithContextUnlocked(ctx, repoPath, gitBin, worktreePath)
	}
	if !info.IsDir() {
		return nil
	}
	entries, readErr := os.ReadDir(worktreePath)
	if readErr != nil {
		return readErr
	}
	if len(entries) == 0 {
		return os.Remove(worktreePath)
	}
	return nil
}

// RemoveWorktree deletes one linked worktree of repoPath.
// It uses its own 15-second context, not the canceled run context.
// Each git command stops after 5 seconds. A path is deleted only when its
// gitdir is inside that repository's .git/worktrees directory and points
// back at the same path. A missing directory still prunes the registration.
func RemoveWorktree(repoPath, gitBin, worktreePath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeCleanupBudget)
	defer cancel()
	return removeWorktreeWithContext(ctx, repoPath, gitBin, worktreePath)
}

func removeWorktreeWithContext(ctx context.Context, repoPath, gitBin, worktreePath string) error {
	unlock := lockManagedRepo(repoPath)
	defer unlock()
	return removeWorktreeWithContextUnlocked(ctx, repoPath, gitBin, worktreePath)
}

func removeWorktreeWithContextUnlocked(ctx context.Context, repoPath, gitBin, worktreePath string) error {
	repoPath = filepath.Clean(repoPath)
	worktreePath = filepath.Clean(worktreePath)
	if err := refuseUnsafeCleanupPath(repoPath, worktreePath); err != nil {
		return err
	}
	gitDir, err := repositoryGitDirectory(repoPath)
	if err != nil {
		return err
	}
	return removeLinkedWorktree(ctx, repoPath, gitDir, gitBin, worktreePath)
}

func removeWorktrees(repoPath, gitBin string, paths []string) error {
	var joined error
	for _, path := range paths {
		joined = errors.Join(joined, RemoveWorktree(repoPath, gitBin, path))
	}
	return joined
}

func removeLinkedWorktree(ctx context.Context, repoPath, gitDir, gitBin, worktreePath string) error {
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return cleanupFailure(worktreePath, lastErr, err)
		}
		info, statErr := os.Lstat(worktreePath)
		missing := false
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				lastErr = statErr
				if !waitForCleanupRetry(ctx) {
					return cleanupFailure(worktreePath, lastErr, ctx.Err())
				}
				continue
			}
			missing = true
		} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return &worktreeNotOwnedError{message: "refusing to clean a path that is not a worktree directory: " + worktreePath}
		} else if err := assertOwnedLinkedWorktree(repoPath, worktreePath); err != nil {
			return err
		} else {
			removeErr := runBoundedGit(ctx, managedPreparationArgs(gitBin, "--git-dir", gitDir, "worktree", "remove", "--force", "--", worktreePath)...)
			if removeErr != nil {
				lastErr = removeErr
			}
			if err := forceRemoveOwnedPath(ctx, worktreePath); err != nil {
				lastErr = err
			}
		}
		pruneErr := runBoundedGit(ctx, managedPreparationArgs(gitBin, "--git-dir", gitDir, "worktree", "prune", "--expire", "now")...)
		if pruneErr != nil {
			lastErr = pruneErr
		}
		if _, err := os.Lstat(worktreePath); err == nil {
			lastErr = NewDeepReviewError("worktree path still exists after cleanup: %s", worktreePath)
		} else if !os.IsNotExist(err) {
			lastErr = err
		} else if registered, regErr := worktreeRegistrationExists(ctx, gitDir, gitBin, worktreePath); regErr != nil {
			lastErr = regErr
		} else if registered {
			lastErr = NewDeepReviewError("worktree registration still exists after cleanup: %s", worktreePath)
		} else if missing || lastErr == nil || pruneErr == nil {
			return nil
		}
		if !waitForCleanupRetry(ctx) {
			return cleanupFailure(worktreePath, lastErr, ctx.Err())
		}
	}
}

func cleanupFailure(worktreePath string, lastErr, ctxErr error) error {
	residual := NewDeepReviewError("worktree cleanup failed for %s", worktreePath)
	if ctxErr != nil {
		residual = wrapDeepReviewErrorCause(ctxErr, "worktree cleanup timed out for %s", worktreePath)
	}
	return errors.Join(residual, lastErr)
}

func waitForCleanupRetry(ctx context.Context) bool {
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func runBoundedGit(ctx context.Context, command ...string) error {
	timeout := worktreeGitCommandTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		return NewDeepReviewError("worktree cleanup timed out: %s", strings.Join(command, " "))
	}
	_, err := RunCommandContext(ctx, command, "", "", true, timeout)
	return err
}

func worktreeRegistrationExists(ctx context.Context, gitDir, gitBin, worktreePath string) (bool, error) {
	timeout := worktreeGitCommandTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		return false, NewDeepReviewError("worktree cleanup timed out before registration check: %s", worktreePath)
	}
	completed, err := RunCommandContext(ctx, managedPreparationArgs(gitBin, "--git-dir", gitDir, "worktree", "list", "--porcelain"), "", "", true, timeout)
	if err != nil {
		return false, err
	}
	want := filepath.Clean(worktreePath)
	for _, line := range strings.Split(completed.Stdout, "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		if samePathAfterSymlinks(strings.TrimPrefix(line, "worktree "), want) {
			return true, nil
		}
	}
	return false, nil
}

func refuseUnsafeCleanupPath(repoPath, worktreePath string) error {
	if worktreePath == "" || worktreePath == "." || worktreePath == string(filepath.Separator) {
		return &worktreeNotOwnedError{message: "refusing to clean an unsafe worktree path"}
	}
	if repoPath == "" || repoPath == "." || repoPath == string(filepath.Separator) {
		return &worktreeNotOwnedError{message: "refusing to clean a worktree without a repository path"}
	}
	if worktreePath == repoPath || pathIsWithinDir(worktreePath, repoPath) || pathIsWithinDir(repoPath, worktreePath) {
		return &worktreeNotOwnedError{message: "refusing to clean the repository checkout: " + worktreePath}
	}
	return nil
}

func repositoryGitDirectory(repoPath string) (string, error) {
	gitPath := filepath.Join(repoPath, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", &worktreeNotOwnedError{message: "refusing to follow a symlink .git entry: " + gitPath}
	}
	if info.IsDir() {
		return gitPath, nil
	}
	if !info.Mode().IsRegular() {
		return "", &worktreeNotOwnedError{message: "unsupported .git entry: " + gitPath}
	}
	raw, err := os.ReadFile(gitPath)
	if err != nil {
		return "", err
	}
	pointer, err := parseGitdirPointer(string(raw))
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(repoPath, pointer)
	}
	return filepath.Clean(pointer), nil
}

func assertOwnedLinkedWorktree(repoPath, worktreePath string) error {
	if err := refuseUnsafeCleanupPath(repoPath, worktreePath); err != nil {
		return err
	}
	repoGit, err := repositoryGitDirectory(repoPath)
	if err != nil {
		return err
	}
	meta, err := linkedWorktreeMetadataDir(worktreePath)
	if err != nil {
		return err
	}
	worktreesRoot := filepath.Join(repoGit, "worktrees")
	resolvedMeta, err := filepath.EvalSymlinks(meta)
	if err != nil {
		return err
	}
	resolvedRoot, err := filepath.EvalSymlinks(worktreesRoot)
	if err != nil {
		return err
	}
	if !pathIsWithinDir(resolvedRoot, resolvedMeta) {
		return &worktreeNotOwnedError{message: "worktree gitdir resolves outside the repository worktrees directory: " + worktreePath}
	}
	backRaw, err := os.ReadFile(filepath.Join(meta, "gitdir"))
	if err != nil {
		return &worktreeNotOwnedError{message: "worktree metadata is missing its gitdir back-pointer: " + worktreePath}
	}
	backPath := strings.TrimSpace(string(backRaw))
	if !filepath.IsAbs(backPath) {
		backPath = filepath.Join(meta, backPath)
	}
	if !samePathAfterSymlinks(backPath, filepath.Join(worktreePath, ".git")) {
		return &worktreeNotOwnedError{message: "worktree gitdir does not point back at the worktree: " + worktreePath}
	}
	commonRaw, err := os.ReadFile(filepath.Join(meta, "commondir"))
	if err != nil {
		return &worktreeNotOwnedError{message: "worktree metadata is missing commondir: " + worktreePath}
	}
	common := strings.TrimSpace(string(commonRaw))
	if !filepath.IsAbs(common) {
		common = filepath.Join(meta, common)
	}
	common = filepath.Clean(common)
	if common != filepath.Clean(repoGit) {
		resolvedCommon, commonErr := filepath.EvalSymlinks(common)
		resolvedRepo, repoErr := filepath.EvalSymlinks(repoGit)
		if commonErr != nil || repoErr != nil || resolvedCommon != resolvedRepo {
			return &worktreeNotOwnedError{message: "worktree commondir does not match the repository: " + worktreePath}
		}
	}
	return nil
}

func linkedWorktreeMetadataDir(worktreePath string) (string, error) {
	info, err := os.Lstat(worktreePath)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", &worktreeNotOwnedError{message: "refusing to clean a path that is not a worktree directory: " + worktreePath}
	}
	gitFile := filepath.Join(worktreePath, ".git")
	gitInfo, err := os.Lstat(gitFile)
	if err != nil {
		return "", &worktreeNotOwnedError{message: "path is not a linked worktree: " + worktreePath}
	}
	if gitInfo.Mode()&os.ModeSymlink != 0 || !gitInfo.Mode().IsRegular() {
		return "", &worktreeNotOwnedError{message: "refusing to clean a worktree whose .git entry is not a regular file: " + worktreePath}
	}
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		return "", err
	}
	pointer, err := parseGitdirPointer(string(raw))
	if err != nil {
		return "", &worktreeNotOwnedError{message: "path is not a linked worktree: " + worktreePath}
	}
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(worktreePath, pointer)
	}
	return filepath.Clean(pointer), nil
}

func parseGitdirPointer(text string) (string, error) {
	line := strings.TrimSpace(text)
	if index := strings.IndexByte(line, '\n'); index >= 0 {
		line = strings.TrimSpace(line[:index])
	}
	const prefix = "gitdir:"
	if !strings.HasPrefix(line, prefix) {
		return "", NewDeepReviewError("missing gitdir pointer")
	}
	pointer := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if pointer == "" {
		return "", NewDeepReviewError("empty gitdir pointer")
	}
	return pointer, nil
}

func discoverWorktreeRepository(worktreePath string) (string, error) {
	meta, err := linkedWorktreeMetadataDir(worktreePath)
	if err != nil {
		return "", err
	}
	worktreesDir := filepath.Dir(meta)
	if filepath.Base(worktreesDir) != "worktrees" {
		return "", &worktreeNotOwnedError{message: "worktree gitdir is not inside a worktrees directory: " + worktreePath}
	}
	gitDir := filepath.Dir(worktreesDir)
	if filepath.Base(gitDir) != ".git" {
		return "", &worktreeNotOwnedError{message: "worktree gitdir is not inside a repository .git directory: " + worktreePath}
	}
	repoPath := filepath.Dir(gitDir)
	if err := assertOwnedLinkedWorktree(repoPath, worktreePath); err != nil {
		return "", err
	}
	return repoPath, nil
}

func samePathAfterSymlinks(left, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if left == right {
		return true
	}
	resolvedLeft, leftErr := resolvePathWithParentSymlinks(left)
	resolvedRight, rightErr := resolvePathWithParentSymlinks(right)
	return leftErr == nil && rightErr == nil && resolvedLeft == resolvedRight
}

func resolvePathWithParentSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolvedParent, parentErr := filepath.EvalSymlinks(parent)
	if parentErr != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

func pathIsWithinDir(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func forceRemoveOwnedPath(ctx context.Context, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return NewDeepReviewError("refusing to remove symlink worktree path: %s", path)
	}
	return removeTreeContext(ctx, path)
}

// removeTreeContext deletes root and everything below it without following
// symlinks. It makes each directory user-writable before reading it and
// stops when ctx ends, so a large or slow tree cannot outlast the cleanup
// budget.
func removeTreeContext(ctx context.Context, root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			if info, err := entry.Info(); err == nil {
				_ = os.Chmod(path, info.Mode().Perm()|0o700)
			}
			dirs = append(dirs, path)
			return nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func EnsureWorktreeOperationalExcludes(repoPath, gitBin string) error {
	return ensureWorktreeOperationalExcludesForRef(repoPath, gitBin, "")
}

func ensureWorktreeOperationalExcludesForRef(repoPath, gitBin, ref string) error {
	excludePath, err := Git(repoPath, gitBin, true, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	excludePath = resolveGitPath(repoPath, excludePath)
	unlock := lockManagedRepo(excludePath)
	defer unlock()

	existingBytes, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existing := string(existingBytes)
	patterns, err := managedOperationalExcludePatternsForRef(repoPath, gitBin, ref)
	if err != nil {
		return err
	}
	blockLines := []string{operationalExcludeBlockStart}
	blockLines = append(blockLines, patterns...)
	blockLines = append(blockLines, operationalExcludeBlockEnd)
	block := strings.Join(blockLines, "\n") + "\n"
	updated := upsertManagedExcludeBlock(existing, block)
	if updated == existing {
		return nil
	}
	return writeFileAtomicWithMode(excludePath, []byte(updated), 0o644)
}

func writeFileAtomicWithMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func resolveGitPath(repoPath, gitPath string) string {
	if filepath.IsAbs(gitPath) {
		return gitPath
	}
	return filepath.Join(repoPath, filepath.FromSlash(gitPath))
}

func managedOperationalExcludePatterns(repoPath, gitBin string) ([]string, error) {
	return managedOperationalExcludePatternsForRef(repoPath, gitBin, "")
}

func managedOperationalExcludePatternsForRef(repoPath, gitBin, ref string) ([]string, error) {
	checkRoots := make([]string, 0, len(worktreeOperationalExcludePatterns))
	for _, pattern := range worktreeOperationalExcludePatterns {
		relPath := strings.TrimSuffix(pattern, "/")
		if relPath == "" || relPath == ".deepreview" || relPath == ".tmp/deepreview" {
			continue
		}
		checkRoots = append(checkRoots, relPath)
	}
	tracked, err := repoTrackedRootsForRef(repoPath, gitBin, ref, checkRoots)
	if err != nil {
		return nil, err
	}
	patterns := make([]string, 0, len(worktreeOperationalExcludePatterns))
	for _, pattern := range worktreeOperationalExcludePatterns {
		relPath := strings.TrimSuffix(pattern, "/")
		if relPath == "" {
			continue
		}
		if relPath == ".deepreview" || relPath == ".tmp/deepreview" {
			patterns = append(patterns, pattern)
			continue
		}
		if tracked[relPath] {
			continue
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func upsertManagedExcludeBlock(existing, block string) string {
	start := strings.Index(existing, operationalExcludeBlockStart)
	if start >= 0 {
		end := strings.Index(existing[start:], operationalExcludeBlockEnd)
		if end >= 0 {
			end += start + len(operationalExcludeBlockEnd)
			if end < len(existing) && existing[end] == '\n' {
				end++
			}
			existing = existing[:start] + existing[end:]
		}
	}
	existing = strings.TrimRight(existing, "\n")
	if existing == "" {
		return block
	}
	return existing + "\n\n" + block
}

func CleanupUntrackedOperationalArtifacts(repoPath, gitBin string) error {
	roots := make([]string, 0, len(worktreeOperationalExcludePatterns))
	for _, pattern := range worktreeOperationalExcludePatterns {
		relPath := strings.TrimSuffix(pattern, "/")
		if relPath != "" {
			roots = append(roots, relPath)
		}
	}
	tracked, err := repoTrackedRoots(repoPath, gitBin, roots)
	if err != nil {
		return err
	}
	for _, relPath := range roots {
		if tracked[relPath] {
			continue
		}
		if err := removePathFromRoot(repoPath, filepath.FromSlash(relPath)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func removeAllForceWritable(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := makeTreeUserWritable(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func makeTreeUserWritable(path string) error {
	return filepath.Walk(path, func(current string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		mode := info.Mode()
		if mode&os.ModeSymlink != 0 {
			return nil
		}
		desired := mode.Perm()
		if info.IsDir() {
			desired |= 0o700
		} else {
			desired |= 0o600
		}
		if mode.Perm() == desired {
			return nil
		}
		return os.Chmod(current, desired)
	})
}

func repoTrackedRoots(repoPath, gitBin string, roots []string) (map[string]bool, error) {
	return repoTrackedRootsForRef(repoPath, gitBin, "", roots)
}

func repoTrackedRootsForRef(repoPath, gitBin, ref string, roots []string) (map[string]bool, error) {
	tracked := make(map[string]bool, len(roots))
	normalized := make([]string, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		clean := strings.Trim(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(root)), "./"), "/")
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		normalized = append(normalized, clean)
	}
	if len(normalized) == 0 {
		return tracked, nil
	}
	var args []string
	if trimmedRef := strings.TrimSpace(ref); trimmedRef != "" {
		args = make([]string, 0, 6+len(normalized))
		args = append(args, "ls-tree", "-r", "-z", "--name-only", trimmedRef, "--")
	} else {
		args = make([]string, 0, 3+len(normalized))
		args = append(args, "ls-files", "-z", "--")
	}
	args = append(args, normalized...)
	out, err := gitRawStdout(repoPath, gitBin, args...)
	if err != nil {
		return nil, err
	}
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		rel := strings.TrimPrefix(filepath.ToSlash(entry), "./")
		for _, root := range normalized {
			if rel == root || strings.HasPrefix(rel, root+"/") {
				tracked[root] = true
			}
		}
	}
	return tracked, nil
}

func repoHasTrackedEntries(repoPath, gitBin, relPath string) (bool, error) {
	tracked, err := repoTrackedRoots(repoPath, gitBin, []string{relPath})
	if err != nil {
		return false, err
	}
	clean := strings.Trim(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relPath)), "./"), "/")
	return tracked[clean], nil
}

func RefHasTrackedEntries(repoPath, gitBin, ref, relPath string) (bool, error) {
	out, err := Git(repoPath, gitBin, true, "ls-tree", "-r", "--name-only", ref, "--", relPath)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func HasUncommittedChanges(repoPath, gitBin string) (bool, error) {
	status, err := Git(repoPath, gitBin, true, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(status) != "", nil
}

func CommitAllChanges(repoPath, gitBin, message string, identity CommitIdentity) error {
	if _, err := RunCommand([]string{gitBin, "-C", repoPath, "add", "-A"}, "", "", true, 0); err != nil {
		return err
	}
	changed, err := HasUncommittedChanges(repoPath, gitBin)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	command := []string{
		gitBin,
		"-C", repoPath,
		"-c", "commit.gpgsign=false",
	}
	if strings.TrimSpace(identity.Name) != "" {
		command = append(command, "-c", "user.name="+identity.Name)
	}
	if strings.TrimSpace(identity.Email) != "" {
		command = append(command, "-c", "user.email="+identity.Email)
	}
	command = append(command, "commit", "--no-gpg-sign", "-m", message)
	_, err = RunCommand(command, "", "", true, 0)
	return err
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

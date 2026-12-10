package deepreview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
func boundedCleanupTimeout(ctx context.Context) time.Duration {
	timeout := worktreeGitCommandTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < timeout {
			timeout = remaining
		}
	}
	return timeout
}
func runBoundedGit(ctx context.Context, command ...string) error {
	timeout := boundedCleanupTimeout(ctx)
	if timeout <= 0 {
		return NewDeepReviewError("worktree cleanup timed out: %s", strings.Join(command, " "))
	}
	_, err := RunCommandContext(ctx, command, "", "", true, timeout)
	return err
}
func worktreeRegistrationExists(ctx context.Context, gitDir, gitBin, worktreePath string) (bool, error) {
	timeout := boundedCleanupTimeout(ctx)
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

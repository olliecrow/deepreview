package deepreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	promptpack "deepreview/prompts"
)

func runGitTest(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git command failed: %v\nargs=%v\noutput=%s", err, args, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestResolveRepoIdentityLocalPathRequiresOriginRemote(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", repo)

	_, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err == nil {
		t.Fatalf("expected error when local repo has no origin remote")
	}
	if !strings.Contains(err.Error(), "remote.origin.url") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveRepoIdentityLocalPathUsesOriginRemoteAsCloneSource(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", "https://github.com/example-org/example-repo.git")

	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	if identity.CloneSource != "https://github.com/example-org/example-repo.git" {
		t.Fatalf("expected clone source to be origin remote, got: %s", identity.CloneSource)
	}
	if identity.SourceType != RepoSourceGitHub {
		t.Fatalf("expected GitHub repo source type, got: %s", identity.SourceType)
	}
	if identity.Owner != "example-org" || identity.Name != "example-repo" {
		t.Fatalf("unexpected slug: %s/%s", identity.Owner, identity.Name)
	}
}

func TestResolveRepoIdentityLocalPathAcceptsFilesystemOriginRemote(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", remote)

	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	if canonicalPath(t, identity.CloneSource) != canonicalPath(t, remote) {
		t.Fatalf("expected clone source to stay local origin path, got: %s", identity.CloneSource)
	}
	if identity.SourceType != RepoSourceFilesystem {
		t.Fatalf("expected filesystem repo source type, got: %s", identity.SourceType)
	}
	if identity.Name != "remote" {
		t.Fatalf("expected filesystem repo name derived from clone source, got: %s", identity.Name)
	}
}

func TestResolveRepoIdentityCanonicalizesRelativeFilesystemOriginRemote(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", "../remote.git")

	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	if identity.SourceType != RepoSourceFilesystem {
		t.Fatalf("expected filesystem repo source type, got: %s", identity.SourceType)
	}
	if canonicalPath(t, identity.CloneSource) != canonicalPath(t, remote) {
		t.Fatalf("expected canonical relative clone source %s, got %s", canonicalPath(t, remote), identity.CloneSource)
	}
	if identity.Name != "remote" {
		t.Fatalf("expected filesystem repo display name remote, got %s", identity.Name)
	}
}

func TestResolveRepoIdentityRejectsRelativeFilesystemOriginRemoteForLinkedWorktree(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	repo := filepath.Join(td, "repo")
	linked := filepath.Join(td, "nested", "linked-worktree")
	if err := os.MkdirAll(filepath.Dir(linked), 0o755); err != nil {
		t.Fatal(err)
	}

	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", testPlaceholderEmail("test"))
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", "../remote.git")
	runGitTest(t, td, "-C", repo, "checkout", "-b", "feature/test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "base")
	runGitTest(t, td, "-C", repo, "worktree", "add", "--detach", linked, "HEAD")

	_, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, linked)
	if err == nil {
		t.Fatal("expected linked worktree with unresolved relative origin remote to be rejected")
	}
	if !strings.Contains(err.Error(), "supported GitHub or local filesystem origin remote") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewOrchestratorRejectsPRModeForFilesystemOriginRemote(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", remote)

	_, err := NewOrchestrator(ReviewConfig{
		Repo:          repo,
		SourceBranch:  "main",
		WorkspaceRoot: t.TempDir(),
		RunID:         "run-1",
		GitBin:        "git",
		CodexBin:      "codex",
		GhBin:         "gh",
		Mode:          ModePR,
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}, &NullProgressReporter{})
	if err == nil {
		t.Fatalf("expected PR mode to reject filesystem origin remote")
	}
	if !strings.Contains(err.Error(), "--mode pr requires a GitHub-backed repo identity") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewOrchestratorAllowsYoloModeForFilesystemOriginRemote(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", remote)

	o, err := NewOrchestrator(ReviewConfig{
		Repo:          repo,
		SourceBranch:  "main",
		WorkspaceRoot: t.TempDir(),
		RunID:         "run-1",
		GitBin:        "git",
		CodexBin:      "codex",
		GhBin:         "gh",
		Mode:          ModeYolo,
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("expected yolo mode to allow filesystem origin remote, got: %v", err)
	}
	if o.repoIdentity.SourceType != RepoSourceFilesystem {
		t.Fatalf("expected filesystem repo identity, got: %s", o.repoIdentity.SourceType)
	}
}

func TestValidatePreparedDeliveryRefRejectsNonCandidatePreparedRef(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "-b", "main", repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", "test@example.com")
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "seed")

	runGitTest(t, td, "-C", repo, "checkout", "-b", "candidate")
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "feature.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "feature")
	candidateHead := runGitTest(t, td, "-C", repo, "rev-parse", "HEAD")

	runGitTest(t, td, "-C", repo, "checkout", "-b", "delivery")
	if err := os.WriteFile(filepath.Join(repo, "delivery.txt"), []byte("delivery\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "delivery.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "delivery")

	o := &Orchestrator{
		managedRepoPath: repo,
		config: ReviewConfig{
			GitBin: "git",
		},
	}

	err := o.validatePreparedDeliveryRef(candidateHead, "candidate", "delivery")
	if err == nil {
		t.Fatalf("expected non-candidate publish ref to be rejected")
	}
	if !strings.Contains(err.Error(), "must publish the reviewed candidate branch directly") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidatePreparedDeliveryRefRejectsRewrittenCandidateBranch(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "-b", "main", repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", "test@example.com")
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "seed")

	runGitTest(t, td, "-C", repo, "checkout", "-b", "candidate")
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "feature.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "feature")
	candidateHead := runGitTest(t, td, "-C", repo, "rev-parse", "HEAD")

	runGitTest(t, td, "-C", repo, "reset", "--hard", "main")

	o := &Orchestrator{
		managedRepoPath: repo,
		config: ReviewConfig{
			GitBin: "git",
		},
	}

	err := o.validatePreparedDeliveryRef(candidateHead, "candidate", "candidate")
	if err == nil {
		t.Fatalf("expected rewritten candidate branch to be rejected")
	}
	if !strings.Contains(err.Error(), "no longer matches the reviewed candidate tip") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidatePreparedDeliveryRefRejectsFastForwardedCandidateBranch(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "-b", "main", repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", "test@example.com")
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "seed")

	runGitTest(t, td, "-C", repo, "checkout", "-b", "candidate")
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "feature.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "feature")
	candidateHead := runGitTest(t, td, "-C", repo, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature\nextra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "feature.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "extra")

	o := &Orchestrator{
		managedRepoPath: repo,
		config: ReviewConfig{
			GitBin: "git",
		},
	}

	err := o.validatePreparedDeliveryRef(candidateHead, "candidate", "candidate")
	if err == nil {
		t.Fatalf("expected fast-forwarded candidate branch to be rejected")
	}
	if !strings.Contains(err.Error(), "no longer matches the reviewed candidate tip") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewOrchestratorCanonicalizesRelativeFilesystemOriginForDoctorAndClone(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	seed := filepath.Join(td, "seed")
	repo := filepath.Join(td, "repo")
	workspace := filepath.Join(td, "workspace")

	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", "-b", "main", seed)
	runGitTest(t, td, "-C", seed, "config", "user.email", testPlaceholderEmail("seed"))
	runGitTest(t, td, "-C", seed, "config", "user.name", "Seed User")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", seed, "add", "README.md")
	runGitTest(t, td, "-C", seed, "commit", "-m", "seed")
	runGitTest(t, td, "-C", seed, "remote", "add", "origin", remote)
	runGitTest(t, td, "-C", seed, "push", "-u", "origin", "main")

	runGitTest(t, td, "clone", remote, repo)
	runGitTest(t, td, "-C", repo, "remote", "set-url", "origin", "../remote.git")

	var orchestrator *Orchestrator
	withWorkingDir(t, t.TempDir(), func() {
		var err error
		orchestrator, err = NewOrchestrator(ReviewConfig{
			Repo:          repo,
			SourceBranch:  "main",
			WorkspaceRoot: workspace,
			RunID:         "run-1",
			GitBin:        "git",
			CodexBin:      "codex",
			GhBin:         "gh",
			Mode:          ModeYolo,
			Concurrency:   defaultConcurrency,
			MaxRounds:     defaultMaxRounds,
		}, &NullProgressReporter{})
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		if err := CloneFresh(orchestrator.managedRepoPath, orchestrator.repoIdentity.CloneSource, "git"); err != nil {
			t.Fatalf("CloneFresh failed with canonicalized local origin: %v", err)
		}
	})

	if canonicalPath(t, orchestrator.repoIdentity.CloneSource) != canonicalPath(t, remote) {
		t.Fatalf("expected canonical clone source %s, got %s", canonicalPath(t, remote), orchestrator.repoIdentity.CloneSource)
	}
	checks := buildDoctorChecks(orchestrator)
	branchCheck := doctorCheck{}
	for _, check := range checks {
		if check.Name == "remote source branch reachable" {
			branchCheck = check
			break
		}
	}
	if !branchCheck.Passed {
		t.Fatalf("expected doctor remote branch check to pass, got detail: %s", branchCheck.Detail)
	}
	if !strings.Contains(branchCheck.Detail, orchestrator.repoIdentity.CloneSource) {
		t.Fatalf("expected doctor detail to mention canonical clone source, got: %s", branchCheck.Detail)
	}
	if _, err := os.Stat(filepath.Join(orchestrator.managedRepoPath, ".git")); err != nil {
		t.Fatalf("expected managed repo clone to exist, got %v", err)
	}
}

func TestResolveRepoIdentityLocalPathRejectsNonGitHubOriginRemote(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", repo)
	runGitTest(t, td, "-C", repo, "remote", "add", "origin", "ssh://mirror.local/github.com/example-org/example-repo.git")

	_, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err == nil {
		t.Fatalf("expected non-GitHub origin remote to be rejected")
	}
	if !strings.Contains(err.Error(), "GitHub or local filesystem origin remote") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveRepoIdentityPreservesExplicitSSHGitHubURL(t *testing.T) {
	repo := githubSSHCloneURL("example-org", "example-repo")
	identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, repo)
	if err != nil {
		t.Fatalf("resolveRepoIdentity failed: %v", err)
	}
	if identity.CloneSource != repo {
		t.Fatalf("expected clone source %q, got %q", repo, identity.CloneSource)
	}
}

func TestResolveRepoIdentityTreatsGitHubLocalOwnerAsGitHub(t *testing.T) {
	testCases := []struct {
		name  string
		input string
	}{
		{name: "slug", input: "local/repo"},
		{name: "https", input: "https://github.com/local/repo.git"},
		{name: "scp", input: githubSCPLikeCloneURL("local", "repo")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := resolveRepoIdentity(ReviewConfig{GitBin: "git"}, tc.input)
			if err != nil {
				t.Fatalf("resolveRepoIdentity failed: %v", err)
			}
			if identity.SourceType != RepoSourceGitHub {
				t.Fatalf("expected GitHub repo source type, got: %s", identity.SourceType)
			}
			if identity.Owner != "local" || identity.Name != "repo" {
				t.Fatalf("unexpected slug: %s/%s", identity.Owner, identity.Name)
			}
			if !identity.SupportsPRDelivery() {
				t.Fatalf("expected GitHub local/repo identity to support PR delivery")
			}
		})
	}
}

func TestParseOwnerRepoAcceptsGitHubLocatorForms(t *testing.T) {
	cases := []struct {
		input string
		owner string
		name  string
	}{
		{input: "example-org/example-repo", owner: "example-org", name: "example-repo"},
		{input: "https://github.com/example-org/example-repo.git", owner: "example-org", name: "example-repo"},
		{input: githubSSHCloneURL("example-org", "example-repo"), owner: "example-org", name: "example-repo"},
		{input: githubSCPLikeCloneURL("example-org", "example-repo"), owner: "example-org", name: "example-repo"},
	}

	for _, tc := range cases {
		owner, name, ok := parseOwnerRepo(tc.input)
		if !ok {
			t.Fatalf("expected parseOwnerRepo to accept %q", tc.input)
		}
		if owner != tc.owner || name != tc.name {
			t.Fatalf("parseOwnerRepo(%q) = %s/%s, want %s/%s", tc.input, owner, name, tc.owner, tc.name)
		}
	}
}

func TestParseOwnerRepoRejectsSuffixOnlyNonGitHubRemotes(t *testing.T) {
	cases := []string{
		"ssh://mirror.local/github.com/example-org/example-repo.git",
		"file:///tmp/github.com/example-org/example-repo.git",
		"../remote.git",
		"./remote.git",
		"owner/..",
	}

	for _, input := range cases {
		if owner, name, ok := parseOwnerRepo(input); ok {
			t.Fatalf("expected parseOwnerRepo to reject %q, got %s/%s", input, owner, name)
		}
	}
}

func TestParseOwnerRepoEnforcesGitHubSchemePortAndUserinfoRules(t *testing.T) {
	accepted := []string{
		"https://github.com/example-org/example-repo.git",
		"https://github.com:443/example-org/example-repo.git",
		githubSSHCloneURL("example-org", "example-repo"),
		"ssh://git" + "@" + "github.com:22/example-org/example-repo.git",
	}
	for _, input := range accepted {
		owner, name, ok := parseOwnerRepo(input)
		if !ok || owner != "example-org" || name != "example-repo" {
			t.Fatalf("expected parseOwnerRepo to accept %q, got (%q, %q, %v)", input, owner, name, ok)
		}
	}

	rejected := []string{
		"http://github.com/example-org/example-repo.git",
		"git://github.com/example-org/example-repo.git",
		"https://user" + "@" + "github.com/example-org/example-repo.git",
		"https://git:pass" + "@" + "github.com/example-org/example-repo.git",
		"https://github.com:8443/example-org/example-repo.git",
		"ssh://github.com/example-org/example-repo.git",
		"ssh://other" + "@" + "github.com/example-org/example-repo.git",
		"ssh://git:pass" + "@" + "github.com/example-org/example-repo.git",
		"ssh://git" + "@" + "github.com:2222/example-org/example-repo.git",
	}
	for _, input := range rejected {
		if owner, name, ok := parseOwnerRepo(input); ok {
			t.Fatalf("expected parseOwnerRepo to reject %q, got %s/%s", input, owner, name)
		}
	}
}

func TestLocalCloneSourceRejectsFileURLHostAndUser(t *testing.T) {
	td := t.TempDir()
	for _, bad := range []string{
		"file://localhost/tmp/repo.git",
		"file://evil.example/tmp/repo.git",
		"file://user@localhost/tmp/repo.git",
		"file:///tmp/repo.git?query=1",
		"file:///tmp/repo.git#frag",
	} {
		if got, ok := localCloneSource(bad, td); ok {
			t.Fatalf("expected localCloneSource to reject %q, got %q", bad, got)
		}
	}

	spaced := filepath.Join(td, "my repos", "origin.git")
	if got, ok := localCloneSource("file://"+spaced, td); !ok || got != spaced {
		t.Fatalf("expected localCloneSource to accept file:// path with spaces, got (%q, %v)", got, ok)
	}
}

func TestReadGitRemoteURLSupportsLocalPathWithSpaces(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "my remote dir", "origin.git")
	repo := filepath.Join(td, "work repo")
	if err := os.MkdirAll(filepath.Dir(remote), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "clone", remote, repo)

	gotFetch, err := readGitRemoteURL(repo, "git", false)
	if err != nil {
		t.Fatalf("readGitRemoteURL(fetch) failed: %v", err)
	}
	if gotFetch != remote {
		t.Fatalf("fetch URL = %q, want %q", gotFetch, remote)
	}
	gotPush, err := readGitRemoteURL(repo, "git", true)
	if err != nil {
		t.Fatalf("readGitRemoteURL(push) failed: %v", err)
	}
	if gotPush != remote {
		t.Fatalf("push URL = %q, want %q", gotPush, remote)
	}
	if err := validatePublicationLocator(gotFetch); err != nil {
		t.Fatalf("validatePublicationLocator failed for spaced path: %v", err)
	}
	if err := publicationEndpointsMatch(gotFetch, gotPush); err != nil {
		t.Fatalf("publicationEndpointsMatch failed for spaced path: %v", err)
	}

	managed := filepath.Join(td, "managed clone")
	if err := CloneFresh(managed, remote, "git"); err != nil {
		t.Fatalf("CloneFresh failed for spaced path: %v", err)
	}
	if err := CloneFresh(filepath.Join(td, "bad"), "http://github.com/example-org/example-repo.git", "git"); err == nil {
		t.Fatal("expected CloneFresh to reject disallowed clone source")
	}
}

func TestPublicationEndpointAcceptsEquivalentGitHubTransports(t *testing.T) {
	recorded := "https://github.com/example-org/example-repo.git"
	for _, effective := range []string{
		"https://github.com/example-org/example-repo",
		"https://github.com/example-org/example-repo.git",
		githubSSHCloneURL("example-org", "example-repo"),
		githubSCPLikeCloneURL("example-org", "example-repo"),
	} {
		if err := publicationEndpointsMatch(recorded, effective); err != nil {
			t.Fatalf("expected %q to match the prepared repository: %v", effective, err)
		}
	}
}

func TestPublicationEndpointRejectsTokensPortsAndRewrites(t *testing.T) {
	recorded := "https://github.com/example-org/example-repo.git"
	secret := "ghp_" + strings.Repeat("a", 20)
	tokenURL := "https://git:" + secret + "@github.com/example-org/example-repo.git"
	cases := []string{
		tokenURL,
		"https://github.com:8443/example-org/example-repo.git",
		"http://github.com/example-org/example-repo.git",
		"ssh://git" + "@" + "github.com:2222/example-org/example-repo.git",
		"https://github.com/other-org/example-repo.git",
		"-upload-pack=touch",
		"git://github.com/example-org/example-repo.git",
		"ssh://github.com/example-org/example-repo.git",
	}
	for i, effective := range cases {
		err := publicationEndpointsMatch(recorded, effective)
		if err == nil {
			t.Fatalf("case %d was accepted", i)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatal("publication error included a credential")
		}
	}
	if err := publicationEndpointsMatch(tokenURL, tokenURL); err == nil {
		t.Fatal("expected a token URL to be rejected as a prepared endpoint")
	}
}

func TestPublicationEndpointRejectsChangedLocalPushURL(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	other := filepath.Join(td, "other.git")
	repo := filepath.Join(td, "repo")
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", "--bare", other)
	runGitTest(t, td, "clone", remote, repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", "test@example.com")
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", repo, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "seed")
	runGitTest(t, td, "-C", repo, "push", "-u", "origin", "main")
	sourceSHA := strings.TrimSpace(runGitTest(t, td, "-C", repo, "rev-parse", "HEAD"))

	orchestrator := &Orchestrator{
		config:                ReviewConfig{GitBin: "git", SourceBranch: "main"},
		managedRepoPath:       repo,
		publicationEndpoint:   remote,
		preparedSourceSHA:     sourceSHA,
		preparedDefaultSHA:    sourceSHA,
		preparedDefaultBranch: "main",
	}
	if err := orchestrator.confirmPreparedPublication(); err != nil {
		t.Fatalf("prepared endpoint should match: %v", err)
	}

	runGitTest(t, td, "-C", repo, "remote", "set-url", "--push", "origin", other)
	err := orchestrator.confirmPreparedPublication()
	if err == nil || !strings.Contains(err.Error(), "does not match the prepared endpoint") {
		t.Fatalf("expected changed push URL to fail, got %v", err)
	}
	if strings.Contains(err.Error(), other) {
		t.Fatalf("publication error included the push URL: %s", err.Error())
	}

	runGitTest(t, td, "-C", repo, "remote", "set-url", "--push", "origin", remote)
	if err := os.WriteFile(filepath.Join(repo, "moved.txt"), []byte("moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "moved.txt")
	runGitTest(t, td, "-C", repo, "commit", "-m", "move source")
	runGitTest(t, td, "-C", repo, "push", "origin", "main")
	err = orchestrator.confirmPreparedPublication()
	if err == nil || !strings.Contains(err.Error(), "source branch moved") {
		t.Fatalf("expected moved source branch to fail, got %v", err)
	}
}

func TestPromptWatchdogPolicyClampsToSafeValues(t *testing.T) {
	o := &Orchestrator{
		config: ReviewConfig{
			ReviewInactivity:   30 * time.Second,
			ReviewActivityPoll: 90 * time.Second,
			ReviewMaxRestarts:  3,
		},
	}
	policy := o.promptWatchdogPolicy()
	if policy.inactivity != 30*time.Second {
		t.Fatalf("expected inactivity 30s, got %s", policy.inactivity)
	}
	if policy.pollInterval != 30*time.Second {
		t.Fatalf("expected poll interval clamped to inactivity (30s), got %s", policy.pollInterval)
	}
	if policy.maxRestarts != 3 {
		t.Fatalf("expected max restarts 3, got %d", policy.maxRestarts)
	}
}

func TestPromptWatchdogPolicyRejectsNegativeValues(t *testing.T) {
	o := &Orchestrator{
		config: ReviewConfig{
			ReviewInactivity:   -5 * time.Second,
			ReviewActivityPoll: -2 * time.Second,
			ReviewMaxRestarts:  -4,
		},
	}
	policy := o.promptWatchdogPolicy()
	if policy.inactivity != 0 {
		t.Fatalf("expected non-negative inactivity, got %s", policy.inactivity)
	}
	if policy.pollInterval != stageHeartbeatInterval {
		t.Fatalf("expected default poll interval %s, got %s", stageHeartbeatInterval, policy.pollInterval)
	}
	if policy.maxRestarts != 0 {
		t.Fatalf("expected non-negative max restarts, got %d", policy.maxRestarts)
	}
}

func TestFindPromptsRootUsesEmbeddedPackByDefault(t *testing.T) {
	td := t.TempDir()
	callerPrompts := filepath.Join(td, "prompts")
	if err := os.MkdirAll(callerPrompts, 0o755); err != nil {
		t.Fatal(err)
	}

	withWorkingDir(t, td, func() {
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		promptsRoot, err := findPromptsRoot()
		if err != nil {
			t.Fatalf("findPromptsRoot failed: %v", err)
		}
		if promptsRoot != "" {
			t.Fatalf("expected embedded prompts, got %s", promptsRoot)
		}
		text, err := (&Orchestrator{}).readPromptFile("review/independent-review.md")
		if err != nil || !strings.Contains(text, "independent deepreview reviewer") {
			t.Fatalf("embedded review prompt unavailable: %v", err)
		}
	})
}

func TestFindPromptsRootHonorsOverride(t *testing.T) {
	td := t.TempDir()
	override := filepath.Join(td, "override-prompts")
	if err := os.MkdirAll(override, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", override)

	promptsRoot, err := findPromptsRoot()
	if err != nil {
		t.Fatalf("findPromptsRoot failed: %v", err)
	}
	if canonicalPath(t, promptsRoot) != canonicalPath(t, override) {
		t.Fatalf("expected prompts root %s, got %s", override, promptsRoot)
	}
}

func TestFindPromptsRootRejectsMissingOverride(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-prompts")
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", missing)

	_, err := findPromptsRoot()
	if err == nil {
		t.Fatalf("expected missing override to fail")
	}
	if !strings.Contains(err.Error(), "prompts root not found") {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(err.Error(), missing) {
		t.Fatalf("missing override error included the path")
	}
}

func TestNewOrchestratorDoesNotCreateRunDirectory(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
	orchestrator, err := NewOrchestrator(ReviewConfig{
		Repo:          "example-org/example-repo",
		SourceBranch:  "main",
		WorkspaceRoot: workspace,
		RunID:         "run-1",
		GitBin:        "git",
		CodexBin:      "codex",
		GhBin:         "gh",
		Mode:          ModePR,
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	runsDir := filepath.Join(workspace, "runs")
	if _, err := os.Stat(runsDir); !os.IsNotExist(err) {
		t.Fatalf("constructor created %s: %v", runsDir, err)
	}
	err = orchestrator.Run()
	if err == nil || !strings.Contains(err.Error(), "--trust-repo") {
		t.Fatalf("expected untrusted run to fail, got %v", err)
	}
	if _, statErr := os.Stat(orchestrator.runRoot); !os.IsNotExist(statErr) {
		t.Fatalf("untrusted run created %s: %v", orchestrator.runRoot, statErr)
	}
}

func TestEmbeddedPromptsMatchSourceFiles(t *testing.T) {
	root := filepath.Join(repoRoot(t), "prompts")
	files := []string{
		"review/independent-review.md",
		"execute/01-triage-plan.md",
		"execute/02-implement-verify-finalize.md",
		"execute/queue.txt",
		"delivery/01-deliver.md",
	}
	for _, rel := range files {
		embedded, err := promptpack.Files.ReadFile(rel)
		if err != nil {
			t.Fatalf("embedded %s: %v", rel, err)
		}
		disk, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("disk %s: %v", rel, err)
		}
		if string(embedded) != string(disk) {
			t.Fatalf("embedded prompt drifted from source: %s", rel)
		}
	}
}

func TestBuildReviewPromptScopeUsesCurrentStateAuditForDefaultBranchRuns(t *testing.T) {
	scope := buildReviewPromptScope("main", "main")
	if scope.ModeLabel != "current-state repository audit" {
		t.Fatalf("expected current-state audit mode, got %q", scope.ModeLabel)
	}
	if !strings.Contains(scope.ModeNote, "Treat branch-diff inspection as orientation only") {
		t.Fatalf("expected self-audit guidance in mode note, got: %s", scope.ModeNote)
	}
	if !strings.Contains(scope.ProcessStep1, "current-state repository audit") {
		t.Fatalf("expected self-audit process step, got: %s", scope.ProcessStep1)
	}
}

func TestBuildReviewPromptScopeUsesBranchDiffReviewForFeatureBranches(t *testing.T) {
	scope := buildReviewPromptScope("feature/test", "main")
	if scope.ModeLabel != "source-branch change review" {
		t.Fatalf("expected branch-diff review mode, got %q", scope.ModeLabel)
	}
	if scope.ModeNote != "" {
		t.Fatalf("expected no extra self-audit note, got: %s", scope.ModeNote)
	}
	if scope.ProcessStep1 != "Build a concrete change map from source branch vs default branch." {
		t.Fatalf("unexpected process step: %s", scope.ProcessStep1)
	}
}

func TestExecutePromptLabel(t *testing.T) {
	cases := []struct {
		templateName string
		want         string
	}{
		{templateName: "01-triage-plan.md", want: "triage and plan"},
		{templateName: "02-implement-verify-finalize.md", want: "implement, verify, finalize"},
		{templateName: "unknown.md", want: "unknown.md"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.templateName, func(t *testing.T) {
			got := executePromptLabel(tc.templateName)
			if got != tc.want {
				t.Fatalf("executePromptLabel(%q) = %q, want %q", tc.templateName, got, tc.want)
			}
		})
	}
}

func TestPreparePromptRetryRequestClearsContextOnlyWhenConfigured(t *testing.T) {
	originalContext := &CodexContext{
		ThreadID:          "thread-123",
		MulticodexProfile: "beta",
	}

	unchanged := preparePromptRetryRequest(monitoredPromptRequest{
		label:        "execute / triage and plan",
		codexContext: originalContext,
	})
	if unchanged.codexContext != originalContext {
		t.Fatalf("expected codex context to be preserved when resetContextOnRetry is false")
	}

	reset := preparePromptRetryRequest(monitoredPromptRequest{
		label:               "execute / implement, verify, finalize",
		codexContext:        originalContext,
		resetContextOnRetry: true,
	})
	if reset.codexContext != nil {
		t.Fatalf("expected codex context to be cleared on retry when resetContextOnRetry is true")
	}
	if originalContext.ThreadID != "thread-123" || originalContext.MulticodexProfile != "beta" {
		t.Fatalf("expected original codex context to remain unchanged, got %+v", originalContext)
	}
}

func TestTriageDecisionRejectsWeakAcceptanceAndAcceptsExplicitNoOp(t *testing.T) {
	err := validateTriageDecision(triageDecision{
		Items: []triageItem{{
			ID:          "weak-item",
			Disposition: "accept",
			Impact:      "minor",
			Confidence:  "low",
			Evidence:    "",
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "weak-item") {
		t.Fatalf("expected weak acceptance to fail, got %v", err)
	}

	if err := validateTriageDecision(triageDecision{NoOp: true}); err != nil {
		t.Fatalf("expected explicit no_op to pass, got %v", err)
	}
	if err := validateTriageDecision(triageDecision{
		NoOp:  true,
		Items: []triageItem{{ID: "extra", Disposition: "reject"}},
	}); err == nil {
		t.Fatal("expected no_op with items to fail")
	}
	if err := validateTriageDecision(triageDecision{}); err == nil {
		t.Fatal("expected empty decision without no_op to fail")
	}
	if err := validateTriageDecision(triageDecision{
		Items: []triageItem{
			{ID: "same-id", Disposition: "reject"},
			{ID: "same-id", Disposition: "defer"},
		},
	}); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("expected duplicate id to fail, got %v", err)
	}
	if err := validateTriageDecision(triageDecision{
		Items: []triageItem{{ID: "nested/path", Disposition: "reject"}},
	}); err == nil {
		t.Fatal("expected slash id to fail")
	}
	if err := validateTriageDecision(triageDecision{
		Items: []triageItem{{
			ID:          "sample-accepted-change",
			Disposition: "accept",
			Impact:      "material",
			Confidence:  "high",
			Evidence:    "checked the branch",
		}},
	}); err != nil {
		t.Fatalf("expected valid acceptance to pass, got %v", err)
	}
}

func TestReviewReportRequiresNonemptyVerdicts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "review.md")
	if err := os.WriteFile(path, []byte(" \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateReviewReport(path); err == nil {
		t.Fatal("expected empty review report to fail")
	}
	if err := os.WriteFile(path, []byte("# Review\n\nno verdict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateReviewReport(path); err == nil {
		t.Fatal("expected missing verdicts to fail")
	}
	if err := os.WriteFile(path, []byte("`material_findings_found: no`\n`merge_readiness: ready`\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateReviewReport(path); err != nil {
		t.Fatalf("expected complete verdicts to pass, got %v", err)
	}
}

func TestBuildReviewInputManifestCapturesVerdictBullets(t *testing.T) {
	td := t.TempDir()
	report := filepath.Join(td, "review-01.md")
	markdown := `# Independent Review 1

## Verdict
- ` + "`material_findings_found: yes`" + `
- ` + "`merge_readiness: needs_fixes`" + `

## Material Findings
### sample cache bug
- Location: ` + "`src/cache.py:10`" + `
- Why it matters: stale cache can silently corrupt outputs.
- Evidence: empirical repro showed stale values.
- Recommendation: invalidate cache on upstream change.
- Confidence: high

## Verification ideas
- run pytest
`
	if err := os.WriteFile(report, []byte(markdown), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := buildReviewInputManifest([]string{report})
	if err != nil {
		t.Fatalf("buildReviewInputManifest failed: %v", err)
	}
	for _, want := range []string{
		"- `review-01.md`",
		"`material_findings_found: yes`",
		"`merge_readiness: needs_fixes`",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("expected summary to include %q, got:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "sample cache bug") {
		t.Fatalf("manifest should stay compact and omit issue bodies, got:\n%s", summary)
	}
}

func TestAcquireRunLockPreventsConcurrentSameRepoBranch(t *testing.T) {
	td := t.TempDir()
	shared := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-1", SourceBranch: "feature/a"},
	}
	if err := shared.acquireRunLock(); err != nil {
		t.Fatalf("acquire lock failed: %v", err)
	}
	defer shared.releaseRunLock()

	second := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-2", SourceBranch: "feature/a"},
	}
	err := second.acquireRunLock()
	if err == nil {
		second.releaseRunLock()
		t.Fatalf("expected lock acquisition to fail for concurrent same-repo same-branch run")
	}
	if !strings.Contains(err.Error(), "another deepreview run is active") {
		t.Fatalf("unexpected lock error: %v", err)
	}
}

func TestAcquireRunLockReplacesStaleLock(t *testing.T) {
	td := t.TempDir()
	o := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "new-run", SourceBranch: "feature/a"},
	}
	lockPath := o.runLockFilePath()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := runLockRecord{
		RunID:        "old-run",
		PID:          999999,
		Repo:         "example/repo",
		SourceBranch: "feature/a",
		CreatedAt:    time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339),
	}
	payload, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := o.acquireRunLock(); err != nil {
		t.Fatalf("expected stale lock replacement, got error: %v", err)
	}
	defer o.releaseRunLock()

	currentBytes, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("expected fresh lock file, read failed: %v", err)
	}
	var current runLockRecord
	if err := json.Unmarshal(currentBytes, &current); err != nil {
		t.Fatalf("invalid lock json: %v", err)
	}
	if current.RunID != "new-run" {
		t.Fatalf("expected lock run id new-run, got %s", current.RunID)
	}
}

func TestAcquireRunLockAllowsOnlyOneConcurrentStaleLockReclaimer(t *testing.T) {
	td := t.TempDir()
	const contenders = 16
	orchestrators := make([]Orchestrator, contenders)
	for i := range orchestrators {
		orchestrators[i] = Orchestrator{
			workspaceRoot: td,
			repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
			config:        ReviewConfig{RunID: fmt.Sprintf("run-%d", i), SourceBranch: "feature/a"},
		}
	}
	lockPath := orchestrators[0].runLockFilePath()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := runLockRecord{
		RunID:        "old-run",
		PID:          999999,
		Repo:         "example/repo",
		SourceBranch: "feature/a",
		CreatedAt:    time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339),
	}
	payload, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	results := make([]error, contenders)
	var wg sync.WaitGroup
	for i := range orchestrators {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			results[index] = orchestrators[index].acquireRunLock()
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, result := range results {
		if result == nil {
			if winner != -1 {
				t.Fatalf("expected one stale-lock reclaimer, got successful runs %d and %d", winner, i)
			}
			winner = i
			continue
		}
		if !strings.Contains(result.Error(), "another deepreview run is active") {
			t.Fatalf("unexpected contender error: %v", result)
		}
	}
	if winner == -1 {
		t.Fatal("expected one contender to reclaim the stale lock")
	}
	orchestrators[winner].releaseRunLock()
}

func TestAcquireRunLockAllowsDifferentRepos(t *testing.T) {
	td := t.TempDir()
	first := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo-a"},
		config:        ReviewConfig{RunID: "run-a", SourceBranch: "feature/shared"},
	}
	second := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo-b"},
		config:        ReviewConfig{RunID: "run-b", SourceBranch: "feature/shared"},
	}
	if err := first.acquireRunLock(); err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer first.releaseRunLock()
	if err := second.acquireRunLock(); err != nil {
		t.Fatalf("second lock for different repo should succeed: %v", err)
	}
	defer second.releaseRunLock()
}

func TestAcquireRunLockAllowsDifferentBranchesSameRepo(t *testing.T) {
	td := t.TempDir()
	first := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-a", SourceBranch: "feature/a"},
	}
	second := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-b", SourceBranch: "feature/b"},
	}
	if err := first.acquireRunLock(); err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer first.releaseRunLock()
	if err := second.acquireRunLock(); err != nil {
		t.Fatalf("second lock for different branch should succeed: %v", err)
	}
	defer second.releaseRunLock()
}

func TestNewOrchestratorIsolatesManagedRepoPathPerSourceBranch(t *testing.T) {
	td := t.TempDir()
	reporter := &NullProgressReporter{}
	base := ReviewConfig{
		Repo:          "example/repo",
		WorkspaceRoot: td,
		RunID:         "run-1",
		GitBin:        "git",
		CodexBin:      "codex",
		SourceBranch:  "feature/a",
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}

	first, err := NewOrchestrator(base, reporter)
	if err != nil {
		t.Fatalf("NewOrchestrator first failed: %v", err)
	}

	secondCfg := base
	secondCfg.SourceBranch = "feature/b"
	second, err := NewOrchestrator(secondCfg, reporter)
	if err != nil {
		t.Fatalf("NewOrchestrator second failed: %v", err)
	}

	if first.managedRepoPath == second.managedRepoPath {
		t.Fatalf("expected different managed repo paths for different branches, got %s", first.managedRepoPath)
	}
	if !strings.Contains(first.managedRepoPath, string(filepath.Separator)+"branches"+string(filepath.Separator)) {
		t.Fatalf("expected managed repo path to include branch isolation directory, got %s", first.managedRepoPath)
	}
}

func TestNewOrchestratorIsolatesGitHubAndFilesystemNamespacePaths(t *testing.T) {
	td := t.TempDir()
	reporter := &NullProgressReporter{}

	remote := filepath.Join(td, "repo.git")
	localRepo := filepath.Join(td, "clone")
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", localRepo)
	runGitTest(t, td, "-C", localRepo, "remote", "add", "origin", remote)

	githubConfig := ReviewConfig{
		Repo:          "local/repo",
		WorkspaceRoot: td,
		RunID:         "run-github",
		GitBin:        "git",
		CodexBin:      "codex",
		SourceBranch:  "feature/test",
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}
	filesystemConfig := ReviewConfig{
		Repo:          localRepo,
		WorkspaceRoot: td,
		RunID:         "run-filesystem",
		GitBin:        "git",
		CodexBin:      "codex",
		SourceBranch:  "feature/test",
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}

	githubOrchestrator, err := NewOrchestrator(githubConfig, reporter)
	if err != nil {
		t.Fatalf("NewOrchestrator for GitHub repo failed: %v", err)
	}
	filesystemOrchestrator, err := NewOrchestrator(filesystemConfig, reporter)
	if err != nil {
		t.Fatalf("NewOrchestrator for filesystem repo failed: %v", err)
	}

	if githubOrchestrator.managedRepoPath == filesystemOrchestrator.managedRepoPath {
		t.Fatalf("expected distinct managed repo paths, got %s", githubOrchestrator.managedRepoPath)
	}
	if githubOrchestrator.runLockFilePath() == filesystemOrchestrator.runLockFilePath() {
		t.Fatalf("expected distinct run lock paths, got %s", githubOrchestrator.runLockFilePath())
	}
}

func TestPreflightUsesResolvedMulticodexWithoutCodexOnPath(t *testing.T) {
	repo := createSyncedGitHubLikeRepo(t, "feature/test")
	workspace := t.TempDir()
	toolDir := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}
	writeExecutable(t, filepath.Join(toolDir, "multicodex"), "#!/bin/sh\nexit 0\n")
	ghPath := writeFakeTool(t, toolDir, "gh")
	t.Setenv("PATH", toolDir)
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", filepath.Join(repoRoot(t), "prompts"))
	t.Setenv("SHELL", "")

	o, err := NewOrchestrator(ReviewConfig{
		Repo:          repo,
		SourceBranch:  "feature/test",
		WorkspaceRoot: workspace,
		RunID:         "run-1",
		GitBin:        gitPath,
		CodexBin:      "codex",
		GhBin:         ghPath,
		Mode:          ModePR,
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	if err := o.preflight(); err != nil {
		t.Fatalf("expected preflight to succeed with multicodex-only PATH, got: %v", err)
	}
}

func TestPreflightRequiresDeliveryTemplateInYoloMode(t *testing.T) {
	repo := createSyncedFilesystemRepo(t, "feature/test")
	workspace := t.TempDir()
	toolDir := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}
	writeExecutable(t, filepath.Join(toolDir, "multicodex"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", toolDir)
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", writePromptsRootWithoutDeliveryTemplate(t))
	t.Setenv("SHELL", "")

	o, err := NewOrchestrator(ReviewConfig{
		Repo:          repo,
		SourceBranch:  "feature/test",
		WorkspaceRoot: workspace,
		RunID:         "run-1",
		GitBin:        gitPath,
		CodexBin:      "codex",
		GhBin:         "gh",
		Mode:          ModeYolo,
		Concurrency:   defaultConcurrency,
		MaxRounds:     defaultMaxRounds,
	}, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	err = o.preflight()
	if err == nil {
		t.Fatalf("expected preflight to fail when delivery template is missing")
	}
	if !strings.Contains(err.Error(), "delivery prompt template missing") {
		t.Fatalf("expected delivery template failure, got: %v", err)
	}
}

func TestCapPRBodyForGitHubFallsBackToCompactBody(t *testing.T) {
	td := t.TempDir()
	roundDir := filepath.Join(td, "round-01")
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte(`{"decision":"stop","reason":"complete","confidence":0.9}`), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{config: ReviewConfig{RunID: "run-1"}}
	oversized := strings.Repeat("x", githubPRBodyTargetChars+4096)
	out := o.capPRBodyForGitHub(oversized, []string{filepath.Join(roundDir, "round-summary.md")}, []string{"a.go", "b.go"}, prDeliveryOptions{})
	if utf8.RuneCountInString(out) > githubPRBodyTargetChars {
		t.Fatalf("expected capped pr body <= %d chars, got %d", githubPRBodyTargetChars, utf8.RuneCountInString(out))
	}
	if !strings.Contains(out, "compact body to stay within GitHub PR body limits") {
		t.Fatalf("expected compact-body fallback marker, got:\n%s", out)
	}
}

func TestCapPRBodyForGitHubKeepsNormalBody(t *testing.T) {
	o := &Orchestrator{config: ReviewConfig{RunID: "run-1"}}
	body := "## at a glance\n- short body\n"
	out := o.capPRBodyForGitHub(body, nil, nil, prDeliveryOptions{})
	if out != body {
		t.Fatalf("expected short body to remain unchanged")
	}
}

func TestBuildCompactPRBodyUsesNeutralDeliveryStatusCopy(t *testing.T) {
	o := &Orchestrator{config: ReviewConfig{RunID: "run-1"}}
	body := o.buildCompactPRBody(nil, []string{"internal/deepreview/orchestrator.go"}, prDeliveryOptions{})
	if strings.Contains(body, "after final delivery validation passed") {
		t.Fatalf("compact pr body should not claim validation already passed, got:\n%s", body)
	}
	if strings.Contains(body, "ready for review and merge") {
		t.Fatalf("compact pr body should not claim merge readiness before terminal delivery result, got:\n%s", body)
	}
	if !strings.Contains(body, "published by deepreview; check the terminal run summary for final delivery status.") {
		t.Fatalf("expected neutral final-status guidance, got:\n%s", body)
	}
}

func TestNormalizePRTitleAddsPrefixAndNormalizesWhitespace(t *testing.T) {
	out := normalizePRTitle("  improve logging clarity \n and test coverage  ", "deepreview: review updates")
	if out != "deepreview: improve logging clarity and test coverage" {
		t.Fatalf("unexpected normalized title: %q", out)
	}
}

func TestNormalizePRTitleFallsBackWhenGeneratedTitleEmpty(t *testing.T) {
	out := normalizePRTitle("   \n", "deepreview: fallback title")
	if out != "deepreview: fallback title" {
		t.Fatalf("expected fallback title, got: %q", out)
	}
}

func TestNormalizePRTitleHandlesDeepreviewPrefixedVariants(t *testing.T) {
	out := normalizePRTitle("DeepReview - tighten retry behavior", "deepreview: fallback")
	if out != "deepreview: tighten retry behavior" {
		t.Fatalf("expected normalized prefixed variant, got: %q", out)
	}
}

func TestNormalizePRTitleCapsLengthForGitHubSafety(t *testing.T) {
	longCore := strings.Repeat("x", githubPRTitleTargetChars+100)
	out := normalizePRTitle(longCore, "deepreview: fallback")
	if utf8.RuneCountInString(out) > githubPRTitleTargetChars {
		t.Fatalf("expected title <= %d chars, got %d", githubPRTitleTargetChars, utf8.RuneCountInString(out))
	}
	if !strings.HasPrefix(strings.ToLower(out), "deepreview:") {
		t.Fatalf("expected deepreview prefix after normalization, got: %q", out)
	}
}

func TestEnsureIncompletePRTitlePrefixPrependsMarker(t *testing.T) {
	out := ensureIncompletePRTitlePrefix("deepreview: tighten retry behavior")
	if out != "[INCOMPLETE] deepreview: tighten retry behavior" {
		t.Fatalf("unexpected incomplete title: %q", out)
	}
}

func TestBuildIncompletePRBodyMentionsIncompleteStatus(t *testing.T) {
	td := t.TempDir()
	roundDir := filepath.Join(td, "round-01")
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte(`{"decision":"continue","reason":"need one more blocker fix","next_focus":"finish blocker"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{config: ReviewConfig{RunID: "run-1"}}
	body := o.buildIncompletePRBody([]string{filepath.Join(roundDir, "round-summary.md")}, []string{"internal/foo.go"}, "final delivery assessment found more work")
	if !strings.Contains(body, "[INCOMPLETE]") {
		t.Fatalf("expected incomplete marker in body, got:\n%s", body)
	}
	if !strings.Contains(body, "do not merge this PR as-is") {
		t.Fatalf("expected merge warning in body, got:\n%s", body)
	}
	if !strings.Contains(body, "latest decision: `continue`") {
		t.Fatalf("expected latest round decision in body, got:\n%s", body)
	}
}

func TestEnsureTerminalFinalSummaryBackfillsMissingRootSummary(t *testing.T) {
	runRoot := t.TempDir()
	roundDir := filepath.Join(runRoot, "round-01")
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte(`{"decision":"stop","reason":"ready","confidence":0.95}`), 0o644); err != nil {
		t.Fatal(err)
	}
	record := RoundRecord{
		Round:   1,
		Summary: "round-summary.md",
		Status: RoundStatus{
			Decision: "stop",
			Reason:   "ready",
		},
	}
	recordBytes, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round.json"), append(recordBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{
		config:  ReviewConfig{RunID: "run-1"},
		runRoot: runRoot,
		lastDelivery: &DeliveryResult{
			Mode:             ModePR,
			PushedRefspec:    "candidate:deepreview/feature/test/run-1",
			PRURL:            "https://example.com/olliecrow/test/pull/123",
			Incomplete:       true,
			IncompleteReason: "required check still fails on an earlier commit in the PR range",
		},
	}

	if err := o.ensureTerminalFinalSummary("main", "candidate", nil); err != nil {
		t.Fatalf("ensureTerminalFinalSummary failed: %v", err)
	}

	finalSummaryBytes, err := os.ReadFile(filepath.Join(runRoot, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing backfilled final summary: %v", err)
	}
	finalSummary := string(finalSummaryBytes)
	if !strings.Contains(finalSummary, "- delivery: `incomplete-draft`") {
		t.Fatalf("expected incomplete delivery marker, got:\n%s", finalSummary)
	}
	if !strings.Contains(finalSummary, "required check still fails on an earlier commit in the PR range") {
		t.Fatalf("expected incomplete reason in final summary, got:\n%s", finalSummary)
	}
}

func TestEnsureTerminalFinalSummaryBackfillsMissingRootSummaryForIncompleteYolo(t *testing.T) {
	runRoot := t.TempDir()
	roundDir := filepath.Join(runRoot, "round-01")
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte(`{"decision":"stop","reason":"ready","confidence":0.95}`), 0o644); err != nil {
		t.Fatal(err)
	}
	record := RoundRecord{
		Round:   1,
		Summary: "round-summary.md",
		Status: RoundStatus{
			Decision: "stop",
			Reason:   "ready",
		},
	}
	recordBytes, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round.json"), append(recordBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{
		config:  ReviewConfig{RunID: "run-1"},
		runRoot: runRoot,
		lastDelivery: &DeliveryResult{
			Mode:             ModeYolo,
			Incomplete:       true,
			IncompleteReason: "yolo should not publish",
		},
	}

	if err := o.ensureTerminalFinalSummary("main", "candidate", nil); err != nil {
		t.Fatalf("ensureTerminalFinalSummary failed: %v", err)
	}

	finalSummaryBytes, err := os.ReadFile(filepath.Join(runRoot, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing backfilled final summary: %v", err)
	}
	finalSummary := string(finalSummaryBytes)
	if !strings.Contains(finalSummary, "- delivery: `incomplete`") {
		t.Fatalf("expected incomplete yolo marker, got:\n%s", finalSummary)
	}
	if strings.Contains(finalSummary, "- push refspec:") {
		t.Fatalf("did not expect push refspec for incomplete yolo summary, got:\n%s", finalSummary)
	}
}

func TestReadPromptDeliveryResultDoesNotRequirePushMetadata(t *testing.T) {
	resultPath := filepath.Join(t.TempDir(), "delivery-result.json")
	if err := os.WriteFile(resultPath, []byte("{\n  \"mode\": \"pr\",\n  \"incomplete\": false\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := readPromptDeliveryResult(resultPath, "pr")
	if err != nil {
		t.Fatalf("readPromptDeliveryResult failed: %v", err)
	}
	if result.Mode != "pr" {
		t.Fatalf("unexpected mode: %q", result.Mode)
	}
	if result.DeliveryBranch != "" {
		t.Fatalf("expected empty delivery branch, got %q", result.DeliveryBranch)
	}
	if result.Incomplete {
		t.Fatal("expected complete delivery result")
	}
}

func TestWriteFinalSummaryAlsoWritesRunHealthArtifacts(t *testing.T) {
	runRoot := t.TempDir()
	roundDir := filepath.Join(runRoot, "round-01")
	if err := os.MkdirAll(filepath.Join(runRoot, "delivery"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "review-01.md"), []byte("# review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("# round summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte("{\"decision\":\"stop\",\"reason\":\"done\",\"confidence\":0.9}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round.json"), []byte("{\"round\":1,\"summary\":\"round-summary.md\",\"status\":{\"decision\":\"stop\",\"reason\":\"done\",\"confidence\":0.9}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "pr-title.txt"), []byte("deepreview: sample\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "pr-body.md"), []byte("## summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "delivery", "delivery-result.json"), []byte("{\"mode\":\"pr\",\"incomplete\":false}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "delivery", "deliver.stderr.log"), []byte("2026-03-23T14:10:28Z  WARN sample warning\n2026-03-23T14:10:29Z ERROR sample error\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{
		config:  ReviewConfig{RunID: "run-1"},
		runRoot: runRoot,
	}
	delivery := DeliveryResult{
		Mode:          ModePR,
		PushedRefspec: "candidate:deepreview/main/run-1",
		PRURL:         "https://example.com/pr/1",
	}
	summaries := []string{filepath.Join(roundDir, "round-summary.md")}

	if err := o.writeFinalSummary(delivery, summaries); err != nil {
		t.Fatalf("writeFinalSummary failed: %v", err)
	}

	finalSummaryBytes, err := os.ReadFile(filepath.Join(runRoot, "final-summary.md"))
	if err != nil {
		t.Fatalf("missing final-summary.md: %v", err)
	}
	finalSummary := string(finalSummaryBytes)
	if !strings.Contains(finalSummary, "## run health") {
		t.Fatalf("expected run health section in final summary, got:\n%s", finalSummary)
	}
	if !strings.Contains(finalSummary, "- stderr signal counts: warnings=`1`, errors=`1`") {
		t.Fatalf("expected stderr signal counts in final summary, got:\n%s", finalSummary)
	}

	healthJSON, err := os.ReadFile(filepath.Join(runRoot, runHealthJSONName))
	if err != nil {
		t.Fatalf("missing run-health.json: %v", err)
	}
	var health runHealthReport
	if err := json.Unmarshal(healthJSON, &health); err != nil {
		t.Fatalf("parse run-health.json: %v", err)
	}
	if health.CompletedRounds != 1 {
		t.Fatalf("expected completed rounds 1, got %d", health.CompletedRounds)
	}
	if health.Stderr.WarningLines != 1 || health.Stderr.ErrorLines != 1 {
		t.Fatalf("unexpected stderr counts: %+v", health.Stderr)
	}
	if !health.Artifacts.DeliveryResultPresent || !health.Artifacts.PRTitlePresent || !health.Artifacts.PRBodyPresent {
		t.Fatalf("expected delivery artifacts to be present, got %+v", health.Artifacts)
	}

	healthMD, err := os.ReadFile(filepath.Join(runRoot, runHealthMDName))
	if err != nil {
		t.Fatalf("missing run-health.md: %v", err)
	}
	if !strings.Contains(string(healthMD), "## stderr overview") {
		t.Fatalf("expected stderr overview in run-health.md, got:\n%s", string(healthMD))
	}
}

func TestEnsureTerminalFinalSummaryBackfillsRunHealthArtifactsWhenSummaryAlreadyExists(t *testing.T) {
	runRoot := t.TempDir()
	roundDir := filepath.Join(runRoot, "round-01")
	if err := os.MkdirAll(filepath.Join(runRoot, "delivery"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(roundDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "final-summary.md"), []byte("# final summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "review-01.md"), []byte("# review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-summary.md"), []byte("# round summary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round-status.json"), []byte("{\"decision\":\"stop\",\"reason\":\"done\",\"confidence\":0.9}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roundDir, "round.json"), []byte("{\"round\":1,\"summary\":\"round-summary.md\",\"status\":{\"decision\":\"stop\",\"reason\":\"done\",\"confidence\":0.9}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "delivery", "delivery-result.json"), []byte("{\"mode\":\"pr\",\"incomplete\":false}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "delivery", "deliver.stderr.log"), []byte("WARN sample warning\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &Orchestrator{
		config:  ReviewConfig{RunID: "run-1"},
		runRoot: runRoot,
		lastDelivery: &DeliveryResult{
			Mode: ModePR,
		},
	}

	if err := o.ensureTerminalFinalSummary("main", "candidate", nil); err != nil {
		t.Fatalf("ensureTerminalFinalSummary failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runRoot, runHealthJSONName)); err != nil {
		t.Fatalf("expected backfilled run-health.json, err=%v", err)
	}
	healthMD, err := os.ReadFile(filepath.Join(runRoot, runHealthMDName))
	if err != nil {
		t.Fatalf("expected backfilled run-health.md, err=%v", err)
	}
	if !strings.Contains(string(healthMD), "- stderr logs: `1` total, `1` non-empty") {
		t.Fatalf("expected stderr summary in backfilled run-health.md, got:\n%s", string(healthMD))
	}
}

func TestBasePRTitleFromChangesUsesTopAreaAndFileCount(t *testing.T) {
	title := basePRTitleFromChanges([]string{"cmd/a.go", "cmd/b.go", "internal/x.go"})
	if title != "deepreview: cmd updates (3 files)" {
		t.Fatalf("unexpected base title: %q", title)
	}
}

func TestBasePRTitleFromChangesHandlesRootOnlyChanges(t *testing.T) {
	title := basePRTitleFromChanges([]string{"README.md", "go.mod"})
	if title != "deepreview: review updates (2 files)" {
		t.Fatalf("unexpected base title for root-only changes: %q", title)
	}
}

func TestCountChangedAreasDeduplicatesPathsInTitleAndSummary(t *testing.T) {
	paths := []string{"cmd/a.go", " cmd/a.go ", "", "internal/x.go", "internal/y.go", "internal/x.go", "README.md"}
	areas, total := countChangedAreas(paths)
	if total != 4 {
		t.Fatalf("expected 4 unique files, got %d", total)
	}
	if len(areas) != 3 || areas[0].area != "internal" || areas[0].count != 2 || areas[1].area != "cmd" || areas[1].count != 1 || areas[2].area != "repo root" || areas[2].count != 1 {
		t.Fatalf("unexpected changed areas: %+v", areas)
	}
	if got := basePRTitleFromChanges(paths); got != "deepreview: internal updates (4 files)" {
		t.Fatalf("unexpected deduplicated PR title: %q", got)
	}
	if got := summarizeChangedAreas(paths, 6); got != "`internal` (2), `cmd` (1), `repo root` (1)" {
		t.Fatalf("unexpected deduplicated area summary: %q", got)
	}
	if got := summarizeChangedAreas([]string{" ", ""}, 6); got != "none" {
		t.Fatalf("expected none for blank-only changed files, got %q", got)
	}
}

func TestEvaluateRoundLoopControlContinueAlwaysContinues(t *testing.T) {
	control := evaluateRoundLoopControl(RoundStatus{Decision: "continue", Reason: "more work"}, false, 0)
	if !control.shouldContinue {
		t.Fatal("expected continue decision to force another round")
	}
}

func TestEvaluateRoundLoopControlReviewsRepositoryChanges(t *testing.T) {
	control := evaluateRoundLoopControl(RoundStatus{Decision: "stop", Reason: "looks good"}, true, 3)
	if !control.shouldContinue {
		t.Fatal("expected repository changes to require another review round")
	}
	if !strings.Contains(control.message, "3 repository change(s)") {
		t.Fatalf("expected change-driven message, got %q", control.message)
	}
}

func TestEvaluateRoundLoopControlCleanStopTerminates(t *testing.T) {
	control := evaluateRoundLoopControl(RoundStatus{Decision: "stop", Reason: "looks good"}, false, 0)
	if control.shouldContinue {
		t.Fatal("expected clean stop decision to end the loop")
	}
	if !strings.Contains(control.message, "no repository changes") {
		t.Fatalf("expected clean-stop message, got %q", control.message)
	}
}

func TestPromptRetryKeepsDistinctAttemptLogs(t *testing.T) {
	fakeBin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "stalled")
	writeExecutable(t, filepath.Join(fakeBin, "codex"), `#!/bin/sh
set -eu
cat >/dev/null
if [ ! -f "$STALL_MARKER" ]; then
  : > "$STALL_MARKER"
  printf '%s\n' '{"type":"thread.started","thread_id":"thread-stall"}'
  exec /bin/sleep 5
fi
printf '%s\n' '{"type":"thread.started","thread_id":"thread-ok"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
`)
	writeExecutable(t, filepath.Join(fakeBin, "multicodex"), "#!/bin/sh\nset -eu\ncmd=\"$1\"\nshift\ncase \"$cmd\" in\n  exec) exec codex exec \"$@\" ;;\n  *) echo unexpected >&2; exit 1 ;;\nesac\n")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STALL_MARKER", marker)
	logPrefix := filepath.Join(t.TempDir(), "logs", "codex")
	state := NewSharedProgressState()
	o := &Orchestrator{
		config: ReviewConfig{
			ReviewInactivity:   300 * time.Millisecond,
			ReviewActivityPoll: 50 * time.Millisecond,
			ReviewMaxRestarts:  1,
			CodexBin:           "codex",
		},
		codexRunner: CodexRunner{CodexBin: "codex", Timeout: 8 * time.Second, RetainRawLogs: true},
		reporter:    NewTUIProgressReporter(state),
	}
	result, restarts, err := o.runPromptWithWatchdog(
		context.Background(),
		monitoredPromptRequest{
			label:     "prompt",
			cwd:       t.TempDir(),
			prompt:    "hello",
			logPrefix: logPrefix,
			monitoredPaths: []string{
				logPrefix + ".stdout.jsonl",
				logPrefix + ".stderr.log",
			},
		},
		monitoredPromptCallbacks{},
	)
	if err != nil {
		t.Fatalf("watchdog retry failed: %v", err)
	}
	if restarts != 1 {
		t.Fatalf("restarts = %d", restarts)
	}
	if o.InactivityRestarts() != 1 {
		t.Fatalf("orchestrator inactivity restarts = %d, want 1", o.InactivityRestarts())
	}
	if snap := state.Snapshot(); snap.InactivityRestarts != 1 {
		t.Fatalf("progress snapshot inactivity restarts = %d, want 1", snap.InactivityRestarts)
	}
	if result.ThreadID != "thread-ok" {
		t.Fatalf("thread id = %q", result.ThreadID)
	}
	first, err := os.ReadFile(logPrefix + ".stdout.jsonl")
	if err != nil {
		t.Fatalf("read first attempt log: %v", err)
	}
	if !strings.Contains(string(first), "thread-stall") || strings.Contains(string(first), "thread-ok") {
		t.Fatalf("first attempt log = %q", first)
	}
	second, err := os.ReadFile(logPrefix + ".attempt-2.stdout.jsonl")
	if err != nil {
		t.Fatalf("read second attempt log: %v", err)
	}
	if !strings.Contains(string(second), "thread-ok") {
		t.Fatalf("second attempt log = %q", second)
	}
}

func TestPublicationEndpointRejectsExtraOrRewrittenDestinations(t *testing.T) {
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	other := filepath.Join(td, "other.git")
	repo := filepath.Join(td, "repo")
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "init", "--bare", other)
	runGitTest(t, td, "clone", remote, repo)
	runGitTest(t, td, "-C", repo, "config", "user.email", "test@example.com")
	runGitTest(t, td, "-C", repo, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", repo, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", repo, "add", "README.md")
	runGitTest(t, td, "-C", repo, "commit", "-m", "seed")
	runGitTest(t, td, "-C", repo, "push", "-u", "origin", "main")
	sourceSHA := strings.TrimSpace(runGitTest(t, td, "-C", repo, "rev-parse", "HEAD"))
	orchestrator := &Orchestrator{
		config:                ReviewConfig{GitBin: "git", SourceBranch: "main"},
		managedRepoPath:       repo,
		publicationEndpoint:   remote,
		preparedSourceSHA:     sourceSHA,
		preparedDefaultSHA:    sourceSHA,
		preparedDefaultBranch: "main",
	}
	if err := orchestrator.confirmPreparedPublication(); err != nil {
		t.Fatalf("prepared endpoint should match: %v", err)
	}

	cases := []struct {
		name  string
		set   [][]string
		unset [][]string
	}{
		{
			name:  "second pushurl",
			set:   [][]string{{"config", "--add", "remote.origin.pushurl", remote}, {"config", "--add", "remote.origin.pushurl", other}},
			unset: [][]string{{"config", "--unset-all", "remote.origin.pushurl"}},
		},
		{
			name:  "second url",
			set:   [][]string{{"config", "--add", "remote.origin.url", other}},
			unset: [][]string{{"config", "--unset", "remote.origin.url", "^" + regexp.QuoteMeta(other) + "$"}},
		},
		{
			name:  "pushInsteadOf rewrite",
			set:   [][]string{{"config", "url." + other + ".pushInsteadOf", remote}},
			unset: [][]string{{"config", "--unset", "url." + other + ".pushInsteadOf"}},
		},
		{
			name:  "insteadOf rewrite",
			set:   [][]string{{"config", "url." + other + ".insteadOf", remote}},
			unset: [][]string{{"config", "--unset", "url." + other + ".insteadOf"}},
		},
	}
	for _, tc := range cases {
		for _, args := range tc.set {
			runGitTest(t, td, append([]string{"-C", repo}, args...)...)
		}
		err := orchestrator.confirmPreparedPublication()
		if err == nil {
			t.Fatalf("%s: publication was confirmed", tc.name)
		}
		if strings.Contains(err.Error(), other) {
			t.Fatalf("%s: error included the destination: %s", tc.name, err.Error())
		}
		for _, args := range tc.unset {
			runGitTest(t, td, append([]string{"-C", repo}, args...)...)
		}
		if err := orchestrator.confirmPreparedPublication(); err != nil {
			t.Fatalf("%s: restored endpoint should match: %v", tc.name, err)
		}
	}
}

func TestWrapDeepReviewErrorPreservesCanceledErrors(t *testing.T) {
	cmdErr := &CommandExecutionError{
		Message:  "command canceled: codex",
		Code:     130,
		Canceled: true,
	}
	wrapped := WrapDeepReviewError("independent review stage failed: worker-01 error: %w", cmdErr)
	if !errors.Is(wrapped, ErrDeepReview) {
		t.Fatalf("expected wrapped error to match ErrDeepReview")
	}
	var gotCmd *CommandExecutionError
	if !errors.As(wrapped, &gotCmd) || !gotCmd.Canceled {
		t.Fatalf("expected wrapped error to unwrap to canceled CommandExecutionError, got %v", wrapped)
	}
	if !isInterruptError(wrapped) {
		t.Fatalf("expected wrapped error to satisfy isInterruptError")
	}

	wrappedCtx := WrapDeepReviewError("query failed: %w", context.Canceled)
	if !errors.Is(wrappedCtx, context.Canceled) || !errors.Is(wrappedCtx, ErrDeepReview) || !isInterruptError(wrappedCtx) {
		t.Fatalf("expected wrapped context.Canceled to preserve ErrDeepReview and interrupt classification")
	}

	hiddenCause := wrapDeepReviewErrorCause(cmdErr, "publication remote URL is unavailable")
	if hiddenCause.Error() != "publication remote URL is unavailable" {
		t.Fatalf("unexpected message: %q", hiddenCause.Error())
	}
	if !isInterruptError(hiddenCause) || !errors.Is(hiddenCause, ErrDeepReview) {
		t.Fatalf("expected cause-only wrapper to preserve interrupt classification and ErrDeepReview")
	}
}

func TestOrchestratorRunInterruptSkipsDraftPRAndSetsCanceledOutcome(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+"/bin")
	t.Setenv(envRequireMulticodex, "")

	td := t.TempDir()
	remote := filepath.Join(td, "origin.git")
	runGitTest(t, td, "init", "--bare", remote)

	work := filepath.Join(td, "work")
	runGitTest(t, td, "clone", remote, work)
	runGitTest(t, td, "-C", work, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", work, "add", "README.md")
	runGitTest(t, td, "-C", work, "commit", "-m", "initial")
	runGitTest(t, td, "-C", work, "branch", "-M", "main")
	runGitTest(t, td, "-C", work, "push", "-u", "origin", "main")
	runGitTest(t, td, "-C", remote, "symbolic-ref", "HEAD", "refs/heads/main")

	startedFile := filepath.Join(td, "codex.started")
	ghCalledFile := filepath.Join(td, "gh.called")
	fakeCodex := filepath.Join(td, "fake-codex.sh")
	fakeGH := filepath.Join(td, "fake-gh.sh")
	writeShellScript(t, fakeCodex, "#!/bin/sh\nset -eu\nprintf 'started\\n' > "+shellSingleQuote(startedFile)+"\nexec sleep 30\n")
	writeShellScript(t, fakeGH, "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$*\" >> "+shellSingleQuote(ghCalledFile)+"\nexit 0\n")

	workspace := filepath.Join(td, "workspace")
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	cfg := ReviewConfig{
		Repo:               work,
		SourceBranch:       "main",
		Concurrency:        1,
		MaxRounds:          1,
		Mode:               ModeYolo,
		WorkspaceRoot:      workspace,
		RunID:              "20260323T120000Z-cancel",
		CodexBin:           fakeCodex,
		GitBin:             "git",
		GhBin:              fakeGH,
		CodexTimeout:       30 * time.Second,
		ReviewInactivity:   30 * time.Second,
		ReviewActivityPoll: 100 * time.Millisecond,
		ReviewMaxRestarts:  0,
		TrustRepo:          true,
		CommitIdentity:     CommitIdentity{Name: "Test User", Email: "test@example.com"},
	}
	orchestrator, err := NewOrchestrator(cfg, reporter)
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	// Force GitHub PR mode so draft PR publication would trigger if not skipped on cancel.
	orchestrator.config.Mode = ModePR
	orchestrator.repoIdentity = RepoIdentity{
		SourceType:  RepoSourceGitHub,
		Owner:       "owner",
		Name:        "repo",
		CloneSource: remote,
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	session := newProcessSession()
	runCtx = contextWithProcessSession(runCtx, session)
	orchestrator.commandCtx = runCtx

	done := make(chan error, 1)
	go func() {
		done <- orchestrator.Run()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case earlyErr := <-done:
			t.Fatalf("orchestrator exited before codex started: %v", earlyErr)
		default:
		}
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(startedFile); err != nil {
		cancelRun()
		t.Fatalf("fake codex never started: %v", err)
	}

	cancelRun()
	session.terminateProcesses()

	runErr := <-done
	if !isInterruptError(runErr) {
		t.Fatalf("expected interrupt error from Run, got %v", runErr)
	}
	if code := reviewExitCode(runErr, false); code != 130 {
		t.Fatalf("expected exit code 130, got %d", code)
	}
	if got := orchestrator.Outcome(); got != outcomeCanceled {
		t.Fatalf("expected outcome %q, got %q", outcomeCanceled, got)
	}
	if orchestrator.LastDelivery() != nil {
		t.Fatalf("expected no delivery on cancel, got %+v", orchestrator.LastDelivery())
	}
	if _, err := os.Stat(ghCalledFile); !os.IsNotExist(err) {
		t.Fatalf("expected gh not to be called for draft PR on cancel, err=%v", err)
	}
	snap := state.Snapshot()
	if snap.Success == nil || *snap.Success || snap.FinalMessage != "run canceled by user" {
		t.Fatalf("expected canceled RunFinished summary, got success=%v message=%q", snap.Success, snap.FinalMessage)
	}
}

func TestGitStatusActivitySignatureUsesNoOptionalLocks(t *testing.T) {
	td := t.TempDir()
	argsFile := filepath.Join(td, "git-args.txt")
	envFile := filepath.Join(td, "git-env.txt")
	fakeGit := filepath.Join(td, "fake-git.sh")
	writeShellScript(t, fakeGit, "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$*\" > "+shellSingleQuote(argsFile)+"\nprintf '%s\\n' \"${GIT_OPTIONAL_LOCKS:-}\" > "+shellSingleQuote(envFile)+"\nprintf ' M file.go\\n'\n")

	orchestrator := &Orchestrator{
		config: ReviewConfig{GitBin: fakeGit},
	}
	sig, ok := orchestrator.gitStatusActivitySignature(context.Background(), td)
	if !ok {
		t.Fatal("expected gitStatusActivitySignature to succeed")
	}
	if strings.TrimSpace(sig) != "M file.go" {
		t.Fatalf("unexpected signature: %q", sig)
	}
	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argsBytes), "--no-optional-locks") {
		t.Fatalf("expected --no-optional-locks in git args, got %q", string(argsBytes))
	}
	envBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(envBytes)) != "0" {
		t.Fatalf("expected GIT_OPTIONAL_LOCKS=0, got %q", strings.TrimSpace(string(envBytes)))
	}
}

func TestWatchdogParentCancelWinsOverInactivityTick(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+"/bin")
	t.Setenv(envRequireMulticodex, "")

	td := t.TempDir()
	fakeCodex := filepath.Join(td, "fake-codex.sh")
	writeShellScript(t, fakeCodex, "#!/bin/sh\nset -eu\nexec sleep 30\n")

	orchestrator := &Orchestrator{
		config: ReviewConfig{
			GitBin:             "git",
			ReviewInactivity:   1 * time.Millisecond,
			ReviewActivityPoll: 1 * time.Millisecond,
			ReviewMaxRestarts:  2,
		},
		codexRunner: CodexRunner{
			CodexBin: fakeCodex,
			Timeout:  10 * time.Second,
		},
	}

	parentCtx, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	_, err = orchestrator.runPromptAttemptWithWatchdog(
		parentCtx,
		monitoredPromptRequest{
			label:     "worker-01",
			cwd:       td,
			prompt:    "hello",
			logPrefix: filepath.Join(td, "logs", "codex"),
		},
		promptWatchdogPolicy{
			inactivity:   1 * time.Millisecond,
			pollInterval: 1 * time.Millisecond,
			maxRestarts:  2,
		},
		nil,
	)
	if err == nil {
		t.Fatal("expected cancel error, got nil")
	}
	var inactivityErr *promptInactivityError
	if errors.As(err, &inactivityErr) {
		t.Fatalf("parent cancel must win over promptInactivityError, got %v", err)
	}
	if !isInterruptError(err) {
		t.Fatalf("expected interrupt error when parent is canceled, got %v", err)
	}
}

func TestDiscoverCompletedRoundSummariesSortsNumerically(t *testing.T) {
	runRoot := t.TempDir()
	for _, tc := range []struct {
		dir   string
		round int
	}{
		{dir: "round-100", round: 100},
		{dir: "round-11", round: 11},
		{dir: "round-02", round: 2},
	} {
		dirPath := filepath.Join(runRoot, tc.dir)
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirPath, "round-summary.md"), []byte("# summary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		payload := fmt.Sprintf(`{"round":%d,"summary":"round-summary.md","status":{"decision":"continue","reason":"ok"}}`, tc.round)
		if err := os.WriteFile(filepath.Join(dirPath, "round.json"), []byte(payload+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	orchestrator := &Orchestrator{runRoot: runRoot}
	summaries, err := orchestrator.discoverCompletedRoundSummaries()
	if err != nil {
		t.Fatalf("discoverCompletedRoundSummaries failed: %v", err)
	}
	want := []string{
		filepath.Join(runRoot, "round-02", "round-summary.md"),
		filepath.Join(runRoot, "round-11", "round-summary.md"),
		filepath.Join(runRoot, "round-100", "round-summary.md"),
	}
	if len(summaries) != len(want) {
		t.Fatalf("expected %d summaries, got %v", len(want), summaries)
	}
	for i := range want {
		if summaries[i] != want[i] {
			t.Fatalf("summary[%d] = %q, want %q", i, summaries[i], want[i])
		}
	}
}

func TestReadRoundStatusRejectsNullConfidence(t *testing.T) {
	for _, payload := range []string{
		`{"decision":"stop","reason":"done","confidence":null}`,
		`{"decision":null,"reason":"done"}`,
		`{"decision":"stop","reason":null}`,
		`{"decision":"stop","reason":"done","next_focus":null}`,
	} {
		if _, err := readRoundStatusFromBytes([]byte(payload)); err == nil {
			t.Fatalf("expected error for payload %s", payload)
		}
	}
}

func TestReadPromptDeliveryResultRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delivery-result.json")
	if err := os.WriteFile(path, []byte(`{"mode":"pr","incomplete":false,"extra_field":"unexpected"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPromptDeliveryResult(path, ModePR); err == nil {
		t.Fatal("expected unknown field in delivery-result.json to be rejected")
	}
}

func TestAcquireRunLockReclaimsZeroByteLockImmediately(t *testing.T) {
	td := t.TempDir()
	o := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-fresh", SourceBranch: "feature/a"},
	}
	lockPath := o.runLockFilePath()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// Create a brand-new 0-byte lock file; it must not wedge the branch for 12h.
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := o.acquireRunLock(); err != nil {
		t.Fatalf("expected 0-byte lock to be reclaimed immediately, got: %v", err)
	}
	defer o.releaseRunLock()

	assertPerm(t, lockPath, privateFileMode)
	payload, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read reclaimed lock: %v", err)
	}
	var record runLockRecord
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatalf("parse reclaimed lock: %v", err)
	}
	if record.RunID != "run-fresh" {
		t.Fatalf("expected run-fresh, got %q", record.RunID)
	}
}

func TestReleaseRunLockVerifiesRunIDAndInode(t *testing.T) {
	td := t.TempDir()
	first := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-1", SourceBranch: "feature/a"},
	}
	if err := first.acquireRunLock(); err != nil {
		t.Fatalf("first acquireRunLock failed: %v", err)
	}
	lockPath := first.runLockFilePath()

	// Simulate another run replacing the lock file (new inode + new RunID).
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	second := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		config:        ReviewConfig{RunID: "run-2", SourceBranch: "feature/a"},
	}
	if err := second.acquireRunLock(); err != nil {
		t.Fatalf("second acquireRunLock failed: %v", err)
	}
	defer second.releaseRunLock()

	// First release must NOT remove second's lock.
	first.releaseRunLock()
	payload, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("first.releaseRunLock removed another run's lock: %v", err)
	}
	var record runLockRecord
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatalf("parse surviving lock: %v", err)
	}
	if record.RunID != "run-2" {
		t.Fatalf("expected run-2 lock to survive, got %q", record.RunID)
	}

	// Second release must remove its own lock cleanly.
	second.releaseRunLock()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected second.releaseRunLock to remove its own lock, err=%v", err)
	}
}

func TestNamespaceSegmentsCanonicalizesGitHubSlugCase(t *testing.T) {
	upper := RepoIdentity{SourceType: RepoSourceGitHub, Owner: "ExampleOrg", Name: "MyRepo"}
	lower := RepoIdentity{SourceType: RepoSourceGitHub, Owner: "exampleorg", Name: "myrepo"}

	uSegs := upper.NamespaceSegments()
	lSegs := lower.NamespaceSegments()
	if strings.Join(uSegs, "/") != strings.Join(lSegs, "/") {
		t.Fatalf("expected case-normalized namespace segments to match: upper=%v lower=%v", uSegs, lSegs)
	}
	if strings.Join(uSegs, "/") != "github/exampleorg/myrepo" {
		t.Fatalf("unexpected segments: %v", uSegs)
	}

	td := t.TempDir()
	first := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  upper,
		config:        ReviewConfig{RunID: "run-upper", SourceBranch: "feature/case"},
	}
	second := Orchestrator{
		workspaceRoot: td,
		repoIdentity:  lower,
		config:        ReviewConfig{RunID: "run-lower", SourceBranch: "feature/case"},
	}
	if err := first.acquireRunLock(); err != nil {
		t.Fatalf("first acquireRunLock failed: %v", err)
	}
	defer first.releaseRunLock()
	if err := second.acquireRunLock(); err == nil {
		second.releaseRunLock()
		t.Fatal("expected Org/Repo and org/repo to share the same run lock")
	}
}

func TestValidatePublishableDeliveryRefCachesUnchangedRef(t *testing.T) {
	o, repoPath, sourceSHA := newPrivacyScanOrchestrator(t)
	o.runRoot = t.TempDir()
	repoParent := filepath.Dir(repoPath)

	runGitTest(t, repoParent, "-C", repoPath, "checkout", "-B", "candidate", sourceSHA)
	if err := os.WriteFile(filepath.Join(repoPath, "notes.txt"), []byte("clean change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repoParent, "-C", repoPath, "add", "notes.txt")
	runGitTest(t, repoParent, "-C", repoPath, "commit", "-m", "clean change")
	head1 := strings.TrimSpace(runGitTest(t, repoParent, "-C", repoPath, "rev-parse", "candidate"))

	diffLog := filepath.Join(t.TempDir(), "diff.log")
	fakeGit := filepath.Join(t.TempDir(), "counting-git.sh")
	writeShellScript(t, fakeGit, "#!/bin/sh\nset -eu\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"--unified=0\" ]; then\n    printf 'diff\\n' >> "+shellSingleQuote(diffLog)+"\n    break\n  fi\ndone\nexec git \"$@\"\n")
	o.config.GitBin = fakeGit

	files1, err := o.validatePublishableDeliveryRef("feature/test", "origin/feature/test", head1, "candidate", "candidate")
	if err != nil {
		t.Fatalf("first validatePublishableDeliveryRef failed: %v", err)
	}
	files2, err := o.validatePublishableDeliveryRef("feature/test", "origin/feature/test", head1, "candidate", "candidate")
	if err != nil {
		t.Fatalf("second validatePublishableDeliveryRef failed: %v", err)
	}
	if strings.Join(files1, ",") != strings.Join(files2, ",") {
		t.Fatalf("cached changed files mismatch: %v vs %v", files1, files2)
	}
	data, err := os.ReadFile(diffLog)
	if err != nil {
		t.Fatalf("read diff log: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(data)), "\n")); count != 1 {
		t.Fatalf("expected second unchanged validation to use cache (1 diff total), got %d", count)
	}

	// Advancing candidate invalidates the cache and forces re-validation.
	if err := os.WriteFile(filepath.Join(repoPath, "notes.txt"), []byte("second clean change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repoParent, "-C", repoPath, "add", "notes.txt")
	runGitTest(t, repoParent, "-C", repoPath, "commit", "-m", "second clean change")
	head2 := strings.TrimSpace(runGitTest(t, repoParent, "-C", repoPath, "rev-parse", "candidate"))
	if _, err := o.validatePublishableDeliveryRef("feature/test", "origin/feature/test", head2, "candidate", "candidate"); err != nil {
		t.Fatalf("third validatePublishableDeliveryRef failed: %v", err)
	}
	data, err = os.ReadFile(diffLog)
	if err != nil {
		t.Fatalf("read diff log after advance: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(data)), "\n")); count < 2 {
		t.Fatalf("expected validation to re-run after candidate advanced, got %d diff calls", count)
	}
}

func TestRunDeliveryStageYoloFilesystemRemoteOmitsGitHubCommitsURL(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+"/bin")
	t.Setenv(envRequireMulticodex, "")

	td := t.TempDir()
	remote := filepath.Join(td, "origin.git")
	runGitTest(t, td, "init", "--bare", remote)

	work := filepath.Join(td, "work")
	runGitTest(t, td, "clone", remote, work)
	runGitTest(t, td, "-C", work, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", work, "add", "README.md")
	runGitTest(t, td, "-C", work, "commit", "-m", "initial")
	runGitTest(t, td, "-C", work, "branch", "-M", "main")
	runGitTest(t, td, "-C", work, "push", "-u", "origin", "main")
	runGitTest(t, td, "-C", remote, "symbolic-ref", "HEAD", "refs/heads/main")
	sourceSHA := strings.TrimSpace(runGitTest(t, td, "-C", work, "rev-parse", "HEAD"))

	fakeCodex := filepath.Join(td, "fake-codex.sh")
	writeShellScript(t, fakeCodex, `#!/bin/sh
set -eu
cat >/dev/null
mkdir -p .deepreview/artifacts
printf '{"mode":"yolo","incomplete":false}\n' > .deepreview/artifacts/delivery-result.json
printf '{"type":"thread.started","thread_id":"thread-yolo-fs"}\n'
`)

	workspace := filepath.Join(td, "workspace")
	cfg := ReviewConfig{
		Repo:               work,
		SourceBranch:       "main",
		Concurrency:        1,
		MaxRounds:          1,
		Mode:               ModeYolo,
		WorkspaceRoot:      workspace,
		RunID:              "20260323T120000Z-yolofs",
		CodexBin:           fakeCodex,
		GitBin:             "git",
		GhBin:              "gh",
		CodexTimeout:       30 * time.Second,
		ReviewInactivity:   30 * time.Second,
		ReviewActivityPoll: 100 * time.Millisecond,
		TrustRepo:          true,
		CommitIdentity:     CommitIdentity{Name: "Test User", Email: "test@example.com"},
	}
	o, err := NewOrchestrator(cfg, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	if err := o.ensureRunRoot(); err != nil {
		t.Fatal(err)
	}
	if err := CloneFresh(o.managedRepoPath, o.repoIdentity.CloneSource, o.config.GitBin); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureManagedGitIdentity(o.managedRepoPath, o.config.GitBin, cfg.CommitIdentity); err != nil {
		t.Fatal(err)
	}
	o.preparedSourceSHA = sourceSHA
	o.preparedDefaultSHA = sourceSHA
	o.preparedDefaultBranch = "main"
	o.publicationEndpoint = remote

	candidateBranch := o.candidateBranchName("main", cfg.RunID)
	runGitTest(t, td, "-C", o.managedRepoPath, "checkout", "-B", candidateBranch, sourceSHA)
	if err := os.WriteFile(filepath.Join(o.managedRepoPath, "README.md"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", o.managedRepoPath, "add", "README.md")
	runGitTest(t, td, "-C", o.managedRepoPath, "commit", "-m", "update readme")
	runGitTest(t, td, "-C", o.managedRepoPath, "checkout", "--detach", sourceSHA)

	delivery, err := o.runDeliveryStage("main", candidateBranch, nil, []string{"README.md"})
	if err != nil {
		t.Fatalf("runDeliveryStage failed: %v", err)
	}
	if delivery.Publication != publicationPushed {
		t.Fatalf("expected pushed publication, got %q", delivery.Publication)
	}
	if delivery.CommitsURL != "" {
		t.Fatalf("expected empty CommitsURL for local filesystem remote, got %q", delivery.CommitsURL)
	}
}

func TestRunReviewStageEmitsStageFinishedOnSetupError(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	initCommittedRepo(t, repo)

	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	o := &Orchestrator{
		config: ReviewConfig{
			Concurrency:        1,
			MaxRounds:          1,
			GitBin:             "git",
			SourceBranch:       "main",
			ReviewInactivity:   10 * time.Second,
			ReviewActivityPoll: 100 * time.Millisecond,
		},
		repoIdentity:    RepoIdentity{SourceType: RepoSourceGitHub, Owner: "example", Name: "repo"},
		managedRepoPath: repo,
		runRoot:         filepath.Join(td, "run"),
		reporter:        reporter,
	}
	roundDir := filepath.Join(o.runRoot, "round-01")
	if err := os.MkdirAll(roundDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := o.runReviewStage(1, roundDir, "refs/heads/nonexistent-commit-ref", "main")
	if err == nil {
		t.Fatal("expected setup error for missing candidateHead")
	}
	snap := state.Snapshot()
	if len(snap.Stages) == 0 {
		t.Fatal("expected review stage to be recorded")
	}
	last := snap.Stages[len(snap.Stages)-1]
	if last.Status != "failed" {
		t.Fatalf("expected StageFinished(failed) on setup error, got status=%q", last.Status)
	}
}

func TestValidateMergeReadyPRRespectsContextCancelDuringPoll(t *testing.T) {
	td := t.TempDir()
	fakeGH := filepath.Join(td, "fake-gh.sh")
	writeShellScript(t, fakeGH, `#!/bin/sh
set -eu
printf '{"url":"https://example.com/owner/repo/pull/1","state":"OPEN","isDraft":false,"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN"}\n'
`)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()

	o := &Orchestrator{
		config: ReviewConfig{
			GhBin: fakeGH,
		},
		repoIdentity:    RepoIdentity{SourceType: RepoSourceGitHub, Owner: "owner", Name: "repo"},
		managedRepoPath: td,
		reporter:        &NullProgressReporter{},
		commandCtx:      ctx,
	}

	started := time.Now()
	err := o.validateMergeReadyPR("https://example.com/owner/repo/pull/1")
	elapsed := time.Since(started)
	if !errors.Is(err, context.Canceled) && !isInterruptError(err) {
		t.Fatalf("expected context cancel error, got %v", err)
	}
	if elapsed >= mergeReadyPRPollInterval {
		t.Fatalf("expected cancel to interrupt poll sleep promptly, took %s", elapsed)
	}
}

func TestOrchestratorRunWritesRunHealthOnPostPRCreateValidationFailure(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+"/bin")
	t.Setenv(envRequireMulticodex, "")

	td := t.TempDir()
	remote := filepath.Join(td, "origin.git")
	runGitTest(t, td, "init", "--bare", remote)

	work := filepath.Join(td, "work")
	runGitTest(t, td, "clone", remote, work)
	runGitTest(t, td, "-C", work, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", work, "add", "README.md")
	runGitTest(t, td, "-C", work, "commit", "-m", "initial")
	runGitTest(t, td, "-C", work, "branch", "-M", "main")
	runGitTest(t, td, "-C", work, "push", "-u", "origin", "main")
	runGitTest(t, td, "-C", remote, "symbolic-ref", "HEAD", "refs/heads/main")

	fakeCodex := filepath.Join(td, "fake-codex.sh")
	writeShellScript(t, fakeCodex, `#!/bin/sh
set -eu
prompt=$(cat)
case "$prompt" in
  *"independent review"*)
    mkdir -p .deepreview
    if grep -q "updated content" README.md; then
      printf '%s\n%s\n' '- material_findings_found: no' '- merge_readiness: ready' > .deepreview/review-01.md
    else
      printf '%s\n%s\n' '- material_findings_found: yes' '- merge_readiness: needs_fixes' > .deepreview/review-01.md
    fi
    printf '{"type":"thread.started","thread_id":"thread-review"}\n'
    ;;
  *"prompt 1 of 2"*)
    mkdir -p .deepreview/artifacts
    printf '# triage\n' > .deepreview/artifacts/round-triage.md
    if grep -q "updated content" README.md; then
      printf '{"no_op":true,"items":[]}\n' > .deepreview/artifacts/round-triage.json
    else
      printf '{"no_op":false,"items":[{"id":"fix-1","disposition":"accept","impact":"material","confidence":"high","evidence":"README needs update"}]}\n' > .deepreview/artifacts/round-triage.json
    fi
    printf '# plan\n' > .deepreview/artifacts/round-plan.md
    printf '{"type":"thread.started","thread_id":"thread-exec"}\n'
    ;;
  *"prompt 2 of 2"*)
    if ! grep -q "updated content" README.md; then
      printf 'updated content\n' > README.md
      git add README.md
      git commit -m "fix: update README" >/dev/null
    fi
    mkdir -p .deepreview/artifacts
    printf '# verification\npassed\n' > .deepreview/artifacts/round-verification.md
    printf '# summary\nupdated\n' > .deepreview/artifacts/round-summary.md
    printf '{"decision":"stop","reason":"done","confidence":0.95}\n' > .deepreview/artifacts/round-status.json
    printf '{"type":"thread.started","thread_id":"thread-exec"}\n'
    ;;
  *"delivery-result.json"*)
    mkdir -p .deepreview/artifacts
    printf '{"mode":"pr","incomplete":false}\n' > .deepreview/artifacts/delivery-result.json
    printf '{"type":"thread.started","thread_id":"thread-deliver"}\n'
    ;;
  *)
    echo "unexpected prompt" >&2
    exit 1
    ;;
esac
`)

	fakeGH := filepath.Join(td, "fake-gh.sh")
	writeShellScript(t, fakeGH, `#!/bin/sh
set -eu
if [ "$1" = "pr" ] && [ "$2" = "create" ]; then
  printf 'https://example.com/owner/repo/pull/42\n'
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  printf '{"url":"https://example.com/owner/repo/pull/42","state":"OPEN","isDraft":false,"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}\n'
  exit 0
fi
exit 0
`)

	workspace := filepath.Join(td, "workspace")
	cfg := ReviewConfig{
		Repo:               work,
		SourceBranch:       "main",
		Concurrency:        1,
		MaxRounds:          2,
		Mode:               ModeYolo,
		WorkspaceRoot:      workspace,
		RunID:              "20260323T120000Z-postpr",
		CodexBin:           fakeCodex,
		GitBin:             "git",
		GhBin:              fakeGH,
		CodexTimeout:       30 * time.Second,
		ReviewInactivity:   30 * time.Second,
		ReviewActivityPoll: 100 * time.Millisecond,
		TrustRepo:          true,
		CommitIdentity:     CommitIdentity{Name: "Test User", Email: "test@example.com"},
	}
	o, err := NewOrchestrator(cfg, &NullProgressReporter{})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	o.config.Mode = ModePR
	o.repoIdentity = RepoIdentity{
		SourceType:  RepoSourceGitHub,
		Owner:       "owner",
		Name:        "repo",
		CloneSource: remote,
	}

	err = o.Run()
	if err == nil || !strings.Contains(err.Error(), "not mergeable yet") {
		t.Fatalf("expected post-PR mergeability validation failure, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(o.RunRoot(), runHealthMDName)); statErr != nil {
		t.Fatalf("expected run-health.md to be written on post-PR validation failure: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(o.RunRoot(), runHealthJSONName)); statErr != nil {
		t.Fatalf("expected run-health.json to be written on post-PR validation failure: %v", statErr)
	}
}

func TestSummarizeReviewVerdictCountsMaterialFindings(t *testing.T) {
	markdown := strings.Join([]string{
		"# Independent Review 01",
		"",
		"## Verdict",
		"- `material_findings_found: yes`",
		"- `merge_readiness: needs_fixes`",
		"",
		"## Material Findings",
		"### Race condition in worker cleanup",
		"- Impact: `material`",
		"```markdown",
		"### Not a real finding inside a code block",
		"```",
		"### Unvalidated path segment",
		"- Impact: `material`",
		"",
		"## Verification ideas",
		"### Subheading outside Material Findings",
	}, "\n")

	got := summarizeReviewVerdict("review-01.md", markdown)
	for _, want := range []string{
		"- `review-01.md`",
		"  - `material_findings_found: yes`",
		"  - `merge_readiness: needs_fixes`",
		"  - material findings listed: 2",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in manifest summary, got:\n%s", want, got)
		}
	}

	emptyGot := summarizeReviewVerdict("review-02.md", "# Independent Review 02\n\n## Verdict\n- `material_findings_found: no`\n\n## Material Findings\nNone.\n")
	if !strings.Contains(emptyGot, "  - material findings listed: 0") {
		t.Fatalf("expected 0 material findings listed, got:\n%s", emptyGot)
	}
}

func TestPromptTemplatesMatchOrchestratorVariableContracts(t *testing.T) {
	reviewVars := map[string]string{
		"REPO_SLUG":          "owner/repo",
		"SOURCE_BRANCH":      "feature/test",
		"DEFAULT_BRANCH":     "main",
		"WORKER_ID":          "1",
		"CONCURRENCY":        "4",
		"WORKTREE_PATH":      "/tmp/worktree",
		"OUTPUT_REVIEW_PATH": "/tmp/worktree/.deepreview/artifacts/review-01.md",
		"WORKER_NOTES_PATH":  "/tmp/worktree/.deepreview/artifacts/notes-01.md",
		"REVIEW_MODE_LABEL":  "source-branch change review",
		"REVIEW_MODE_NOTE":   "review note",
		"REVIEW_PROCESS_1":   "step 1",
	}
	executeVars := map[string]string{
		"REPO_SLUG":               "owner/repo",
		"SOURCE_BRANCH":           "feature/test",
		"DEFAULT_BRANCH":          "main",
		"ROUND_NUMBER":            "1",
		"MAX_ROUNDS":              "5",
		"WORKTREE_PATH":           "/tmp/worktree",
		"REVIEW_REPORT_PATHS":     "- /tmp/worktree/.deepreview/review-inputs/review-01.md",
		"REVIEW_INPUT_MANIFEST":   "- `review-01.md`\n  - material findings listed: 0",
		"ROUND_TRIAGE_PATH":       "/tmp/worktree/.deepreview/artifacts/round-triage.md",
		"ROUND_TRIAGE_JSON_PATH":  "/tmp/worktree/.deepreview/artifacts/round-triage.json",
		"ROUND_PLAN_PATH":         "/tmp/worktree/.deepreview/artifacts/round-plan.md",
		"ROUND_VERIFICATION_PATH": "/tmp/worktree/.deepreview/artifacts/round-verification.md",
		"ROUND_STATUS_PATH":       "/tmp/worktree/.deepreview/artifacts/round-status.json",
		"ROUND_SUMMARY_PATH":      "/tmp/worktree/.deepreview/artifacts/round-summary.md",
	}
	deliveryVars := map[string]string{
		"REPO_SLUG":           "owner/repo",
		"SOURCE_BRANCH":       "feature/test",
		"DEFAULT_BRANCH":      "main",
		"CANDIDATE_BRANCH":    "deepreview/candidate/feature-test/run-1",
		"DELIVERY_BRANCH":     "deepreview/feature-test/run-1",
		"MODE":                ModePR,
		"RUN_ID":              "run-1",
		"WORKTREE_PATH":       "/tmp/worktree",
		"RUN_ROOT":            "/tmp/runs/run-1",
		"ROUND_SUMMARY_PATHS": "- /tmp/runs/run-1/round-01/round-summary.md",
		"CHANGED_FILES":       "- README.md",
		"OUTPUT_RESULT_PATH":  "/tmp/worktree/.deepreview/artifacts/delivery-result.json",
	}

	templates := []struct {
		rel      string
		vars     map[string]string
		mustHave []string
	}{
		{
			rel:      "review/independent-review.md",
			vars:     reviewVars,
			mustHave: []string{"{{OUTPUT_REVIEW_PATH}}", "{{WORKTREE_PATH}}"},
		},
		{
			rel:      "execute/01-triage-plan.md",
			vars:     executeVars,
			mustHave: []string{"{{ROUND_TRIAGE_JSON_PATH}}", `"no_op"`, `"disposition"`, `"impact"`, `"confidence"`, `"evidence"`},
		},
		{
			rel:      "execute/02-implement-verify-finalize.md",
			vars:     executeVars,
			mustHave: []string{"{{ROUND_TRIAGE_JSON_PATH}}", "{{ROUND_STATUS_PATH}}", "{{ROUND_SUMMARY_PATH}}"},
		},
		{
			rel:      "delivery/01-deliver.md",
			vars:     deliveryVars,
			mustHave: []string{"{{OUTPUT_RESULT_PATH}}", "{{CANDIDATE_BRANCH}}"},
		},
	}

	for _, tc := range templates {
		raw, err := promptpack.Files.ReadFile(tc.rel)
		if err != nil {
			t.Fatalf("read embedded template %s: %v", tc.rel, err)
		}
		text := string(raw)
		for _, want := range tc.mustHave {
			if !strings.Contains(text, want) {
				t.Fatalf("template %s missing expected token %q", tc.rel, want)
			}
		}
		for _, match := range templateVarRe.FindAllStringSubmatch(text, -1) {
			key := match[1]
			if _, ok := tc.vars[key]; !ok {
				t.Fatalf("template %s references undeclared orchestrator key {{%s}}", tc.rel, key)
			}
		}
		rendered, err := RenderTemplate(text, tc.vars)
		if err != nil {
			t.Fatalf("RenderTemplate(%s) failed: %v", tc.rel, err)
		}
		if leftovers := templateVarRe.FindAllString(rendered, -1); len(leftovers) > 0 {
			t.Fatalf("template %s has unresolved placeholders after render: %v", tc.rel, leftovers)
		}
	}
}

func setupInProcessRemoteAndWorkRepo(t *testing.T, sourceBranch string) (remotePath, workPath string) {
	t.Helper()
	td := t.TempDir()
	remote := filepath.Join(td, "remote.git")
	work := filepath.Join(td, "work")
	runGitTest(t, td, "init", "--bare", remote)
	runGitTest(t, td, "clone", remote, work)
	runGitTest(t, td, "-C", work, "config", "user.name", "Test User")
	runGitTest(t, td, "-C", work, "config", "user.email", testPlaceholderEmail("test"))
	runGitTest(t, td, "-C", work, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, td, "-C", work, "add", "README.md")
	runGitTest(t, td, "-C", work, "commit", "-m", "initial commit")
	runGitTest(t, td, "-C", work, "push", "-u", "origin", "main")
	runGitTest(t, td, "--git-dir", remote, "symbolic-ref", "HEAD", "refs/heads/main")
	if sourceBranch != "main" {
		runGitTest(t, td, "-C", work, "checkout", "-b", sourceBranch)
		if err := os.WriteFile(filepath.Join(work, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, td, "-C", work, "add", "feature.txt")
		runGitTest(t, td, "-C", work, "commit", "-m", "feature commit")
		runGitTest(t, td, "-C", work, "push", "-u", "origin", sourceBranch)
	}
	return remote, work
}

func TestOrchestratorRunInProcessPRAndYoloUnderRace(t *testing.T) {
	fakeCodex, fakeGH, fakeDir := cachedFakeBinaries(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}

	t.Run("pr_mode_completes_two_rounds_and_creates_pr", func(t *testing.T) {
		remote, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		t.Setenv("FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS", "2")
		t.Setenv("FAKE_CODEX_DECISION_SEQUENCE", "stop,stop")

		state := NewSharedProgressState()
		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          3,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120000Z-inproc-pr",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       30 * time.Second,
			ReviewInactivity:   30 * time.Second,
			ReviewActivityPoll: 100 * time.Millisecond,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		o, err := NewOrchestrator(cfg, NewTUIProgressReporter(state))
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		o.config.Mode = ModePR
		o.repoIdentity = RepoIdentity{
			SourceType:  RepoSourceGitHub,
			Owner:       "owner",
			Name:        "repo",
			CloneSource: remote,
		}
		if err := o.Run(); err != nil {
			t.Fatalf("in-process PR Run failed: %v", err)
		}
		delivery := o.LastDelivery()
		if delivery == nil || delivery.Publication != publicationPRCreated || delivery.PRURL == "" {
			t.Fatalf("expected created PR delivery, got %+v", delivery)
		}
		if _, err := os.Stat(filepath.Join(o.RunRoot(), "final-summary.md")); err != nil {
			t.Fatalf("expected final-summary.md: %v", err)
		}
		if _, err := os.Stat(filepath.Join(o.RunRoot(), runHealthJSONName)); err != nil {
			t.Fatalf("expected run-health.json: %v", err)
		}
	})

	t.Run("yolo_mode_completes_two_rounds_and_pushes_source_branch", func(t *testing.T) {
		remote, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		beforeRemoteSHA := runGitTest(t, remote, "--git-dir", remote, "rev-parse", "refs/heads/feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		t.Setenv("FAKE_CODEX_SKIP_CODE_CHANGE_ROUNDS", "2")
		t.Setenv("FAKE_CODEX_DECISION_SEQUENCE", "stop,stop")

		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          3,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120001Z-inproc-yolo",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       30 * time.Second,
			ReviewInactivity:   30 * time.Second,
			ReviewActivityPoll: 100 * time.Millisecond,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		o, err := NewOrchestrator(cfg, &NullProgressReporter{})
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		if err := o.Run(); err != nil {
			t.Fatalf("in-process YOLO Run failed: %v", err)
		}
		afterRemoteSHA := runGitTest(t, remote, "--git-dir", remote, "rev-parse", "refs/heads/feature/test")
		if afterRemoteSHA == beforeRemoteSHA {
			t.Fatalf("expected yolo push to advance remote source branch, still %s", afterRemoteSHA)
		}
		delivery := o.LastDelivery()
		if delivery == nil || delivery.Publication != publicationPushed {
			t.Fatalf("expected pushed yolo delivery, got %+v", delivery)
		}
	})
}

func TestOrchestratorRunInProcessWorkerRetryAndPartialFailureUnderRace(t *testing.T) {
	fakeCodex, fakeGH, fakeDir := cachedFakeBinaries(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}

	t.Run("worker_inactivity_retry_succeeds_and_records_restart", func(t *testing.T) {
		_, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		t.Setenv("FAKE_CODEX_MARKER_ROOT", t.TempDir())
		t.Setenv("FAKE_CODEX_STALL_ONCE_MS_WORKER_1", "2000")
		t.Setenv("FAKE_CODEX_SKIP_CODE_CHANGE", "1")
		t.Setenv("FAKE_CODEX_SKIP_ACCEPTED_TRIAGE", "1")

		state := NewSharedProgressState()
		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          1,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120002Z-inproc-retry",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       15 * time.Second,
			ReviewInactivity:   300 * time.Millisecond,
			ReviewActivityPoll: 50 * time.Millisecond,
			ReviewMaxRestarts:  1,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		o, err := NewOrchestrator(cfg, NewTUIProgressReporter(state))
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		if err := o.Run(); err != nil {
			t.Fatalf("expected run to recover after worker inactivity restart, got %v", err)
		}
		if o.InactivityRestarts() != 1 {
			t.Fatalf("expected 1 inactivity restart, got %d", o.InactivityRestarts())
		}
		if snap := state.Snapshot(); snap.InactivityRestarts != 1 {
			t.Fatalf("expected TUI snapshot inactivity restarts = 1, got %d", snap.InactivityRestarts)
		}
		rawHealth, err := os.ReadFile(filepath.Join(o.RunRoot(), runHealthJSONName))
		if err != nil {
			t.Fatalf("read run-health.json: %v", err)
		}
		var report runHealthReport
		if err := json.Unmarshal(rawHealth, &report); err != nil {
			t.Fatalf("parse run-health.json: %v", err)
		}
		if report.InactivityRestarts != 1 {
			t.Fatalf("expected run-health.json inactivity_restarts=1, got %d", report.InactivityRestarts)
		}
	})

	t.Run("partial_worker_failure_fails_run_without_execute", func(t *testing.T) {
		_, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		t.Setenv("FAKE_CODEX_SLEEP_MS_WORKER_2", "2000")

		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          1,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120003Z-inproc-partial",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       15 * time.Second,
			ReviewInactivity:   250 * time.Millisecond,
			ReviewActivityPoll: 50 * time.Millisecond,
			ReviewMaxRestarts:  0,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		o, err := NewOrchestrator(cfg, &NullProgressReporter{})
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		err = o.Run()
		if err == nil || !strings.Contains(err.Error(), "independent review stage failed") {
			t.Fatalf("expected independent review stage failure on partial worker stall, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(o.RunRoot(), "round-01", "round.json")); !os.IsNotExist(statErr) {
			t.Fatalf("execute stage should not complete when a review worker fails")
		}
	})
}

type cancelOnReviewStageReporter struct {
	NullProgressReporter
	cancelOnce sync.Once
	cancel     func()
}

func (r *cancelOnReviewStageReporter) StageStarted(stageName string, _ *int, _ string) {
	if stageName == "independent review stage" {
		r.cancelOnce.Do(func() {
			go func() {
				time.Sleep(100 * time.Millisecond)
				r.cancel()
			}()
		})
	}
}

func TestOrchestratorRunInProcessCancelBeforeAndDuringReviewUnderRace(t *testing.T) {
	fakeCodex, fakeGH, fakeDir := cachedFakeBinaries(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}

	t.Run("cancel_before_run_aborts_cleanly", func(t *testing.T) {
		_, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")

		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          1,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120004Z-inproc-cancel-pre",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       15 * time.Second,
			ReviewInactivity:   10 * time.Second,
			ReviewActivityPoll: 100 * time.Millisecond,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		o, err := NewOrchestrator(cfg, &NullProgressReporter{})
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		restore := setRunCommandContext(ctx)
		defer restore()
		o.commandCtx = ctx
		err = o.Run()
		if !isInterruptError(err) {
			t.Fatalf("expected interrupt error for pre-canceled run, got %v", err)
		}
	})

	t.Run("cancel_during_review_terminates_workers_and_cleans_worktrees", func(t *testing.T) {
		_, work := setupInProcessRemoteAndWorkRepo(t, "feature/test")
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
		t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
		t.Setenv("FAKE_CODEX_SLEEP_MS", "5000")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		restore := setRunCommandContext(ctx)
		defer restore()

		cfg := ReviewConfig{
			Repo:               work,
			SourceBranch:       "feature/test",
			Concurrency:        2,
			MaxRounds:          1,
			Mode:               ModeYolo,
			WorkspaceRoot:      t.TempDir(),
			RunID:              "20260401T120005Z-inproc-cancel-mid",
			CodexBin:           fakeCodex,
			GitBin:             gitPath,
			GhBin:              fakeGH,
			CodexTimeout:       15 * time.Second,
			ReviewInactivity:   10 * time.Second,
			ReviewActivityPoll: 100 * time.Millisecond,
			TrustRepo:          true,
			CommitIdentity:     CommitIdentity{Name: "Test User", Email: testPlaceholderEmail("test")},
		}
		reporter := &cancelOnReviewStageReporter{cancel: cancel}
		o, err := NewOrchestrator(cfg, reporter)
		if err != nil {
			t.Fatalf("NewOrchestrator failed: %v", err)
		}
		o.commandCtx = ctx

		start := time.Now()
		err = o.Run()
		elapsed := time.Since(start)
		if !isInterruptError(err) {
			t.Fatalf("expected interrupt error when canceled during review, got %v", err)
		}
		if elapsed > 8*time.Second {
			t.Fatalf("expected prompt cancellation, took %s", elapsed)
		}
		if leftover := worktreeDirsUnder(o.RunRoot()); len(leftover) != 0 {
			t.Fatalf("expected review worktrees cleaned up after cancellation, found %v", leftover)
		}
	})
}

type recordingProgressReporter struct {
	mu           sync.Mutex
	delegate     ProgressReporter
	stageEvents  []recordedStageEvent
	hasNonNilBad bool
}

type recordedStageEvent struct {
	kind        string
	stageName   string
	message     string
	roundNumber *int
}

func (r *recordingProgressReporter) SetMaxRounds(maxRounds int) {
	if aware, ok := r.delegate.(MaxRoundsAwareProgressReporter); ok {
		aware.SetMaxRounds(maxRounds)
	}
}

func (r *recordingProgressReporter) RecordInactivityRestart() {
	if aware, ok := r.delegate.(InactivityRestartAwareProgressReporter); ok {
		aware.RecordInactivityRestart()
	}
}

func (r *recordingProgressReporter) RunStarted(runID, repo, sourceBranch, mode, runRoot string) {
	r.delegate.RunStarted(runID, repo, sourceBranch, mode, runRoot)
}

func (r *recordingProgressReporter) StageStarted(stageName string, roundNumber *int, message string) {
	r.record("start", stageName, message, roundNumber)
	r.delegate.StageStarted(stageName, roundNumber, message)
}

func (r *recordingProgressReporter) StageProgress(stageName, message string, roundNumber *int) {
	r.record("progress", stageName, message, roundNumber)
	r.delegate.StageProgress(stageName, message, roundNumber)
}

func (r *recordingProgressReporter) StageFinished(stageName string, roundNumber *int, success bool, message string) {
	r.record("finish", stageName, message, roundNumber)
	r.delegate.StageFinished(stageName, roundNumber, success, message)
}

func (r *recordingProgressReporter) RunFinished(success bool, message string) {
	r.delegate.RunFinished(success, message)
}

func (r *recordingProgressReporter) record(kind, stageName, message string, roundNumber *int) {
	var copied *int
	bad := false
	if roundNumber != nil {
		v := *roundNumber
		copied = &v
		if v <= 0 {
			bad = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if bad {
		r.hasNonNilBad = true
	}
	r.stageEvents = append(r.stageEvents, recordedStageEvent{
		kind:        kind,
		stageName:   stageName,
		message:     message,
		roundNumber: copied,
	})
}

func TestRunPromptWithHeartbeatDeliveryRoundZeroUsesGlobalInTextAndTUI(t *testing.T) {
	prevHeartbeat := stageHeartbeatInterval
	stageHeartbeatInterval = 50 * time.Millisecond
	t.Cleanup(func() {
		stageHeartbeatInterval = prevHeartbeat
	})

	runCase := func(t *testing.T, delegate ProgressReporter) *recordingProgressReporter {
		t.Helper()
		td := t.TempDir()
		repo := filepath.Join(td, "repo")
		initCommittedRepo(t, repo)

		marker := filepath.Join(td, "attempt-1.marker")
		script := "#!/bin/sh\nset -eu\ncat >/dev/null\nif [ ! -f " + shellSingleQuote(marker) + " ]; then\n  printf '1\\n' > " + shellSingleQuote(marker) + "\n  exec /bin/sleep 10\nfi\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"thread-delivery\"}'\nprintf '%s\\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}'\n"
		runner, logPrefix := fakeCodexRunner(t, script)
		runner.Timeout = 10 * time.Second

		recorder := &recordingProgressReporter{delegate: delegate}
		o := &Orchestrator{
			config: ReviewConfig{
				GitBin:             "git",
				MaxRounds:          3,
				ReviewInactivity:   350 * time.Millisecond,
				ReviewActivityPoll: 40 * time.Millisecond,
				ReviewMaxRestarts:  1,
			},
			codexRunner: runner,
			reporter:    recorder,
		}
		recorder.SetMaxRounds(3)
		recorder.StageStarted("independent review stage", roundPtr(1), "reviewing")
		recorder.StageFinished("independent review stage", roundPtr(1), true, "done")
		recorder.StageStarted("execute stage", roundPtr(1), "executing")
		recorder.StageFinished("execute stage", roundPtr(1), true, "stop")
		recorder.StageStarted("delivery", nil, "validating delivery inputs and publishing results")

		result, err := o.runPromptWithHeartbeat(
			repo,
			"delivery prompt",
			nil,
			true,
			logPrefix,
			nil,
			0,
			"delivery / merge-ready publish",
			"running codex delivery workflow",
			"delivery",
			"getting branch and PR into merge-ready state",
			nil,
		)
		if err != nil {
			t.Fatalf("runPromptWithHeartbeat failed: %v", err)
		}
		if result.ThreadID != "thread-delivery" {
			t.Fatalf("expected thread-delivery, got %q", result.ThreadID)
		}
		recorder.StageFinished("delivery", nil, true, "PR created")

		if recorder.hasNonNilBad {
			t.Fatalf("expected round<=0 to report nil roundNumber, got events: %+v", recorder.stageEvents)
		}
		sawHeartbeat := false
		sawRestart := false
		for _, ev := range recorder.stageEvents {
			if ev.stageName == "delivery" && strings.Contains(ev.message, "getting branch and PR into merge-ready state (elapsed ") {
				sawHeartbeat = true
				if ev.roundNumber != nil {
					t.Fatalf("expected nil roundNumber on delivery heartbeat, got %d", *ev.roundNumber)
				}
			}
			if ev.stageName == "delivery" && strings.Contains(ev.message, "restarting attempt 2/2") {
				sawRestart = true
				if ev.roundNumber != nil {
					t.Fatalf("expected nil roundNumber on delivery restart, got %d", *ev.roundNumber)
				}
			}
		}
		if !sawHeartbeat {
			t.Fatalf("expected at least one delivery heartbeat event, got %+v", recorder.stageEvents)
		}
		if !sawRestart {
			t.Fatalf("expected a delivery restart event, got %+v", recorder.stageEvents)
		}
		return recorder
	}

	t.Run("text_reporter", func(t *testing.T) {
		var buf strings.Builder
		reporter := NewTextProgressReporter(&buf)
		runCase(t, reporter)

		output := buf.String()
		if strings.Contains(output, "round=0/3") || strings.Contains(output, "round=0 ") {
			t.Fatalf("expected delivery heartbeats/restarts to emit global instead of round=0, got:\n%s", output)
		}
		for _, want := range []string{
			"[stage-progress] global delivery / merge-ready publish | running codex delivery workflow (elapsed ",
			"[stage-progress] global delivery | getting branch and PR into merge-ready state (elapsed ",
			"[stage-progress] global delivery / merge-ready publish | delivery / merge-ready publish inactive for ",
			"[stage-progress] global delivery | delivery / merge-ready publish inactive for ",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("expected text log to contain %q, got:\n%s", want, output)
			}
		}
	})

	t.Run("tui_reporter", func(t *testing.T) {
		state := NewSharedProgressState()
		reporter := NewTUIProgressReporter(state)
		runCase(t, reporter)

		snapshot := state.Snapshot()
		deliveryCount := 0
		for _, stage := range snapshot.Stages {
			if stage.Name == "delivery" {
				deliveryCount++
				if stage.RoundNumber != nil {
					t.Fatalf("expected nil RoundNumber for delivery stage, got %d", *stage.RoundNumber)
				}
				if stage.Status != "done" {
					t.Fatalf("expected delivery stage status done, got %q", stage.Status)
				}
			}
			if stage.RoundNumber != nil && *stage.RoundNumber <= 0 {
				t.Fatalf("unexpected non-positive round number on stage %q: %d", stage.Name, *stage.RoundNumber)
			}
		}
		if deliveryCount != 1 {
			t.Fatalf("expected exactly 1 delivery stage row (no duplicate), got %d: %+v", deliveryCount, snapshot.Stages)
		}
		if got := currentRoundLabel(snapshot); got != "1/3" {
			t.Fatalf("expected TUI round header to remain 1/3, got %q", got)
		}
	})
}

func TestRenderDeliveryPromptPreservesLocalRoundSummaryPaths(t *testing.T) {
	t.Setenv("DEEPREVIEW_PROMPTS_ROOT", "")
	homeRoot := filepath.Join(string(os.PathSeparator)+"home", "tester", "deepreview", "runs", "run-1")
	homeSummary := filepath.Join(homeRoot, "round-01", "round-summary.md")
	usersSummary := filepath.Join(string(os.PathSeparator)+"Users", "tester", "deepreview", "runs", "run-1", "round-02", "round-summary.md")
	worktreePath := filepath.Join(homeRoot, "delivery", "worktree")
	resultPath := filepath.Join(worktreePath, ".deepreview", "artifacts", "delivery-result.json")

	o := &Orchestrator{
		config: ReviewConfig{
			SourceBranch: "feature/test",
			Mode:         ModePR,
			RunID:        "run-1",
		},
		repoIdentity: RepoIdentity{
			SourceType: RepoSourceGitHub,
			Owner:      "example-org",
			Name:       "example-repo",
		},
		runRoot: homeRoot,
	}

	rendered, err := o.renderDeliveryPrompt(
		"main",
		"deepreview/candidate/feature-test/run-1",
		worktreePath,
		resultPath,
		[]string{homeSummary, usersSummary},
		[]string{"internal/deepreview/delivery.go"},
	)
	if err != nil {
		t.Fatalf("renderDeliveryPrompt failed: %v", err)
	}

	wantHome := "- `" + filepath.ToSlash(homeSummary) + "`"
	wantUsers := "- `" + filepath.ToSlash(usersSummary) + "`"
	if !strings.Contains(rendered, wantHome) {
		t.Fatalf("expected rendered delivery prompt to preserve home summary path %q, got:\n%s", wantHome, rendered)
	}
	if !strings.Contains(rendered, wantUsers) {
		t.Fatalf("expected rendered delivery prompt to preserve users summary path %q, got:\n%s", wantUsers, rendered)
	}
	if strings.Contains(rendered, "[redacted-path]") {
		t.Fatalf("did not expect [redacted-path] in local delivery prompt, got:\n%s", rendered)
	}

	if got := localPathBulletList(nil); got != "none" {
		t.Fatalf("expected empty localPathBulletList to return none, got %q", got)
	}

	publicList := markdownBulletList([]string{homeSummary, usersSummary})
	if strings.Contains(publicList, filepath.ToSlash(homeSummary)) || strings.Contains(publicList, filepath.ToSlash(usersSummary)) {
		t.Fatalf("expected markdownBulletList to redact local paths for public text, got:\n%s", publicList)
	}
	if strings.Count(publicList, "- `[redacted-path]`") != 2 {
		t.Fatalf("expected markdownBulletList to redact both local paths, got:\n%s", publicList)
	}
}

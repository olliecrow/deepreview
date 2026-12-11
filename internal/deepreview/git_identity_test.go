package deepreview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCommitIdentityPrecedenceAndErrors(t *testing.T) {
	t.Run("repo config overrides global config", func(t *testing.T) {
		td := t.TempDir()
		globalCfg := filepath.Join(td, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		runGitCommand(t, td, "config", "--file", globalCfg, "user.name", "Global User")
		runGitCommand(t, td, "config", "--file", globalCfg, "user.email", testPlaceholderEmail("global"))

		repo := filepath.Join(td, "repo")
		runGitCommand(t, td, "init", "-b", "main", repo)
		runGitCommand(t, td, "-C", repo, "config", "user.name", "Repo User")
		runGitCommand(t, td, "-C", repo, "config", "user.email", testPlaceholderEmail("repo"))

		got, err := ResolveCommitIdentity("git", repo)
		if err != nil {
			t.Fatalf("ResolveCommitIdentity failed: %v", err)
		}
		if got.Name != "Repo User" || got.Email != testPlaceholderEmail("repo") {
			t.Fatalf("unexpected resolved identity: %+v", got)
		}
	})

	t.Run("falls back to global config when repo config unset", func(t *testing.T) {
		td := t.TempDir()
		globalCfg := filepath.Join(td, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		noreply := "424242+tester" + "@" + "users.noreply.github.com"
		runGitCommand(t, td, "config", "--file", globalCfg, "user.name", "Global Tester")
		runGitCommand(t, td, "config", "--file", globalCfg, "user.email", noreply)

		repo := filepath.Join(td, "repo")
		runGitCommand(t, td, "init", "-b", "main", repo)

		got, err := ResolveCommitIdentity("git", repo)
		if err != nil {
			t.Fatalf("ResolveCommitIdentity fallback failed: %v", err)
		}
		if got.Name != "Global Tester" || got.Email != noreply {
			t.Fatalf("unexpected fallback identity: %+v", got)
		}
	})

	t.Run("rejects incomplete source repo identity", func(t *testing.T) {
		td := t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(td, "empty.gitconfig"))
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		repo := filepath.Join(td, "repo")
		runGitCommand(t, td, "init", "-b", "main", repo)
		runGitCommand(t, td, "-C", repo, "config", "user.name", "Only Name")

		_, err := ResolveCommitIdentity("git", repo)
		if err == nil || !strings.Contains(err.Error(), "source repo git config is incomplete") {
			t.Fatalf("expected incomplete repo config error, got %v", err)
		}
	})

	t.Run("rejects incomplete global identity", func(t *testing.T) {
		td := t.TempDir()
		globalCfg := filepath.Join(td, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		runGitCommand(t, td, "config", "--file", globalCfg, "user.email", testPlaceholderEmail("only-email"))

		withWorkingDir(t, td, func() {
			_, err := ResolveCommitIdentity("git", "owner/repo")
			if err == nil || !strings.Contains(err.Error(), "global git config is incomplete") {
				t.Fatalf("expected incomplete global config error, got %v", err)
			}
		})
	})

	t.Run("fails when unconfigured everywhere", func(t *testing.T) {
		td := t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(td, "empty.gitconfig"))
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		repo := filepath.Join(td, "repo")
		runGitCommand(t, td, "init", "-b", "main", repo)

		_, err := ResolveCommitIdentity("git", repo)
		if err == nil || !strings.Contains(err.Error(), "git commit identity is not configured") {
			t.Fatalf("expected missing identity error, got %v", err)
		}
	})
}

func TestConfigureManagedGitIdentitySetsIdentityAndDisablesSigning(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	runGitCommand(t, td, "init", "-b", "main", repo)
	runGitCommand(t, td, "-C", repo, "config", "commit.gpgsign", "true")

	identity := CommitIdentity{
		Name:  "Managed Author",
		Email: testPlaceholderEmail("managed"),
	}
	if err := ConfigureManagedGitIdentity(repo, "git", identity); err != nil {
		t.Fatalf("ConfigureManagedGitIdentity failed: %v", err)
	}

	if got := strings.TrimSpace(runGitCommand(t, td, "-C", repo, "config", "--get", "user.name")); got != identity.Name {
		t.Fatalf("user.name = %q, want %q", got, identity.Name)
	}
	if got := strings.TrimSpace(runGitCommand(t, td, "-C", repo, "config", "--get", "user.email")); got != identity.Email {
		t.Fatalf("user.email = %q, want %q", got, identity.Email)
	}
	if got := strings.TrimSpace(runGitCommand(t, td, "-C", repo, "config", "--get", "commit.gpgsign")); got != "false" {
		t.Fatalf("commit.gpgsign = %q, want false", got)
	}
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommand(t, td, "-C", repo, "add", "hello.txt")
	runGitCommand(t, td, "-C", repo, "commit", "-m", "verify signing disabled")
}

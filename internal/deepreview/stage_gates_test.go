package deepreview

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateReviewReportTextStrictVerdictMatching(t *testing.T) {
	validCases := []string{
		"- `material_findings_found: yes`\n- `merge_readiness: needs_fixes`\n",
		"`material_findings_found: no`\n`merge_readiness: ready`\n",
		"- material_findings_found: yes\n- merge_readiness: needs_fixes\n",
		"material_findings_found: no\r\nmerge_readiness: ready\r\n",
		"* material_findings_found: `yes`\n* merge_readiness: `ready`\n",
	}
	for _, tc := range validCases {
		if err := validateReviewReportText(tc); err != nil {
			t.Fatalf("expected valid review report for %q, got %v", tc, err)
		}
	}

	invalidCases := []struct {
		name string
		text string
	}{
		{
			name: "echoed template placeholders",
			text: "- `material_findings_found: yes|no`\n- `merge_readiness: ready|needs_fixes`\n",
		},
		{
			name: "partial token match",
			text: "material_findings_found: yesterday\nmerge_readiness: ready_soon\n",
		},
		{
			name: "inline prose not standalone line",
			text: "The prompt asked for material_findings_found: yes and merge_readiness: ready.\n",
		},
		{
			name: "missing merge_readiness",
			text: "- material_findings_found: no\n",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateReviewReportText(tc.text); err == nil {
				t.Fatalf("expected invalid review report %q to fail", tc.text)
			}
		})
	}
}

func TestPersistValidatedTriageAndPlanChecksEmptyAndPreservesErrors(t *testing.T) {
	setupArtifacts := func(t *testing.T, triageMD, triageJSON, planMD string) (string, string) {
		t.Helper()
		src := t.TempDir()
		dst := t.TempDir()
		artDir := filepath.Join(src, ".deepreview", "artifacts")
		if err := os.MkdirAll(artDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if triageMD != "<omit>" {
			if err := os.WriteFile(filepath.Join(artDir, "round-triage.md"), []byte(triageMD), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if triageJSON != "<omit>" {
			if err := os.WriteFile(filepath.Join(artDir, "round-triage.json"), []byte(triageJSON), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if planMD != "<omit>" {
			if err := os.WriteFile(filepath.Join(artDir, "round-plan.md"), []byte(planMD), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return src, dst
	}

	t.Run("empty triage markdown rejected", func(t *testing.T) {
		src, dst := setupArtifacts(t, "   \n", `{"no_op":true,"items":[]}`, "# plan\n")
		err := persistValidatedTriageAndPlan(src, dst)
		if err == nil || !strings.Contains(err.Error(), "triage markdown is empty") {
			t.Fatalf("expected empty triage markdown error, got %v", err)
		}
	})

	t.Run("missing file preserves os.ErrNotExist", func(t *testing.T) {
		src, dst := setupArtifacts(t, "# triage\n", "<omit>", "# plan\n")
		err := persistValidatedTriageAndPlan(src, dst)
		if err == nil || !strings.Contains(err.Error(), "triage decision missing") || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing triage decision error with os.ErrNotExist, got %v", err)
		}
	})

	t.Run("symlink is not misreported as missing", func(t *testing.T) {
		src, dst := setupArtifacts(t, "<omit>", `{"no_op":true,"items":[]}`, "# plan\n")
		outside := filepath.Join(t.TempDir(), "secret.md")
		if err := os.WriteFile(outside, []byte("# outside\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(src, ".deepreview", "artifacts", "round-triage.md")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		err := persistValidatedTriageAndPlan(src, dst)
		if err == nil {
			t.Fatal("expected symlink rejection")
		}
		if strings.Contains(err.Error(), "missing") {
			t.Fatalf("symlink error must not be reported as missing: %v", err)
		}
	})

	t.Run("oversize artifact is not misreported as missing", func(t *testing.T) {
		src, dst := setupArtifacts(t, "<omit>", `{"no_op":true,"items":[]}`, "# plan\n")
		bigPath := filepath.Join(src, ".deepreview", "artifacts", "round-triage.md")
		if err := os.WriteFile(bigPath, bytes.Repeat([]byte("a"), int(maxArtifactBytes)+1), 0o600); err != nil {
			t.Fatal(err)
		}
		err := persistValidatedTriageAndPlan(src, dst)
		if err == nil {
			t.Fatal("expected oversize artifact error")
		}
		if strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected distinct size-limit error, got %v", err)
		}
	})
}

func TestRequireNonEmptyRoundArtifactRejectsBlankSummaryAndVerification(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name  string
		label string
	}{
		{name: "round-summary.md", label: "round summary"},
		{name: "round-verification.md", label: "round verification"},
	} {
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(" \t\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := requireNonEmptyRoundArtifact(dir, tc.name, tc.label); err == nil {
			t.Fatalf("expected empty %s to be rejected", tc.name)
		}
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte("# ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := requireNonEmptyRoundArtifact(dir, tc.name, tc.label); err != nil {
			t.Fatalf("expected non-empty %s to pass, got %v", tc.name, err)
		}
	}
}

func TestVerifyExecutePromptOneReadOnly(t *testing.T) {
	td := t.TempDir()
	repo := filepath.Join(td, "repo")
	initCommittedRepo(t, repo)
	if err := EnsureWorktreeOperationalExcludes(repo, "git"); err != nil {
		t.Fatal(err)
	}
	baseline := strings.TrimSpace(runGitCommand(t, td, "-C", repo, "rev-parse", "HEAD"))

	// Writing operational artifacts under .deepreview/ must stay clean.
	artDir := filepath.Join(repo, ".deepreview", "artifacts")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "round-triage.md"), []byte("# triage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyExecutePromptOneReadOnly(repo, "git", baseline); err != nil {
		t.Fatalf("expected clean worktree with operational artifacts to pass, got %v", err)
	}

	// Dirty tracked file must fail.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("dirty edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyExecutePromptOneReadOnly(repo, "git", baseline); err == nil || !strings.Contains(err.Error(), "leave the worktree clean") {
		t.Fatalf("expected dirty worktree rejection, got %v", err)
	}

	// Committing during prompt 1 must fail because HEAD changed.
	runGitCommand(t, td, "-C", repo, "add", "README.md")
	runGitCommand(t, td, "-C", repo, "commit", "-m", "premature edit")
	if err := verifyExecutePromptOneReadOnly(repo, "git", baseline); err == nil || !strings.Contains(err.Error(), "must not modify git HEAD") {
		t.Fatalf("expected modified HEAD rejection, got %v", err)
	}
}

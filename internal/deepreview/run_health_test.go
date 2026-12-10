package deepreview

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSummarizeStderrLogCountsOversizedLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "worker.stderr.log")
	payload := bytes.Repeat([]byte("A"), 2<<20)
	payload = append(payload, '\n')
	payload = append(payload, []byte("ERROR sample\n")...)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	summary := summarizeStderrLog("worker.stderr.log", path)
	if summary.Unreadable {
		t.Fatal("expected a readable stderr log")
	}
	if summary.Lines != 2 || summary.LongLines != 1 || summary.ErrorLines != 1 || summary.WarningLines != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	report, err := collectRunHealth(dir, "run-1", ModePR)
	if err != nil {
		t.Fatalf("long stderr line failed run health: %v", err)
	}
	if report.Stderr.LongLines != 1 || report.Stderr.ErrorLines != 1 || report.Stderr.TotalLines != 2 {
		t.Fatalf("unexpected health stderr: %+v", report.Stderr)
	}

	orchestrator := &Orchestrator{
		config:    ReviewConfig{RunID: "run-1"},
		runRoot:   dir,
		pushCount: 1,
	}
	delivery := DeliveryResult{
		Mode:          ModePR,
		PushedRefspec: "abc:refs/heads/deepreview/main/run-1",
		PRURL:         "https://example.com/pull/1",
		Publication:   publicationPRCreated,
	}
	if err := orchestrator.writeFinalSummary(delivery, nil); err != nil {
		t.Fatalf("long stderr line failed the final summary: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "final-summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "long_lines=`1`") {
		t.Fatalf("expected long-line count in summary, got:\n%s", string(body))
	}
}

func TestCollectRunHealthReportsUnreadableStderrLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing.log"), filepath.Join(dir, "worker.stderr.log")); err != nil {
		t.Fatal(err)
	}
	report, err := collectRunHealth(dir, "run-1", ModePR)
	if err != nil {
		t.Fatalf("missing stderr log failed run health: %v", err)
	}
	found := false
	for _, item := range report.Diagnostics {
		if strings.Contains(item, "could not be read") {
			found = true
		}
		if strings.Contains(item, dir) {
			t.Fatalf("diagnostic included a local path: %s", item)
		}
	}
	if !found {
		t.Fatalf("expected an unreadable-log diagnostic, got %v", report.Diagnostics)
	}
	if report.Stderr.NonEmptyFiles != 0 {
		t.Fatalf("unreadable log was treated as content: %+v", report.Stderr)
	}
}

func TestRunHealthAndFinalSummaryIncludeInactivityRestartsWithoutRawLogs(t *testing.T) {
	dir := t.TempDir()
	orchestrator := &Orchestrator{
		config: ReviewConfig{
			RunID:         "run-restarts-1",
			Mode:          ModePR,
			RetainRawLogs: false,
		},
		runRoot:   dir,
		pushCount: 1,
	}
	orchestrator.RecordInactivityRestart()
	orchestrator.RecordInactivityRestart()
	if got := orchestrator.InactivityRestarts(); got != 2 {
		t.Fatalf("expected 2 inactivity restarts, got %d", got)
	}

	delivery := DeliveryResult{
		Mode:          ModePR,
		PushedRefspec: "abc:refs/heads/deepreview/main/run-restarts-1",
		PRURL:         "https://example.com/pull/2",
		Publication:   publicationPRCreated,
	}
	if err := orchestrator.writeFinalSummary(delivery, nil); err != nil {
		t.Fatalf("writeFinalSummary failed: %v", err)
	}

	summaryBytes, err := os.ReadFile(filepath.Join(dir, "final-summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	summaryText := string(summaryBytes)
	if !strings.Contains(summaryText, "## run health") || !strings.Contains(summaryText, "- inactivity restarts: `2`") {
		t.Fatalf("expected inactivity restarts in final-summary.md, got:\n%s", summaryText)
	}
	if err := assertPublicTextSafe(summaryText, "final summary"); err != nil {
		t.Fatalf("final summary failed public-text safety check: %v", err)
	}

	healthMDBytes, err := os.ReadFile(filepath.Join(dir, runHealthMDName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(healthMDBytes), "- inactivity restarts: `2`") {
		t.Fatalf("expected inactivity restarts in run-health.md, got:\n%s", string(healthMDBytes))
	}

	healthJSONBytes, err := os.ReadFile(filepath.Join(dir, runHealthJSONName))
	if err != nil {
		t.Fatal(err)
	}
	var parsed runHealthReport
	if err := json.Unmarshal(healthJSONBytes, &parsed); err != nil {
		t.Fatalf("unmarshal run-health.json failed: %v", err)
	}
	if parsed.InactivityRestarts != 2 {
		t.Fatalf("expected inactivity_restarts=2 in run-health.json, got %d", parsed.InactivityRestarts)
	}
}

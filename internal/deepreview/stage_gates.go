package deepreview

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type triageDecision struct {
	NoOp  bool         `json:"no_op"`
	Items []triageItem `json:"items"`
}

type triageItem struct {
	ID          string `json:"id"`
	Disposition string `json:"disposition"`
	Impact      string `json:"impact"`
	Confidence  string `json:"confidence"`
	Evidence    string `json:"evidence"`
}

var (
	reviewMaterialFindingsLineRe = regexp.MustCompile(`^material_findings_found:[ \t]*` + "`?" + `(yes|no)` + "`?" + `$`)
	reviewMergeReadinessLineRe   = regexp.MustCompile(`^merge_readiness:[ \t]*` + "`?" + `(ready|needs_fixes)` + "`?" + `$`)
)

func validateReviewReport(path string) error {
	body, err := readFileFromRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WrapDeepReviewError("independent review report missing: %s: %w", path, err)
		}
		return WrapDeepReviewError("independent review report unreadable: %s: %w", path, err)
	}
	return validateReviewReportText(string(body))
}

func normalizeReviewVerdictLine(line string) string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
		trimmed = strings.TrimSpace(trimmed[2:])
	}
	if len(trimmed) >= 2 && strings.HasPrefix(trimmed, "`") && strings.HasSuffix(trimmed, "`") {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	return trimmed
}

func validateReviewReportText(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return NewDeepReviewError("independent review report is empty")
	}
	hasMaterialFindings := false
	hasMergeReadiness := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := normalizeReviewVerdictLine(rawLine)
		if reviewMaterialFindingsLineRe.MatchString(line) {
			hasMaterialFindings = true
		}
		if reviewMergeReadinessLineRe.MatchString(line) {
			hasMergeReadiness = true
		}
	}
	if !hasMaterialFindings {
		return NewDeepReviewError("independent review report missing material_findings_found verdict")
	}
	if !hasMergeReadiness {
		return NewDeepReviewError("independent review report missing merge_readiness verdict")
	}
	return nil
}

func validateTriageDecisionFile(path string) error {
	body, err := readFileFromRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WrapDeepReviewError("triage decision missing: %s: %w", path, err)
		}
		return WrapDeepReviewError("triage decision unreadable: %s: %w", path, err)
	}
	if strings.TrimSpace(string(body)) == "" {
		return NewDeepReviewError("triage decision is empty: %s", path)
	}
	var decision triageDecision
	if err := json.Unmarshal(body, &decision); err != nil {
		return NewDeepReviewError("triage decision is malformed: %s", path)
	}
	if err := validateTriageDecision(decision); err != nil {
		return err
	}
	return nil
}

func validateTriageDecision(decision triageDecision) error {
	if decision.NoOp {
		if len(decision.Items) != 0 {
			return NewDeepReviewError("triage no_op decision must have an empty item list")
		}
		return nil
	}
	if len(decision.Items) == 0 {
		return NewDeepReviewError("triage decision has no items and is not an explicit no_op")
	}
	seen := map[string]struct{}{}
	for _, item := range decision.Items {
		id := strings.TrimSpace(item.ID)
		if id == "" || strings.Contains(id, "/") || strings.Contains(id, "..") || !triageIDPattern(id) {
			return NewDeepReviewError("triage item id must be one safe segment")
		}
		if _, ok := seen[id]; ok {
			return NewDeepReviewError("triage item id %s is duplicated", id)
		}
		seen[id] = struct{}{}
		disposition := strings.ToLower(strings.TrimSpace(item.Disposition))
		switch disposition {
		case "accept", "reject", "defer":
		default:
			return NewDeepReviewError("triage item %s has invalid disposition", id)
		}
		if disposition != "accept" {
			continue
		}
		if strings.ToLower(strings.TrimSpace(item.Impact)) != "material" ||
			strings.ToLower(strings.TrimSpace(item.Confidence)) != "high" ||
			strings.TrimSpace(item.Evidence) == "" {
			return NewDeepReviewError("accepted triage item %s requires impact material, confidence high, and evidence", id)
		}
	}
	return nil
}

func triageIDPattern(id string) bool {
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-':
		default:
			return false
		}
	}
	return id != "" && id != "." && id != ".."
}

func persistValidatedTriageAndPlan(srcRoot, dstRoot string) error {
	copies := []struct {
		srcRel  string
		dstRel  string
		missing string
		invalid string
	}{
		{
			filepath.Join(".deepreview", "artifacts", "round-triage.md"),
			"round-triage.md",
			"execute prompt 1 triage markdown missing",
			"execute prompt 1 triage markdown invalid",
		},
		{
			filepath.Join(".deepreview", "artifacts", "round-triage.json"),
			"round-triage.json",
			"execute prompt 1 triage decision missing",
			"execute prompt 1 triage decision invalid",
		},
		{
			filepath.Join(".deepreview", "artifacts", "round-plan.md"),
			"round-plan.md",
			"execute prompt 1 plan missing",
			"execute prompt 1 plan invalid",
		},
	}
	for _, item := range copies {
		if err := copyBoundedArtifact(dstRoot, item.dstRel, srcRoot, item.srcRel); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return WrapDeepReviewError("%s: %w", item.missing, err)
			}
			return WrapDeepReviewError("%s: %w", item.invalid, err)
		}
	}
	triageBody, err := readFileFromRoot(dstRoot, "round-triage.md")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(triageBody)) == "" {
		return NewDeepReviewError("execute prompt 1 triage markdown is empty")
	}
	if err := validateTriageDecisionFile(filepath.Join(dstRoot, "round-triage.json")); err != nil {
		return err
	}
	body, err := readFileFromRoot(dstRoot, "round-plan.md")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(body)) == "" {
		return NewDeepReviewError("execute prompt 1 plan is empty")
	}
	return nil
}

func verifyExecutePromptOneReadOnly(worktreePath, gitBin, baselineHead string) error {
	headAfter, err := RevParse(worktreePath, gitBin, "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(headAfter) != strings.TrimSpace(baselineHead) {
		return NewDeepReviewError(
			"execute prompt 1 must not modify git HEAD (expected %s, got %s)",
			shortSHA(baselineHead),
			shortSHA(headAfter),
		)
	}
	changed, err := HasUncommittedChanges(worktreePath, gitBin)
	if err != nil {
		return err
	}
	if changed {
		return NewDeepReviewError("execute prompt 1 must leave the worktree clean before prompt 2: %s", worktreePath)
	}
	return nil
}

func requireNonEmptyRoundArtifact(roundDir, name, label string) error {
	body, err := readFileFromRoot(roundDir, name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(body)) == "" {
		return NewDeepReviewError("execute %s is empty", label)
	}
	return nil
}

package deepreview

import (
	"strings"
	"testing"
)

func TestRenderTemplateMissingVariablesFailFast(t *testing.T) {
	_, err := RenderTemplate("hello {{NAME}} {{OTHER}}", map[string]string{"NAME": "x"})
	if err == nil {
		t.Fatal("expected missing variable error")
	}
}

func TestRenderTemplateSinglePassPreservesPlaceholdersInValues(t *testing.T) {
	rendered, err := RenderTemplate("hello {{NAME}}", map[string]string{"NAME": "{{LEFT}}"})
	if err != nil {
		t.Fatalf("expected literal placeholder inside substituted value to succeed, got %v", err)
	}
	if rendered != "hello {{LEFT}}" {
		t.Fatalf("unexpected render output: %q", rendered)
	}

	for i := 0; i < 20; i++ {
		out, err := RenderTemplate("a={{A}} b={{B}} c={{C}}", map[string]string{
			"A": "{{B}}",
			"B": "{{C}}",
			"C": "final",
		})
		if err != nil {
			t.Fatalf("iteration %d: unexpected error: %v", i, err)
		}
		if out != "a={{B}} b={{C}} c=final" {
			t.Fatalf("iteration %d: substituted value was re-expanded: %q", i, out)
		}
	}
}

func TestRenderTemplateSuccess(t *testing.T) {
	rendered, err := RenderTemplate("a={{A}} b={{B}}", map[string]string{"A": "1", "B": "2"})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if rendered != "a=1 b=2" {
		t.Fatalf("unexpected render output: %s", rendered)
	}
}

func TestRenderTemplateListsUnresolvedVariablesDeterministically(t *testing.T) {
	_, err := RenderTemplate("{{Z_VAR}} {{A_VAR}} {{M_VAR}} {{A_VAR}}", map[string]string{"M_VAR": "ok"})
	if err == nil {
		t.Fatal("expected missing template variable error")
	}
	if !strings.Contains(err.Error(), "missing template variables: A_VAR, Z_VAR") {
		t.Fatalf("expected sorted missing variable list, got: %v", err)
	}
}

func TestParseQueueRejectsTraversalAndEmpty(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: "execute queue is empty"},
		{name: "comments only", input: "# comment\n\n  # another\n", want: "execute queue is empty"},
		{name: "parent traversal", input: "../escape.md\n", want: "one safe file name"},
		{name: "nested slash", input: "nested/step.md\n", want: "one safe file name"},
		{name: "dotdot segment", input: "..\n", want: "one safe file name"},
		{name: "absolute path", input: "/etc/passwd\n", want: "one safe file name"},
		{name: "embedded dotdot", input: "01..triage.md\n", want: "one safe file name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseQueue(tc.input, "queue.txt")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseQueue(%q) error = %v, want substring %q", tc.input, err, tc.want)
			}
		})
	}

	entries, err := parseQueue("# queue\n\n 01-triage-plan.md \n# second\n02-implement-verify-finalize.md\n", "queue.txt")
	if err != nil {
		t.Fatalf("expected valid queue to parse, got %v", err)
	}
	if len(entries) != 2 || entries[0] != "01-triage-plan.md" || entries[1] != "02-implement-verify-finalize.md" {
		t.Fatalf("unexpected queue entries: %v", entries)
	}
}

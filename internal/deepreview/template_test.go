package deepreview

import "testing"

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

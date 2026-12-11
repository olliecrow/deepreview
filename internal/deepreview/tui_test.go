package deepreview

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestTUIFocusTimelineWindowKeepsCurrentRound(t *testing.T) {
	r1 := 1
	snapshot := ProgressSnapshot{
		MaxRounds: 5,
		Stages: []StageSnapshot{
			{Name: "prepare", Status: "done"},
			{RoundNumber: &r1, Name: "independent review stage", Status: "running", Message: "waiting on reviewer workers: 1/4 complete, 3 pending, 0 restarts"},
		},
	}
	rows, ok := plannedTimelineRows(snapshot)
	if !ok {
		t.Fatal("expected planned rows")
	}
	window, hidden := focusTimelineWindow(rows, 4)
	if hidden != 0 {
		t.Fatalf("expected the current round to stay at the start, hidden=%d", hidden)
	}
	if len(window) != 4 {
		t.Fatalf("expected 4 visible rows, got %d", len(window))
	}
	if window[1].Name != "independent review stage" || window[1].Status != "running" || window[1].RoundNumber == nil || *window[1].RoundNumber != 1 {
		t.Fatalf("expected running round 1 in the window, got %+v", window[1])
	}
	for _, row := range window {
		if row.RoundNumber != nil && *row.RoundNumber == 5 {
			t.Fatalf("round 5 pending work hid the active round: %+v", window)
		}
		if row.Name == "delivery" {
			t.Fatalf("future delivery hid the active round: %+v", window)
		}
	}
}

func TestTUIFocusTimelineWindowPinsStartedDelivery(t *testing.T) {
	r1 := 1
	rows := []StageSnapshot{
		{Name: "prepare", Status: "done"},
		{RoundNumber: &r1, Name: "independent review stage", Status: "running"},
		{RoundNumber: &r1, Name: "execute stage", Status: "pending"},
		{Name: "delivery", Status: "failed"},
	}
	window, _ := focusTimelineWindow(rows, 2)
	if len(window) != 2 {
		t.Fatalf("expected 2 rows, got %+v", window)
	}
	if window[0].Status != "running" || window[1].Name != "delivery" {
		t.Fatalf("expected the active row plus started delivery, got %+v", window)
	}
}

func TestRenderCompactRowIncludesCoreFields(t *testing.T) {
	rn := 2
	row := StageSnapshot{
		RoundNumber: &rn,
		Name:        "execute stage",
		Status:      "running",
		Message:     "processing",
		Elapsed:     95 * time.Second,
	}
	line := renderCompactRow(row, 120)
	for _, expected := range []string{"r2", "running", "01:35", "execute stage", "processing"} {
		if !strings.Contains(line, expected) {
			t.Fatalf("compact row missing %q: %s", expected, line)
		}
	}
}

func TestLatestActivityPrefersRunningStage(t *testing.T) {
	r1 := 1
	r2 := 2
	snapshot := ProgressSnapshot{
		Stages: []StageSnapshot{
			{RoundNumber: &r1, Name: "prepare", Status: "done", Elapsed: 10 * time.Second},
			{RoundNumber: &r2, Name: "execute", Status: "running", Elapsed: 25 * time.Second, Message: "planning"},
		},
	}
	activity := latestActivity(snapshot)
	if activity.round != "2" || activity.name != "execute" || activity.status != "running" {
		t.Fatalf("unexpected activity: %+v", activity)
	}
	if activity.elapsed != "00:25" {
		t.Fatalf("unexpected elapsed: %s", activity.elapsed)
	}
}

func TestPlannedTimelineRowsPrelistsStagesFromMaxRounds(t *testing.T) {
	r1 := 1
	snapshot := ProgressSnapshot{
		MaxRounds: 3,
		Stages: []StageSnapshot{
			{Name: "prepare", Status: "done", Message: "ready"},
			{RoundNumber: &r1, Name: "independent review stage", Status: "running", Message: "1/4"},
		},
	}

	rows, ok := plannedTimelineRows(snapshot)
	if !ok {
		t.Fatalf("expected planned timeline to be enabled")
	}
	if len(rows) != 8 { // prepare + (independent+execute)*3 + delivery
		t.Fatalf("expected 8 planned rows, got %d", len(rows))
	}
	if rows[0].Name != "prepare" || rows[0].Status != "done" {
		t.Fatalf("unexpected prepare row: %+v", rows[0])
	}
	if rows[1].Name != "independent review stage" || rows[1].Status != "running" {
		t.Fatalf("unexpected round 1 independent row: %+v", rows[1])
	}
	if rows[2].Name != "execute stage" || rows[2].Status != "pending" {
		t.Fatalf("expected pending round 1 execute row, got %+v", rows[2])
	}
	if rows[len(rows)-1].Name != "delivery" || rows[len(rows)-1].Status != "pending" {
		t.Fatalf("expected pending delivery row, got %+v", rows[len(rows)-1])
	}
}

func TestPlannedTimelineRowsRejectsUnboundedMaxRounds(t *testing.T) {
	for _, rounds := range []int{0, -1, maxReviewRounds + 1, math.MaxInt} {
		rows, ok := plannedTimelineRows(ProgressSnapshot{MaxRounds: rounds})
		if ok || rows != nil {
			t.Fatalf("max rounds %d planned %d rows", rounds, len(rows))
		}
	}
	rows, ok := plannedTimelineRows(ProgressSnapshot{MaxRounds: maxReviewRounds})
	if !ok || len(rows) != maxReviewRounds*2+2 {
		t.Fatalf("ceiling timeline ok=%v rows=%d", ok, len(rows))
	}
}

func TestStatusMarker(t *testing.T) {
	if statusMarker("running", true) != ">" {
		t.Fatalf("expected active running marker")
	}
	if statusMarker("done", false) != "+" {
		t.Fatalf("expected done marker")
	}
	if statusMarker("failed", false) != "x" {
		t.Fatalf("expected failed marker")
	}
}

func TestRenderPanelHonorsWidth(t *testing.T) {
	panel := renderPanel(tableBorderStyle, "test", []string{"line one", "line two"}, 48)
	if lipgloss.Width(panel) != 48 {
		t.Fatalf("expected panel width 48, got %d", lipgloss.Width(panel))
	}
}

func TestTimelineColumnsHaveUsableDetails(t *testing.T) {
	stageCol, statusCol, timeCol, detailsCol := timelineColumns(56)
	if stageCol < 12 {
		t.Fatalf("expected stage column >= 12, got %d", stageCol)
	}
	if statusCol != 8 || timeCol != 8 {
		t.Fatalf("unexpected status/time columns: %d %d", statusCol, timeCol)
	}
	if detailsCol < 8 {
		t.Fatalf("expected details column >= 8, got %d", detailsCol)
	}
}

func TestStageRowsLimitMinimumOne(t *testing.T) {
	lines := []string{"a", "b", "c"}
	if got := stageRowsLimit(lines, 80, 2); got != 1 {
		t.Fatalf("stageRowsLimit should clamp to 1, got %d", got)
	}
}

func TestStatusTextStyleFallback(t *testing.T) {
	got := statusTextStyle("unknown").Render("x")
	want := valueStyle.Render("x")
	if got != want {
		t.Fatalf("unexpected fallback style")
	}
}

func TestJoinChipsWithinWidthBounds(t *testing.T) {
	chips := []string{
		chip(chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("24")), "RUNNING"),
		chip(chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("62")), "STAGES 12"),
		chip(chipBaseStyle.Foreground(lipgloss.Color("16")).Background(lipgloss.Color("228")), "RUNNING 1"),
	}
	line := joinChipsWithinWidth(chips, 20)
	if line == "" {
		t.Fatalf("expected non-empty chip line")
	}
	if lipgloss.Width(line) > 20 {
		t.Fatalf("chip line should fit width: got %d", lipgloss.Width(line))
	}
}

func TestJoinChipsWithinWidthShowsOverflowHint(t *testing.T) {
	chips := []string{
		chip(chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("24")), "RUNNING"),
		chip(chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("62")), "STAGES 12"),
		chip(chipBaseStyle.Foreground(lipgloss.Color("16")).Background(lipgloss.Color("228")), "RUNNING 1"),
		chip(chipBaseStyle.Foreground(lipgloss.Color("22")).Background(lipgloss.Color("120")), "DONE 2"),
	}
	line := joinChipsWithinWidth(chips, 24)
	if !strings.Contains(line, "[+") || !strings.Contains(line, "more]") {
		t.Fatalf("expected explicit overflow hint when chips are hidden, got: %q", line)
	}
	if lipgloss.Width(line) > 24 {
		t.Fatalf("overflow hint line should fit width: got %d", lipgloss.Width(line))
	}
}

func TestTUIViewRespectsWidthInStandardLayout(t *testing.T) {
	model := seededTUIModelForViewTests(120, 40)
	view := model.View()
	for i, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("line %d width exceeds viewport: got=%d want<=%d line=%q", i+1, got, model.width, line)
		}
	}
}

func TestTUIViewRespectsWidthInCompactLayout(t *testing.T) {
	model := seededTUIModelForViewTests(52, 10)
	view := model.View()
	for i, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("line %d width exceeds viewport: got=%d want<=%d line=%q", i+1, got, model.width, line)
		}
	}
}

func TestTUIWindowResizeUpdatesDimensionsWithoutClearScreen(t *testing.T) {
	model := newTUIModel(NewSharedProgressState(), make(chan error), nil, 0, 0)
	updated, cmd := model.Update(tea.WindowSizeMsg{Width: 88, Height: 25})
	if cmd != nil {
		t.Fatalf("did not expect clear-screen command on resize")
	}
	next := updated.(tuiModel)
	if next.width != 88 || next.height != 25 {
		t.Fatalf("unexpected model size after resize: width=%d height=%d", next.width, next.height)
	}
}

func TestNewTUIModelUsesInitialViewport(t *testing.T) {
	model := newTUIModel(NewSharedProgressState(), make(chan error), nil, 91, 27)
	if model.width != 91 || model.height != 27 {
		t.Fatalf("expected initial viewport 91x27, got %dx%d", model.width, model.height)
	}
}

func TestNormalizeDisplayTextStripsANSIAndControls(t *testing.T) {
	in := "\x1b[31mline-1\nline-2\tok\x07\x1b[0m"
	got := normalizeDisplayText(in)
	if got != "line-1 line-2 ok" {
		t.Fatalf("unexpected normalized text: %q", got)
	}
}

func TestFitUsesDisplayWidth(t *testing.T) {
	text := "AB界CD"
	got := fit(text, 5)
	if lipgloss.Width(got) > 5 {
		t.Fatalf("fit exceeded width: got=%q width=%d", got, lipgloss.Width(got))
	}
	combined := fit("e\u0301界", 2)
	if ansi.StringWidth(combined) > 2 {
		t.Fatalf("combining and wide text exceeded width: %q", combined)
	}
	colored := fit("\x1b[31mabcdef\x1b[0m", 4)
	if ansi.StringWidth(colored) > 4 {
		t.Fatalf("control sequence exceeded display width: %q", colored)
	}
}

func TestTUIViewNoisyStageTextStillFitsViewport(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.SetMaxRounds(3)
	reporter.RunStarted("run-123", "owner/repo", "feature/resize", "pr", "/tmp/deepreview/runs/run-123")
	r1 := 1
	reporter.StageStarted("independent review stage", &r1, "\x1b[32mspawning\nindependent\treviewers\x1b[0m")
	reporter.StageProgress("independent review stage", "completed\nworkers:\t1/4", &r1)
	reporter.RunFinished(false, "failed:\nline-1\tline-2")

	model := newTUIModel(state, make(chan error), nil, 0, 0)
	model.width = 72
	model.height = 18
	view := model.View()
	for i, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("line %d width exceeds viewport: got=%d want<=%d line=%q", i+1, got, model.width, line)
		}
	}
}

func TestTUIViewShowsCurrentRoundOnSmallAndLargeViewports(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.SetMaxRounds(5)
	reporter.RunStarted("run-123", "owner/repo", "feature/resize", "pr", "/tmp/deepreview/runs/run-123")
	r1 := 1
	reporter.StageStarted("prepare", nil, "cloning managed repository")
	reporter.StageFinished("prepare", nil, true, "ready")
	reporter.StageStarted("independent review stage", &r1, "waiting on reviewer workers: 1/4 complete, 3 pending, 0 restarts")
	model := newTUIModel(state, make(chan error), nil, 0, 0)

	for _, size := range [][2]int{{120, 40}, {80, 16}, {52, 10}, {40, 24}} {
		updated, cmd := model.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		if cmd != nil {
			t.Fatalf("did not expect clear-screen command on resize to %dx%d", size[0], size[1])
		}
		model = updated.(tuiModel)
		view := ansi.Strip(model.View())
		if !strings.Contains(view, "round 1/5") && !strings.Contains(view, "round 1 /") {
			t.Fatalf("%dx%d hid current round 1:\n%s", size[0], size[1], view)
		}
		if !strings.Contains(view, "independent review stage") {
			t.Fatalf("%dx%d hid the active stage:\n%s", size[0], size[1], view)
		}
	}

	narrow, _ := model.Update(tea.WindowSizeMsg{Width: 1, Height: 20})
	if narrow.(tuiModel).View() != "" {
		t.Fatalf("expected an empty view for a 1-column terminal")
	}
	tight, _ := model.Update(tea.WindowSizeMsg{Width: 12, Height: 8})
	if !strings.Contains(ansi.Strip(tight.(tuiModel).View()), "round 1/5") {
		t.Fatalf("12-column view hid round 1/5:\n%s", tight.(tuiModel).View())
	}
}

func TestTUIViewShowsPlannedTimelineWhenMaxRoundsConfigured(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.SetMaxRounds(4)
	reporter.RunStarted("run-123", "owner/repo", "feature/resize", "pr", "/tmp/deepreview/runs/run-123")
	model := newTUIModel(state, make(chan error), nil, 120, 40)

	view := model.View()
	if !strings.Contains(view, "PLANNED STAGE TIMELINE") {
		t.Fatalf("expected planned stage timeline panel title, got:\n%s", view)
	}
	if !strings.Contains(view, "pending") {
		t.Fatalf("expected pending planned rows in timeline, got:\n%s", view)
	}
}

func TestTUIViewUltraNarrowFallbackFitsViewport(t *testing.T) {
	model := seededTUIModelForViewTests(12, 8)
	view := model.View()
	for i, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("line %d width exceeds viewport: got=%d want<=%d line=%q", i+1, got, model.width, line)
		}
	}
}

func TestTUIViewRespectsWidthAcrossRange(t *testing.T) {
	for width := 1; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 14, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			for i, line := range strings.Split(view, "\n") {
				if got := lipgloss.Width(line); got > model.width {
					t.Fatalf("width=%d height=%d line=%d exceeds viewport: got=%d want<=%d line=%q", width, height, i+1, got, model.width, line)
				}
			}
		}
	}
}

func TestTUIViewLeavesRightEdgeGutterAcrossRange(t *testing.T) {
	for width := 2; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 14, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			for i, line := range strings.Split(view, "\n") {
				if got := lipgloss.Width(line); got >= model.width {
					t.Fatalf("width=%d height=%d line=%d should leave right edge free: got=%d want<%d line=%q", width, height, i+1, got, model.width, line)
				}
			}
		}
	}
}

func TestEffectiveContentWidth(t *testing.T) {
	if got := effectiveContentWidth(120); got != 119 {
		t.Fatalf("expected 119 content width for viewport 120, got %d", got)
	}
	if got := effectiveContentWidth(1); got != 1 {
		t.Fatalf("expected minimum width 1, got %d", got)
	}
	if got := effectiveContentWidth(0); got != defaultContentWidth {
		t.Fatalf("expected default width %d for unknown viewport, got %d", defaultContentWidth, got)
	}
}

func TestEffectiveFrameHeight(t *testing.T) {
	if got := effectiveFrameHeight(0); got != 0 {
		t.Fatalf("expected 0 frame height for unknown viewport, got %d", got)
	}
	if got := effectiveFrameHeight(1); got != 1 {
		t.Fatalf("expected no gutter collapse for height 1, got %d", got)
	}
	if got := effectiveFrameHeight(2); got != 2 {
		t.Fatalf("expected no gutter collapse for height 2, got %d", got)
	}
	if got := effectiveFrameHeight(20); got != 20 {
		t.Fatalf("expected full-height frame for height 20, got %d", got)
	}
}

func TestNoBorderCollisionArtifactAcrossRange(t *testing.T) {
	for width := 2; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 14, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			if strings.Contains(view, "││") {
				t.Fatalf("unexpected border collision artifact at width=%d height=%d", width, height)
			}
		}
	}
}

func TestTUIViewUsesSingleContextPanelLayout(t *testing.T) {
	model := seededTUIModelForViewTests(140, 40)
	view := model.View()
	if strings.Contains(view, "LIVE SUMMARY") {
		t.Fatalf("did not expect live summary panel in compact layout")
	}
	if strings.Contains(view, "\n│ STATUS") {
		t.Fatalf("did not expect status panel in compact layout")
	}
	if !strings.Contains(view, "RUN CONTEXT") {
		t.Fatalf("expected run context panel")
	}
	if !strings.Contains(view, "STAGE TIMELINE") {
		t.Fatalf("expected stage timeline panel")
	}
	if !strings.Contains(view, "reviewers 2/4") {
		t.Fatalf("expected reviewer progress in header, got:\n%s", view)
	}
	if strings.Contains(view, "(75%)") || strings.Contains(view, "100%") {
		t.Fatalf("percent complete is conditional and must stay hidden, got:\n%s", view)
	}
	if !strings.Contains(view, "ctrl+c to cancel") {
		t.Fatalf("expected ctrl+c cancellation hint in header")
	}
	if strings.Contains(view, "... output clipped to terminal height ...") {
		t.Fatalf("did not expect clipped marker at 140x40 viewport")
	}
}

func TestTUIViewPanelBordersRemainAligned(t *testing.T) {
	model := seededTUIModelForViewTests(120, 40)
	view := model.View()

	borderWidths := make(map[int]int)
	for _, raw := range strings.Split(view, "\n") {
		line := ansi.Strip(raw)
		if strings.HasPrefix(line, "╭") || strings.HasPrefix(line, "╰") {
			borderWidths[lipgloss.Width(line)]++
		}
	}
	if len(borderWidths) == 0 {
		t.Fatalf("expected bordered panels in view")
	}
	if len(borderWidths) != 1 {
		t.Fatalf("expected aligned border widths, got widths=%v", borderWidths)
	}
}

func TestTUICtrlCRequestsCancelWithoutImmediateQuit(t *testing.T) {
	cancelCalls := 0
	model := newTUIModel(NewSharedProgressState(), make(chan error), func() {
		cancelCalls++
	}, 100, 30)

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("expected asynchronous cancel command while worker is still running")
	}
	if _, isQuit := cmd().(tea.QuitMsg); isQuit {
		t.Fatal("cancel command should not quit immediately")
	}
	next, ok := updated.(tuiModel)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}
	if cancelCalls != 1 {
		t.Fatalf("expected exactly one cancel callback, got %d", cancelCalls)
	}
	if !next.cancelRequested {
		t.Fatalf("expected cancelRequested to be set")
	}

	updated, _ = next.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	next, ok = updated.(tuiModel)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}
	if cancelCalls != 1 {
		t.Fatalf("expected cancel callback to remain idempotent, got %d", cancelCalls)
	}
	if !next.cancelRequested {
		t.Fatalf("expected cancelRequested to remain true")
	}
	if !strings.Contains(next.View(), "CANCELING") {
		t.Fatalf("expected CANCELING immediately after ctrl+c, got:\n%s", next.View())
	}
}

func TestTUIRunFailureCancelsAndWaitsForWorker(t *testing.T) {
	restore := runTUIProgram
	t.Cleanup(func() { runTUIProgram = restore })
	runTUIProgram = func(model tea.Model, opts ...tea.ProgramOption) (tea.Model, error) {
		return nil, errors.New("terminal init failed")
	}
	release := make(chan struct{})
	var cancelCalls int
	err := RunTUIWithWorker(NewSharedProgressState(), 80, 24, func() {
		cancelCalls++
		close(release)
	}, func() error {
		<-release
		return errors.New("worker stopped")
	})
	if cancelCalls != 1 {
		t.Fatalf("expected one cancel callback, got %d", cancelCalls)
	}
	if err == nil || !strings.Contains(err.Error(), "terminal init failed") || !strings.Contains(err.Error(), "worker stopped") {
		t.Fatalf("expected both renderer and worker errors, got %v", err)
	}
}

func TestTUIExternalQuitCancelsRunningWorker(t *testing.T) {
	restore := runTUIProgram
	t.Cleanup(func() { runTUIProgram = restore })
	runTUIProgram = func(model tea.Model, opts ...tea.ProgramOption) (tea.Model, error) {
		return model, nil
	}
	release := make(chan struct{})
	var cancelCalls int
	err := RunTUIWithWorker(NewSharedProgressState(), 80, 24, func() {
		cancelCalls++
		close(release)
	}, func() error {
		<-release
		return errors.New("worker canceled")
	})
	if cancelCalls != 1 {
		t.Fatalf("expected one cancel callback, got %d", cancelCalls)
	}
	if err == nil || !strings.Contains(err.Error(), "worker canceled") {
		t.Fatalf("expected worker error, got %v", err)
	}
}

func TestTUIFinishedWorkerDoesNotCancelAgain(t *testing.T) {
	restore := runTUIProgram
	t.Cleanup(func() { runTUIProgram = restore })
	runTUIProgram = func(model tea.Model, opts ...tea.ProgramOption) (tea.Model, error) {
		current := model.(tuiModel)
		err := <-current.doneCh
		updated, _ := current.Update(workerResultMsg{err: err})
		return updated, nil
	}
	var cancelCalls int
	err := RunTUIWithWorker(NewSharedProgressState(), 80, 24, func() {
		cancelCalls++
	}, func() error {
		return nil
	})
	if err != nil {
		t.Fatalf("expected finished worker to return nil, got %v", err)
	}
	if cancelCalls != 0 {
		t.Fatalf("expected no cancel after the worker finished, got %d", cancelCalls)
	}
}

func TestTUIWorkerCompletionAutoQuits(t *testing.T) {
	model := newTUIModel(NewSharedProgressState(), make(chan error), nil, 100, 30)
	updated, cmd := model.Update(workerResultMsg{err: nil})
	if cmd == nil {
		t.Fatalf("expected auto-quit command after worker completion")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected tea.QuitMsg after worker completion")
	}
	next, ok := updated.(tuiModel)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}
	if !next.done {
		t.Fatalf("expected done=true after worker completion")
	}
}

func TestTUIDoneStateQuitsOnAnyKey(t *testing.T) {
	model := newTUIModel(NewSharedProgressState(), make(chan error), nil, 100, 30)
	updated, _ := model.Update(workerResultMsg{err: nil})
	doneModel, ok := updated.(tuiModel)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}

	next, cmd := doneModel.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if cmd == nil {
		t.Fatalf("expected quit command on keypress after completion")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected tea.QuitMsg after completion keypress")
	}
	if !next.(tuiModel).done {
		t.Fatalf("expected model to remain in done state")
	}
}

func TestTUIDoneStateDoesNotAutoQuitOnTick(t *testing.T) {
	model := newTUIModel(NewSharedProgressState(), make(chan error), nil, 100, 30)
	updated, _ := model.Update(workerResultMsg{err: nil})
	doneModel, ok := updated.(tuiModel)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}

	updated, cmd := doneModel.Update(tickMsg(time.Now()))
	if cmd != nil {
		t.Fatalf("expected no tick command once run is done")
	}
	if !updated.(tuiModel).done {
		t.Fatalf("expected done state to persist")
	}
}

func TestTUIViewShowsDoneExitHint(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.RunStarted("run-123", "owner/repo", "feature/resize", "pr", "/tmp/deepreview/runs/run-123")
	reporter.RunFinished(true, "run completed successfully")

	model := newTUIModel(state, make(chan error), nil, 120, 30)
	model.done = true
	view := model.View()
	if !strings.Contains(view, "finishing...") {
		t.Fatalf("expected done-state exit hint, got:\n%s", view)
	}
}

func TestTUIViewLeavesRightEdgeUnderRandomizedInputs(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 250; iter++ {
		width := 2 + rng.Intn(199)
		height := 1 + rng.Intn(60)
		state := NewSharedProgressState()
		reporter := NewTUIProgressReporter(state)
		reporter.RunStarted(
			fmt.Sprintf("run-%03d", iter),
			randomDisplayText(rng, 24),
			randomDisplayText(rng, 18),
			"pr",
			"/tmp/deepreview/runs/random",
		)

		stageCount := 1 + rng.Intn(24)
		for i := 0; i < stageCount; i++ {
			stageName := randomDisplayText(rng, 48)
			msg := randomDisplayText(rng, 72)
			var round *int
			if rng.Intn(10) != 0 {
				r := 1 + rng.Intn(4)
				round = &r
			}
			reporter.StageStarted(stageName, round, msg)
			if rng.Intn(3) != 0 {
				reporter.StageProgress(stageName, randomDisplayText(rng, 80), round)
			}
			if rng.Intn(4) != 0 {
				reporter.StageFinished(stageName, round, rng.Intn(5) != 0, randomDisplayText(rng, 84))
			}
		}
		if rng.Intn(2) == 0 {
			reporter.RunFinished(rng.Intn(4) != 0, randomDisplayText(rng, 64))
		}

		model := newTUIModel(state, make(chan error), nil, width, height)
		model.tick = iter
		view := model.View()
		for i, line := range strings.Split(view, "\n") {
			if got := lipgloss.Width(line); got >= model.width {
				t.Fatalf(
					"iter=%d width=%d height=%d line=%d should leave right edge free: got=%d want<%d line=%q",
					iter, width, height, i+1, got, model.width, line,
				)
			}
		}
	}
}

func TestStandaloneTerminalWrapDriftModel(t *testing.T) {
	termWidth := 80
	// Exact-width writes trigger terminal auto-wrap before newline,
	// so each logical line consumes an extra terminal row.
	exactLines := []string{
		strings.Repeat("x", termWidth),
		strings.Repeat("y", termWidth),
	}
	if drift := rendererDriftRows(exactLines, termWidth); drift <= 0 {
		t.Fatalf("expected positive drift for exact-width lines, got %d", drift)
	}

	// Staying one column below terminal width avoids auto-wrap drift.
	safeLines := []string{
		strings.Repeat("x", termWidth-1),
		strings.Repeat("y", termWidth-1),
	}
	if drift := rendererDriftRows(safeLines, termWidth); drift != 0 {
		t.Fatalf("expected zero drift for sub-width lines, got %d", drift)
	}
}

func TestRenderedTUIViewHasNoWrapDriftAcrossRange(t *testing.T) {
	for width := 1; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 14, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			lines := strings.Split(view, "\n")
			if drift := rendererDriftRows(lines, model.width); drift != 0 {
				t.Fatalf("width=%d height=%d expected zero wrap drift, got %d", width, height, drift)
			}
		}
	}
}

func TestRenderedRowsForView(t *testing.T) {
	view := strings.Join([]string{
		strings.Repeat("x", 79),
		strings.Repeat("y", 80),
	}, "\n")
	if got := renderedRowsForView(view, 80); got != 3 {
		t.Fatalf("expected 3 rendered rows, got %d", got)
	}
}

func TestClampViewWidthUsesSafeGutter(t *testing.T) {
	view := strings.Join([]string{
		strings.Repeat("a", 200),
		strings.Repeat("b", 200),
	}, "\n")
	out := clampViewWidth(view, 80)
	for i, line := range strings.Split(out, "\n") {
		if got := lipgloss.Width(line); got > effectiveContentWidth(80) {
			t.Fatalf("line %d exceeds safe width after clamp: got=%d want<=%d", i+1, got, effectiveContentWidth(80))
		}
	}
}

func TestClampViewWidthShowsTruncationMarkerWhenPossible(t *testing.T) {
	line := strings.Repeat("x", 200)
	out := clampViewWidth(line, 24)
	if !strings.Contains(out, "...") {
		t.Fatalf("expected explicit truncation marker, got: %q", out)
	}
}

func TestTUIViewRespectsHeightAcrossRange(t *testing.T) {
	for width := 1; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 10, 12, 14, 16, 18, 20, 24, 30, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			if got := renderedViewRows(view, width); got > height {
				t.Fatalf("width=%d height=%d rows=%d exceeds viewport", width, height, got)
			}
		}
	}
}

func TestTUIViewUsesFullHeightAcrossRange(t *testing.T) {
	for width := 2; width <= 200; width++ {
		for _, height := range []int{3, 4, 8, 10, 12, 14, 16, 18, 20, 24, 30, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			if got := renderedViewRows(view, width); got != height {
				t.Fatalf("width=%d height=%d rows=%d should use full frame height", width, height, got)
			}
		}
	}
}

func TestTUIViewUsesFixedFrameShapeAcrossRange(t *testing.T) {
	for width := 2; width <= 200; width++ {
		for _, height := range []int{1, 2, 4, 8, 10, 12, 14, 16, 18, 20, 24, 30, 40, 60} {
			model := seededTUIModelForViewTests(width, height)
			view := model.View()
			lines := strings.Split(view, "\n")
			wantLines := effectiveFrameHeight(height)
			if len(lines) != wantLines {
				t.Fatalf("width=%d height=%d expected %d lines, got %d", width, height, wantLines, len(lines))
			}
			for i, line := range lines {
				if got := lipgloss.Width(line); got != width-1 {
					t.Fatalf("width=%d height=%d line=%d expected width=%d, got=%d", width, height, i+1, width-1, got)
				}
			}
		}
	}
}

func TestTUIViewRespectsHeightUnderRandomizedInputs(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for iter := 0; iter < 250; iter++ {
		width := 1 + rng.Intn(200)
		height := 1 + rng.Intn(60)
		state := NewSharedProgressState()
		reporter := NewTUIProgressReporter(state)
		reporter.RunStarted(
			fmt.Sprintf("run-height-%03d", iter),
			randomDisplayText(rng, 24),
			randomDisplayText(rng, 18),
			"pr",
			"/tmp/deepreview/runs/random",
		)

		stageCount := 1 + rng.Intn(24)
		for i := 0; i < stageCount; i++ {
			stageName := randomDisplayText(rng, 48)
			msg := randomDisplayText(rng, 72)
			var round *int
			if rng.Intn(10) != 0 {
				r := 1 + rng.Intn(4)
				round = &r
			}
			reporter.StageStarted(stageName, round, msg)
			if rng.Intn(3) != 0 {
				reporter.StageProgress(stageName, randomDisplayText(rng, 80), round)
			}
			if rng.Intn(4) != 0 {
				reporter.StageFinished(stageName, round, rng.Intn(5) != 0, randomDisplayText(rng, 84))
			}
		}
		if rng.Intn(2) == 0 {
			reporter.RunFinished(rng.Intn(4) != 0, randomDisplayText(rng, 64))
		}

		model := newTUIModel(state, make(chan error), nil, width, height)
		model.tick = iter
		view := model.View()
		if got := renderedViewRows(view, width); got > height {
			t.Fatalf("iter=%d width=%d height=%d rows=%d exceeds viewport", iter, width, height, got)
		}
	}
}

func seededTUIModelForViewTests(width, height int) tuiModel {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.RunStarted("run-123", "owner/repo", "feature/resize", "pr", "/tmp/deepreview/runs/run-123")

	r1 := 1
	r2 := 2
	reporter.StageStarted("prepare", nil, "cloning/fetching managed repository")
	reporter.StageFinished("prepare", nil, true, "done")
	reporter.StageStarted("independent review stage", &r1, "spawning independent reviewers")
	reporter.StageProgress("independent review stage", "completed workers: 1/4", &r1)
	reporter.StageFinished("independent review stage", &r1, true, "reports: 4")
	reporter.StageStarted("execute stage", &r1, "running execute prompt queue")
	reporter.StageFinished("execute stage", &r1, true, "decision=continue")
	reporter.StageStarted("independent review stage", &r2, "spawning independent reviewers")
	reporter.StageProgress("independent review stage", "completed workers: 2/4", &r2)

	model := newTUIModel(state, make(chan error), nil, 0, 0)
	model.width = width
	model.height = height
	model.tick = 7
	return model
}

func randomDisplayText(rng *rand.Rand, maxLen int) string {
	if maxLen < 1 {
		maxLen = 1
	}
	length := 1 + rng.Intn(maxLen)
	var b strings.Builder
	tokens := []string{
		"a", "b", "c", "1", "2", "-", "_", " ", ".", ":", "/", "界",
		"\n", "\t", "\r", "\x07", "\x1b[31m", "\x1b[0m",
	}
	for i := 0; i < length; i++ {
		b.WriteString(tokens[rng.Intn(len(tokens))])
	}
	return b.String()
}

func rendererDriftRows(lines []string, termWidth int) int {
	if termWidth <= 0 {
		return 0
	}
	consumed := 0
	for _, line := range lines {
		consumed += terminalRowsForLine(line, termWidth)
	}
	return consumed - len(lines)
}

func renderedViewRows(view string, termWidth int) int {
	if strings.TrimSpace(view) == "" {
		return 0
	}
	rows := 0
	for _, line := range strings.Split(view, "\n") {
		rows += terminalRowsForLine(line, termWidth)
	}
	return rows
}

func terminalRowsForLine(line string, termWidth int) int {
	if termWidth <= 0 {
		return 1
	}
	width := lipgloss.Width(line)
	return 1 + (width / termWidth)
}

func TestRunTUIWithWorkerRecoversPanic(t *testing.T) {
	previousRun := runTUIProgram
	t.Cleanup(func() { runTUIProgram = previousRun })

	runTUIProgram = func(model tea.Model, _ ...tea.ProgramOption) (tea.Model, error) {
		m := model.(tuiModel)
		msg := waitWorkerCmd(m.doneCh)()
		updated, _ := m.Update(msg)
		return updated, nil
	}

	err := RunTUIWithWorker(NewSharedProgressState(), 80, 24, nil, func() error {
		panic("boom in worker")
	})
	if err == nil {
		t.Fatal("expected recovered panic error, got nil")
	}
	if !strings.Contains(err.Error(), "TUI worker panicked: boom in worker") {
		t.Fatalf("unexpected panic error: %v", err)
	}
}

func TestRunTUIWithWorkerCtrlCReturnsInterruptExitCode(t *testing.T) {
	previousRun := runTUIProgram
	t.Cleanup(func() { runTUIProgram = previousRun })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runTUIProgram = func(model tea.Model, _ ...tea.ProgramOption) (tea.Model, error) {
		m := model.(tuiModel)
		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
		m = updated.(tuiModel)
		if cmd != nil {
			cmd()
		}
		msg := waitWorkerCmd(m.doneCh)()
		updated, _ = m.Update(msg)
		return updated, nil
	}

	err := RunTUIWithWorker(NewSharedProgressState(), 80, 24, cancel, func() error {
		<-ctx.Done()
		return WrapDeepReviewError("independent review stage failed: worker-01 error: %w", &CommandExecutionError{
			Message:  "command canceled: codex",
			Code:     130,
			Canceled: true,
		})
	})
	if !isInterruptError(err) {
		t.Fatalf("expected wrapped interrupt error, got %v", err)
	}
	if code := reviewExitCode(err, false); code != 130 {
		t.Fatalf("expected exit code 130, got %d", code)
	}
}

func TestTUIShowsRestartsWarningChipOnlyWhenPositive(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	var _ InactivityRestartAwareProgressReporter = reporter
	reporter.RunStarted("run-restarts", "owner/repo", "feature/x", ModePR, "/tmp/run")
	reporter.StageStarted("independent review stage", roundPtr(1), "running")

	doneCh := make(chan error, 1)
	model := newTUIModel(state, doneCh, nil, 120, 30)

	plainBefore := ansi.Strip(model.View())
	if strings.Contains(plainBefore, "RESTARTS") {
		t.Fatalf("did not expect RESTARTS chip when inactivityRestarts == 0, got:\n%s", plainBefore)
	}

	reporter.RecordInactivityRestart()
	reporter.RecordInactivityRestart()

	plainAfter := ansi.Strip(model.View())
	if !strings.Contains(plainAfter, "RESTARTS 2") {
		t.Fatalf("expected RESTARTS 2 chip when inactivityRestarts == 2, got:\n%s", plainAfter)
	}
}

func TestTUIDeliveryHeartbeatAndRestartPreserveSingleDeliveryRowAndRoundHeader(t *testing.T) {
	state := NewSharedProgressState()
	reporter := NewTUIProgressReporter(state)
	reporter.SetMaxRounds(3)
	reporter.RunStarted("run-delivery", "owner/repo", "feature/x", ModePR, "/tmp/run")

	reporter.StageStarted("prepare", nil, "syncing")
	reporter.StageFinished("prepare", nil, true, "ready")
	reporter.StageStarted("independent review stage", roundPtr(1), "reviewing")
	reporter.StageFinished("independent review stage", roundPtr(1), true, "done")
	reporter.StageStarted("execute stage", roundPtr(1), "executing")
	reporter.StageFinished("execute stage", roundPtr(1), true, "stop")
	reporter.StageStarted("delivery", nil, "validating delivery inputs and publishing results")

	// Simulate heartbeat and restart updates reported with round=0 / optionalRoundPtr(0).
	zero := 0
	reporter.StageProgress("delivery / merge-ready publish", "running codex delivery workflow (elapsed 15s)", optionalRoundPtr(0))
	reporter.StageProgress("delivery", "getting branch and PR into merge-ready state (elapsed 15s)", optionalRoundPtr(0))
	reporter.StageProgress("delivery", "delivery / merge-ready publish inactive for 2s; restarting attempt 2/2", &zero)

	snapshot := state.Snapshot()
	deliveryRows := 0
	var deliveryMessage string
	for _, stage := range snapshot.Stages {
		if stage.Name == "delivery" {
			deliveryRows++
			deliveryMessage = stage.Message
			if stage.RoundNumber != nil {
				t.Fatalf("expected delivery stage RoundNumber to be nil, got %d", *stage.RoundNumber)
			}
			if stage.Status != "running" {
				t.Fatalf("expected delivery stage to remain running, got %q", stage.Status)
			}
		}
		if stage.RoundNumber != nil && *stage.RoundNumber <= 0 {
			t.Fatalf("unexpected non-positive round number on stage %q: %d", stage.Name, *stage.RoundNumber)
		}
	}
	if deliveryRows != 1 {
		t.Fatalf("expected exactly 1 delivery stage row, got %d (%+v)", deliveryRows, snapshot.Stages)
	}
	if !strings.Contains(deliveryMessage, "restarting attempt 2/2") {
		t.Fatalf("expected delivery stage message to be updated in place, got %q", deliveryMessage)
	}

	model := newTUIModel(state, make(chan error, 1), nil, 120, 30)
	plain := ansi.Strip(model.View())
	if strings.Contains(plain, "round 0/3") || strings.Contains(plain, "round 0 ") || strings.Contains(plain, "r0 /") {
		t.Fatalf("did not expect round 0 in TUI view, got:\n%s", plain)
	}
	if !strings.Contains(plain, "round 1/3") {
		t.Fatalf("expected TUI header to stay at round 1/3 during delivery, got:\n%s", plain)
	}
	if !strings.Contains(plain, "delivery / merge-ready publish inactive for 2s") {
		t.Fatalf("expected updated delivery message in TUI view, got:\n%s", plain)
	}
}

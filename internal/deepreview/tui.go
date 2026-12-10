package deepreview

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type workerResultMsg struct {
	err error
}
type tickMsg time.Time

func tickCmd() tea.Cmd {
	return tea.Tick(1*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}
func waitWorkerCmd(doneCh <-chan error) tea.Cmd {
	return func() tea.Msg {
		err := <-doneCh
		return workerResultMsg{err: err}
	}
}

type tuiModel struct {
	state           *SharedProgressState
	doneCh          <-chan error
	requestCancel   func()
	cancelRequested bool
	workerErr       error
	done            bool
	width           int
	height          int
	tick            int
}

func newTUIModel(state *SharedProgressState, doneCh <-chan error, requestCancel func(), width, height int) tuiModel {
	return tuiModel{
		state:         state,
		doneCh:        doneCh,
		requestCancel: requestCancel,
		width:         width,
		height:        height,
	}
}
func (m tuiModel) Init() tea.Cmd {
	return tea.Batch(tickCmd(), waitWorkerCmd(m.doneCh))
}
func (m tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case tea.KeyMsg:
		if m.done {
			return m, tea.Quit
		}
		if msg.String() == "ctrl+c" {
			if !m.cancelRequested {
				m.cancelRequested = true
				return m, requestCancelCmd(m.requestCancel)
			}
			return m, nil
		}
	case workerResultMsg:
		m.done = true
		m.workerErr = msg.err
		return m, tea.Quit
	case tickMsg:
		if m.done {
			return m, nil
		}
		m.tick++
		return m, tickCmd()
	}
	return m, nil
}

var (
	spinnerFrames = []string{"|", "/", "-", "\\"}

	headerStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("231")).Background(lipgloss.Color("24")).Padding(0, 1)
	accentStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("45"))
	subtleStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	valueStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	runningStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("11"))
	successStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10"))
	errorStyle       = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("9"))
	borderStyle      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	tableBorderStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("33")).Padding(0, 1)
	highlightStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("51"))
	tableHeaderStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("117"))
	zebraStyle       = lipgloss.NewStyle().Background(lipgloss.Color("235"))
	chipBaseStyle    = lipgloss.NewStyle().Bold(true).Padding(0, 1)
)

const (
	ansiReset            = "\x1b[0m"
	viewportRightGutter  = 1
	viewportBottomGutter = 0
	timelineSafetyGutter = 0
	defaultContentWidth  = 72
	sectionSeparator     = "\n"
	tuiWorkerExitTimeout = 30 * time.Second
)

type stageActivity struct {
	round   string
	name    string
	status  string
	elapsed string
	message string
}

func latestActivity(snapshot ProgressSnapshot) stageActivity {
	if len(snapshot.Stages) == 0 {
		return stageActivity{
			round:   "-",
			name:    "none",
			status:  "idle",
			elapsed: "00:00",
			message: "waiting for first stage",
		}
	}
	for i := len(snapshot.Stages) - 1; i >= 0; i-- {
		row := snapshot.Stages[i]
		if row.Status == "running" {
			return stageActivity{
				round:   stageRound(row.RoundNumber),
				name:    normalizeDisplayText(row.Name),
				status:  normalizeDisplayText(row.Status),
				elapsed: fmtDuration(row.Elapsed),
				message: normalizeDisplayText(row.Message),
			}
		}
	}
	row := snapshot.Stages[len(snapshot.Stages)-1]
	return stageActivity{
		round:   stageRound(row.RoundNumber),
		name:    normalizeDisplayText(row.Name),
		status:  normalizeDisplayText(row.Status),
		elapsed: fmtDuration(row.Elapsed),
		message: normalizeDisplayText(row.Message),
	}
}
func stageRound(roundNumber *int) string {
	if roundNumber == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *roundNumber)
}
func isPlannableStage(name string) bool {
	switch name {
	case "prepare", "independent review stage", "execute stage", "delivery":
		return true
	default:
		return false
	}
}
func plannedTimelineRows(snapshot ProgressSnapshot) ([]StageSnapshot, bool) {
	if snapshot.MaxRounds < 1 || snapshot.MaxRounds > maxReviewRounds {
		return nil, false
	}

	latestByKey := make(map[string]StageSnapshot)
	for _, row := range snapshot.Stages {
		if !isPlannableStage(row.Name) {
			continue
		}
		key := row.Name + "|" + stageRound(row.RoundNumber)
		latestByKey[key] = row
	}

	pendingRow := func(name string, round *int) StageSnapshot {
		message := "waiting"
		if round != nil {
			message = "waiting for round start"
		}
		return StageSnapshot{
			RoundNumber: copyRoundPtr(round),
			Name:        name,
			Status:      "pending",
			Message:     message,
			Elapsed:     0,
		}
	}

	rows := make([]StageSnapshot, 0, snapshot.MaxRounds*2+2)
	if row, ok := latestByKey["prepare|-"]; ok {
		rows = append(rows, row)
	} else {
		rows = append(rows, pendingRow("prepare", nil))
	}
	for round := 1; round <= snapshot.MaxRounds; round++ {
		r := round
		independentKey := "independent review stage|" + stageRound(&r)
		if row, ok := latestByKey[independentKey]; ok {
			rows = append(rows, row)
		} else {
			rows = append(rows, pendingRow("independent review stage", &r))
		}
		executeKey := "execute stage|" + stageRound(&r)
		if row, ok := latestByKey[executeKey]; ok {
			rows = append(rows, row)
		} else {
			rows = append(rows, pendingRow("execute stage", &r))
		}
	}
	if row, ok := latestByKey["delivery|-"]; ok {
		rows = append(rows, row)
	} else {
		rows = append(rows, pendingRow("delivery", nil))
	}
	return rows, true
}
func statusMarker(status string, isActive bool) string {
	if isActive && status == "running" {
		return ">"
	}
	switch status {
	case "running":
		return "~"
	case "done":
		return "+"
	case "failed":
		return "x"
	default:
		return "-"
	}
}
func (m tuiModel) View() string {
	if m.width > 0 && m.width <= 1 {
		return ""
	}
	snapshot := m.state.Snapshot()
	spinner := spinnerFrames[m.tick%len(spinnerFrames)]
	now := time.Now()
	end := now
	if snapshot.RunFinishedAt != nil {
		end = *snapshot.RunFinishedAt
	}
	elapsed := end.Sub(snapshot.RunStartedAt)

	doneCount := 0
	runningCount := 0
	failedCount := 0
	for _, row := range snapshot.Stages {
		switch row.Status {
		case "done":
			doneCount++
		case "running":
			runningCount++
		case "failed":
			failedCount++
		}
	}
	contentWidth := effectiveContentWidth(m.width)
	panelWidth := alignedPanelWidth(contentWidth)
	if m.width > 0 && contentWidth < 28 {
		label := runProgressLabel(snapshot)
		roundLabel := "round " + currentRoundLabel(snapshot)
		if m.cancelRequested && !m.done && ansi.StringWidth("canceling") <= contentWidth {
			label = "canceling"
		} else if ansi.StringWidth(label) > contentWidth {
			label = roundLabel
		}
		compactTitle := fit(label, contentWidth)
		latest := fit(latestStageLine(snapshot), contentWidth)
		return finalizeView(strings.Join([]string{compactTitle, latest}, "\n"), m.width, m.height)
	}

	lines := make([]string, 0, 10)
	headerInnerWidth := panelInnerWidth(headerStyle, panelWidth)
	rightHintText := "ctrl+c to cancel"
	if m.cancelRequested && !m.done {
		rightHintText = "canceling..."
	}
	if m.done {
		rightHintText = "finishing..."
	}
	rightHint := subtleStyle.Render(rightHintText)
	hintWidth := lipgloss.Width(rightHint)
	budget := headerInnerWidth - hintWidth - 1
	topPlain := fitHeaderProgress(snapshot, elapsed, spinner, m.cancelRequested && !m.done, budget)
	headerLine := joinHeaderWithRightHint(topPlain, rightHint, headerInnerWidth)
	styledHeader := headerStyle.Render(headerLine)
	lines = append(lines, styledHeader)

	runChipStyle := chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("24"))
	runState := "RUNNING"
	if m.cancelRequested && snapshot.Success == nil {
		runState = "CANCELING"
		runChipStyle = chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("172"))
	} else if snapshot.Success != nil && *snapshot.Success {
		runState = "SUCCESS"
		runChipStyle = chipBaseStyle.Foreground(lipgloss.Color("22")).Background(lipgloss.Color("120"))
	} else if snapshot.Success != nil && !*snapshot.Success {
		runState = "FAILED"
		runChipStyle = chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("160"))
	}
	stageChip := chip(chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("62")), fmt.Sprintf("STAGES %d", len(snapshot.Stages)))
	runningChip := chip(chipBaseStyle.Foreground(lipgloss.Color("16")).Background(lipgloss.Color("228")), fmt.Sprintf("RUNNING %d", runningCount))
	doneChip := chip(chipBaseStyle.Foreground(lipgloss.Color("22")).Background(lipgloss.Color("120")), fmt.Sprintf("DONE %d", doneCount))
	failedChipStyle := chipBaseStyle.Foreground(lipgloss.Color("52")).Background(lipgloss.Color("215"))
	if failedCount > 0 {
		failedChipStyle = chipBaseStyle.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("160"))
	}
	failedChip := chip(failedChipStyle, fmt.Sprintf("FAILED %d", failedCount))
	chips := []string{
		chip(runChipStyle, runState),
		stageChip,
		runningChip,
		doneChip,
		failedChip,
	}
	if snapshot.InactivityRestarts > 0 {
		restartChipStyle := chipBaseStyle.Foreground(lipgloss.Color("16")).Background(lipgloss.Color("214"))
		chips = append(chips, chip(restartChipStyle, fmt.Sprintf("RESTARTS %d", snapshot.InactivityRestarts)))
	}
	badgeLine := joinChipsWithinWidth(chips, panelWidth)
	lines = append(lines, badgeLine+ansiReset)

	activity := latestActivity(snapshot)
	maxRoundsLabel := "-"
	if snapshot.MaxRounds > 0 {
		maxRoundsLabel = fmt.Sprintf("%d", snapshot.MaxRounds)
	}
	metaLines := []string{
		"run: " + orFallback(snapshot.RunID, "starting..."),
		"repo: " + orFallback(snapshot.Repo, "-"),
		"branch: " + orFallback(snapshot.SourceBranch, "-") + "    mode: " + orFallback(snapshot.Mode, "-"),
		"max rounds: " + maxRoundsLabel,
		"artifacts: " + orFallback(snapshot.RunRoot, "-"),
		"latest: " + latestStageLine(snapshot),
		"active: r" + activity.round + " / " + activity.name + " / " + activity.status + " / " + activity.elapsed,
	}
	if strings.TrimSpace(activity.message) != "" {
		metaLines = append(metaLines, "details: "+activity.message)
	}
	contextBox := renderPanel(borderStyle, "run context", metaLines, panelWidth)
	lines = append(lines, valueStyle.Render(contextBox))

	if m.width < 60 || m.height < 12 {
		// The context panel is taller than a short terminal. Keep the fitted
		// header, which leads with the current round, and the active stage.
		compactView := []string{styledHeader}
		timelineRows := snapshot.Stages
		timelineTitle := "stage timeline"
		if plannedRows, ok := plannedTimelineRows(snapshot); ok {
			timelineRows = plannedRows
			timelineTitle = "planned stage timeline"
		}
		compactRows := stageRowsLimit(compactView, m.width, m.height)
		rows, hiddenOlder := focusTimelineWindow(timelineRows, compactRows)
		compactLines := make([]string, 0, len(rows)+2)
		compactInner := panelInnerWidth(tableBorderStyle, panelWidth)
		if len(rows) == 0 {
			compactLines = append(compactLines, subtleStyle.Render(fit("- waiting for first stage...", compactInner)))
		}
		for _, row := range rows {
			compactLines = append(compactLines, renderCompactRow(row, compactInner))
		}
		if hiddenOlder > 0 {
			compactLines = append(compactLines, subtleStyle.Render(fit(fmt.Sprintf("history: %d older stage(s) hidden", hiddenOlder), compactInner)))
		}
		compactView = append(compactView, renderPanel(tableBorderStyle, fmt.Sprintf("%s (compact %d/%d)", timelineTitle, len(rows), len(timelineRows)), compactLines, panelWidth))
		return finalizeView(joinSections(compactView), m.width, m.height)
	}

	tableInner := panelInnerWidth(tableBorderStyle, panelWidth)
	stageCol, statusCol, timeCol, detailsCol := timelineColumns(tableInner)

	head := fmt.Sprintf("%5s  %-*s  %-*s %-*s  %s", "rnd", stageCol, "stage", statusCol, "status", timeCol, "time", "details")
	sep := fmt.Sprintf("%s  %s  %s %s  %s", strings.Repeat("-", 5), strings.Repeat("-", stageCol), strings.Repeat("-", statusCol), strings.Repeat("-", timeCol), strings.Repeat("-", detailsCol))

	availableRows := stageRowsLimit(lines, m.width, m.height)
	timelineRows := snapshot.Stages
	timelineTitle := "stage timeline"
	if plannedRows, ok := plannedTimelineRows(snapshot); ok {
		timelineRows = plannedRows
		timelineTitle = "planned stage timeline"
	}
	rows, hiddenOlder := focusTimelineWindow(timelineRows, availableRows)
	tableLines := []string{
		tableHeaderStyle.Render(fit(head, tableInner)),
		subtleStyle.Render(fit(sep, tableInner)),
	}
	for idx, row := range rows {
		roundLabel := "-"
		if row.RoundNumber != nil {
			roundLabel = fmt.Sprintf("%d", *row.RoundNumber)
		}
		stageName := normalizeDisplayText(row.Name)
		statusRaw := normalizeDisplayText(row.Status)
		message := normalizeDisplayText(row.Message)
		status := fit(statusRaw, statusCol)
		statusStyle := statusTextStyle(statusRaw)
		stageStyle := valueStyle
		isActive := statusRaw == "running"
		if isActive {
			stageStyle = highlightStyle
		}
		line := subtleStyle.Render(fmt.Sprintf("%s%4s  ", statusMarker(statusRaw, isActive), roundLabel)) +
			stageStyle.Render(fmt.Sprintf("%-*s", stageCol, fit(stageName, stageCol))) + "  " +
			statusStyle.Render(fmt.Sprintf("%-*s", statusCol, status)) + " " +
			valueStyle.Render(fmt.Sprintf("%-*s", timeCol, fmtDuration(row.Elapsed))) + "  " +
			valueStyle.Render(fit(message, detailsCol))
		if idx%2 == 1 {
			line = zebraStyle.Render(line)
		}
		tableLines = append(tableLines, line)
	}
	if hiddenOlder > 0 {
		tableLines = append(tableLines, subtleStyle.Render(fit(fmt.Sprintf("history: %d older stage(s) hidden", hiddenOlder), tableInner)))
	}
	lines = append(lines, renderPanel(tableBorderStyle, fmt.Sprintf("%s (%d/%d visible)", timelineTitle, len(rows), len(timelineRows)), tableLines, panelWidth))

	return finalizeView(joinSections(lines), m.width, m.height)
}
func requestCancelCmd(requestCancel func()) tea.Cmd {
	return func() tea.Msg {
		if requestCancel != nil {
			requestCancel()
		}
		return tuiCancelRequestedMsg{}
	}
}

type tuiCancelRequestedMsg struct{}

var runTUIProgram = func(model tea.Model, opts ...tea.ProgramOption) (tea.Model, error) {
	return tea.NewProgram(model, opts...).Run()
}

func RunTUIWithWorker(state *SharedProgressState, initialWidth, initialHeight int, requestCancel func(), worker func() error) error {
	doneCh := make(chan error, 1)
	workerDone := make(chan struct{})
	var workerErr error
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				workerErr = NewDeepReviewError("TUI worker panicked: %v", recovered)
			}
			close(workerDone)
			doneCh <- workerErr
		}()
		workerErr = worker()
	}()

	finalModel, runErr := runTUIProgram(
		newTUIModel(state, doneCh, requestCancel, initialWidth, initialHeight),
		tea.WithAltScreen(),
	)
	if !workerHasFinished(workerDone) {
		if requestCancel != nil {
			requestCancel()
		}
		select {
		case <-workerDone:
		case <-time.After(tuiWorkerExitTimeout):
			return errors.Join(runErr, NewDeepReviewError("timed out waiting for TUI worker to exit"))
		}
	}
	<-workerDone
	if runErr != nil {
		return errors.Join(runErr, workerErr)
	}
	if m, ok := finalModel.(tuiModel); ok && m.workerErr != nil {
		return m.workerErr
	}
	return workerErr
}
func workerHasFinished(workerDone <-chan struct{}) bool {
	select {
	case <-workerDone:
		return true
	default:
		return false
	}
}

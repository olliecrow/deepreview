package deepreview

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/term"
)

type ParsedArgs struct {
	Config ReviewConfig
	NoTUI  bool
}

const (
	defaultConcurrency         = 4
	defaultMaxRounds           = 5
	maxConcurrency             = 64
	maxReviewRounds            = 100
	defaultCodexTimeoutSeconds = 3600
	defaultReviewInactivitySec = 300
	defaultReviewActivityPollS = 15
	defaultReviewMaxRestarts   = 1
)

type commandParseOptions struct {
	name            string
	helpText        func() string
	allowReviewOnly bool
}

func ParseReviewArgs(args []string, now time.Time) (ParsedArgs, error) {
	return parseCommandArgs(args, now, commandParseOptions{
		name:            "review",
		helpText:        ReviewHelpText,
		allowReviewOnly: true,
	})
}

func parseDoctorArgs(args []string, now time.Time) (ParsedArgs, error) {
	return parseCommandArgs(args, now, commandParseOptions{
		name:            "doctor",
		helpText:        DoctorHelpText,
		allowReviewOnly: false,
	})
}

func parseDryRunArgs(args []string, now time.Time) (ParsedArgs, error) {
	return parseCommandArgs(args, now, commandParseOptions{
		name:            "dry-run",
		helpText:        DryRunHelpText,
		allowReviewOnly: false,
	})
}

func parseCommandArgs(args []string, now time.Time, opts commandParseOptions) (ParsedArgs, error) {
	var repoFromPrefix string
	flagArgs := args
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		repoFromPrefix = args[0]
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet(opts.name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, opts.helpText())
	}

	sourceBranch := fs.String("source-branch", "", "source branch to review")
	concurrency := fs.Int("concurrency", defaultConcurrency, "independent review concurrency")
	maxRounds := fs.Int("max-rounds", defaultMaxRounds, "max rounds")
	mode := fs.String("mode", ModePR, "delivery mode")
	yolo := fs.Bool("yolo", false, "alias for --mode yolo")
	trustRepo := fs.Bool("trust-repo", false, "run repository code with operator privileges")
	var noTUI *bool
	var retainRawLogs *bool
	if opts.allowReviewOnly {
		noTUI = fs.Bool("no-tui", false, "disable terminal UI")
		retainRawLogs = fs.Bool("retain-raw-logs", false, "keep raw Codex stdout and stderr logs")
	}

	if err := fs.Parse(flagArgs); err != nil {
		return ParsedArgs{}, err
	}
	sourceBranchSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "source-branch" {
			sourceBranchSet = true
		}
	})
	if sourceBranchSet {
		if err := validateExplicitSourceBranch(*sourceBranch); err != nil {
			return ParsedArgs{}, err
		}
	}
	repo := strings.TrimSpace(repoFromPrefix)
	remaining := fs.Args()
	if repo == "" && len(remaining) > 0 {
		if len(remaining) != 1 {
			return ParsedArgs{}, NewDeepReviewError("expected at most one repo locator (path, owner/repo, or URL)")
		}
		repo = strings.TrimSpace(remaining[0])
	} else if len(remaining) > 0 {
		return ParsedArgs{}, NewDeepReviewError("unexpected extra arguments: %v", remaining)
	}

	finalMode := strings.ToLower(strings.TrimSpace(*mode))
	if *yolo {
		finalMode = ModeYolo
	}
	if finalMode != ModePR && finalMode != ModeYolo {
		return ParsedArgs{}, NewDeepReviewError("--mode must be one of: pr, yolo")
	}
	if *concurrency < 1 || *concurrency > maxConcurrency {
		return ParsedArgs{}, NewDeepReviewError("--concurrency must be from 1 to %d", maxConcurrency)
	}
	if *maxRounds < 1 || *maxRounds > maxReviewRounds {
		return ParsedArgs{}, NewDeepReviewError("--max-rounds must be from 1 to %d", maxReviewRounds)
	}
	reviewInactivitySec, err := envNonNegativeInt("DEEPREVIEW_REVIEW_INACTIVITY_SECONDS", defaultReviewInactivitySec)
	if err != nil {
		return ParsedArgs{}, err
	}
	reviewActivityPollS, err := envNonNegativeInt("DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS", defaultReviewActivityPollS)
	if err != nil {
		return ParsedArgs{}, err
	}
	reviewMaxRestarts, err := envNonNegativeInt("DEEPREVIEW_REVIEW_MAX_RESTARTS", defaultReviewMaxRestarts)
	if err != nil {
		return ParsedArgs{}, err
	}
	reviewInactivity, err := durationFromSeconds("DEEPREVIEW_REVIEW_INACTIVITY_SECONDS", reviewInactivitySec)
	if err != nil {
		return ParsedArgs{}, err
	}
	reviewActivityPoll, err := durationFromSeconds("DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS", reviewActivityPollS)
	if err != nil {
		return ParsedArgs{}, err
	}
	codexTimeout, err := durationFromSeconds("codex timeout", defaultCodexTimeoutSeconds)
	if err != nil {
		return ParsedArgs{}, err
	}

	workspaceRoot, err := WorkspaceRootFromEnv()
	if err != nil {
		return ParsedArgs{}, err
	}
	gitBin := envOrDefault("DEEPREVIEW_GIT_BIN", "git")
	resolvedRepo, resolvedBranch, err := inferRepoAndBranch(gitBin, repo, strings.TrimSpace(*sourceBranch))
	if err != nil {
		return ParsedArgs{}, err
	}

	runID, err := BuildRunID(now)
	if err != nil {
		return ParsedArgs{}, err
	}

	noTUIVal := false
	if noTUI != nil {
		noTUIVal = *noTUI
	}
	retainRawLogsVal := false
	if retainRawLogs != nil {
		retainRawLogsVal = *retainRawLogs
	}

	cfg := ReviewConfig{
		Repo:                resolvedRepo,
		SourceBranch:        resolvedBranch,
		Concurrency:         *concurrency,
		MaxRounds:           *maxRounds,
		ReviewInactivitySec: reviewInactivitySec,
		ReviewActivityPollS: reviewActivityPollS,
		ReviewMaxRestarts:   reviewMaxRestarts,
		Mode:                finalMode,
		TrustRepo:           *trustRepo,
		RetainRawLogs:       retainRawLogsVal,
		WorkspaceRoot:       workspaceRoot,
		RunID:               runID,
		GitBin:              gitBin,
		CodexBin:            envOrDefault("DEEPREVIEW_CODEX_BIN", "codex"),
		GhBin:               envOrDefault("DEEPREVIEW_GH_BIN", "gh"),
		CodexTimeoutSeconds: defaultCodexTimeoutSeconds,
		CodexTimeout:        codexTimeout,
		ReviewInactivity:    reviewInactivity,
		ReviewActivityPoll:  reviewActivityPoll,
	}

	return ParsedArgs{Config: cfg, NoTUI: noTUIVal}, nil
}

func validateExplicitSourceBranch(raw string) error {
	if raw == "" {
		return NewDeepReviewError("--source-branch must not be empty")
	}
	if strings.HasPrefix(raw, "-") {
		return NewDeepReviewError("--source-branch must not start with '-': %q", raw)
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ':' {
			return NewDeepReviewError("--source-branch contains invalid character: %q", raw)
		}
	}
	return nil
}
func durationFromSeconds(name string, seconds int) (time.Duration, error) {
	if seconds < 0 {
		return 0, NewDeepReviewError("%s must be >= 0", name)
	}
	limit := int64(math.MaxInt64) / int64(time.Second)
	if int64(seconds) > limit {
		return 0, NewDeepReviewError("%s overflows a duration", name)
	}
	return time.Duration(seconds) * time.Second, nil
}
func validateReviewLimits(cfg *ReviewConfig) error {
	if cfg.Concurrency < 1 || cfg.Concurrency > maxConcurrency {
		return NewDeepReviewError("--concurrency must be from 1 to %d", maxConcurrency)
	}
	if cfg.MaxRounds < 1 || cfg.MaxRounds > maxReviewRounds {
		return NewDeepReviewError("--max-rounds must be from 1 to %d", maxReviewRounds)
	}
	if _, err := durationFromSeconds("DEEPREVIEW_REVIEW_INACTIVITY_SECONDS", cfg.ReviewInactivitySec); err != nil {
		return err
	}
	if _, err := durationFromSeconds("DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS", cfg.ReviewActivityPollS); err != nil {
		return err
	}
	timeout, err := durationFromSeconds("codex timeout", cfg.CodexTimeoutSeconds)
	if err != nil {
		return err
	}
	if cfg.CodexTimeout <= 0 {
		cfg.CodexTimeout = timeout
	}
	if cfg.ReviewInactivity <= 0 && cfg.ReviewInactivitySec > 0 {
		inactivity, err := durationFromSeconds("DEEPREVIEW_REVIEW_INACTIVITY_SECONDS", cfg.ReviewInactivitySec)
		if err != nil {
			return err
		}
		cfg.ReviewInactivity = inactivity
	}
	if cfg.ReviewActivityPoll <= 0 && cfg.ReviewActivityPollS > 0 {
		poll, err := durationFromSeconds("DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS", cfg.ReviewActivityPollS)
		if err != nil {
			return err
		}
		cfg.ReviewActivityPoll = poll
	}
	return nil
}
func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
func envNonNegativeInt(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, NewDeepReviewError("%s must be a non-negative integer, got %q", key, raw)
	}
	if value < 0 {
		return 0, NewDeepReviewError("%s must be >= 0, got %d", key, value)
	}
	return value, nil
}
func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}
func RunCLI(argv []string) int {
	if len(argv) == 0 {
		PrintUsage()
		return 1
	}
	if isHelpArg(argv[0]) {
		PrintUsage()
		return 0
	}
	switch argv[0] {
	case "review":
		return runReviewCommand(argv[1:])
	case "doctor":
		return runDoctorCommand(argv[1:])
	case "dry-run":
		return runDryRunCommand(argv[1:])
	case "completion":
		return runCompletionCommand(argv[1:])
	default:
		fmt.Fprintf(os.Stderr, "deepreview error: unsupported command: %s\n", argv[0])
		PrintUsage()
		return 1
	}
}
func runCompletionCommand(args []string) int {
	if len(args) >= 1 && isHelpArg(args[0]) {
		fmt.Fprint(os.Stdout, CompletionHelpText())
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "deepreview error: completion accepts zero or one shell argument (bash or zsh)")
		return 1
	}
	shell := "bash"
	if len(args) == 1 {
		shell = strings.ToLower(strings.TrimSpace(args[0]))
	}
	script, err := completionScript(shell)
	if err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	fmt.Fprint(os.Stdout, script)
	return 0
}
func completionScript(shell string) (string, error) {
	switch shell {
	case "bash":
		return `# bash completion for deepreview
_deepreview_completion() {
  local cur prev words cword
  _init_completion || return
  local commands="review doctor dry-run completion help"
  if [[ ${cword} -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "${commands}" -- "${cur}") )
    return
  fi
  case "${words[1]}" in
    completion)
      COMPREPLY=( $(compgen -W "bash zsh" -- "${cur}") )
      ;;
    review)
      COMPREPLY=( $(compgen -W "--source-branch --concurrency --max-rounds --mode --yolo --no-tui --trust-repo --retain-raw-logs --help" -- "${cur}") )
      ;;
    doctor|dry-run)
      COMPREPLY=( $(compgen -W "--source-branch --concurrency --max-rounds --mode --yolo --trust-repo --help" -- "${cur}") )
      ;;
    *)
      COMPREPLY=( $(compgen -W "${commands}" -- "${cur}") )
      ;;
  esac
}
complete -F _deepreview_completion deepreview
`, nil
	case "zsh":
		return `#compdef deepreview
_deepreview() {
  local -a commands
  commands=(
    'review:run deep review pipeline for one source branch'
    'doctor:run non-mutating preflight checks'
    'dry-run:print planned execution order without mutating state'
    'completion:print shell completion script'
    'help:show help text'
  )
  if (( CURRENT == 2 )); then
    _describe 'command' commands
    return
  fi
  case "${words[2]}" in
    completion)
      _values 'shell' bash zsh
      ;;
    review)
      _values 'flag' --source-branch --concurrency --max-rounds --mode --yolo --no-tui --trust-repo --retain-raw-logs --help
      ;;
    doctor|dry-run)
      _values 'flag' --source-branch --concurrency --max-rounds --mode --yolo --trust-repo --help
      ;;
  esac
}
_deepreview "$@"
`, nil
	default:
		return "", NewDeepReviewError("unsupported shell %q (expected bash or zsh)", shell)
	}
}
func runReviewCommand(args []string) int {
	if len(args) >= 1 && isHelpArg(args[0]) {
		fmt.Fprint(os.Stderr, ReviewHelpText())
		return 0
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	commandSession := newProcessSession()
	runCtx = contextWithProcessSession(runCtx, commandSession)
	restoreCommandContext := setRunCommandContext(runCtx)
	defer restoreCommandContext()

	var interruptCount atomic.Int32
	var cancelOnce sync.Once
	requestCancel := func() {
		cancelOnce.Do(func() {
			cancelRun()
			commandSession.terminateProcesses()
			terminateActiveCommands()
		})
	}
	interrupts := make(chan os.Signal, 2)
	interruptWatcherDone := make(chan struct{})
	signal.Notify(interrupts, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupts)
	defer close(interruptWatcherDone)
	go func() {
		for {
			select {
			case sig := <-interrupts:
				count := interruptCount.Add(1)
				if count == 1 {
					_, _ = fmt.Fprintf(os.Stderr, "deepreview: received %s, canceling run and cleaning up...\n", sig.String())
					requestCancel()
					continue
				}
				_, _ = fmt.Fprintln(os.Stderr, "deepreview: cancellation already requested; waiting for cleanup...")
				requestCancel()
			case <-interruptWatcherDone:
				return
			}
		}
	}()

	parsed, err := ParseReviewArgs(args, time.Now())
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if isInterruptError(err) || interruptCount.Load() > 0 {
			printFailureArtifactSummaryWithOutcome(os.Stderr, nil, ReviewConfig{}, outcomeCanceled)
			fmt.Fprintln(os.Stderr, "deepreview: run canceled by user; cleanup completed")
			return 130
		}
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	if !parsed.Config.TrustRepo {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", repositoryTrustRequiredMessage)
		return 1
	}
	if err := validateLocalBranchReadyForRemoteReview(parsed.Config.GitBin, parsed.Config.Repo, parsed.Config.SourceBranch); err != nil {
		if isInterruptError(err) || interruptCount.Load() > 0 {
			reportCanceledRun(nil, parsed.Config, filepath.Join(parsed.Config.WorkspaceRoot, "runs", parsed.Config.RunID), parsed.Config.GitBin)
			return 130
		}
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}

	stdoutFD := int(os.Stdout.Fd())
	stdinFD := int(os.Stdin.Fd())
	stdinIsTerminal := term.IsTerminal(stdinFD)
	stdoutIsTerminal := term.IsTerminal(stdoutFD)
	termWidth, termHeight, sizeErr := term.GetSize(stdoutFD)
	enableTUI := shouldEnableTUI(
		parsed.NoTUI,
		stdinIsTerminal,
		stdoutIsTerminal,
		os.Getenv("TERM"),
		termWidth,
		termHeight,
		sizeErr,
	)

	reporter := ProgressReporter(NewTextProgressReporter(os.Stderr))
	var state *SharedProgressState
	if enableTUI {
		state = NewSharedProgressState()
		reporter = NewTUIProgressReporter(state)
	}

	orchestrator, err := NewOrchestrator(parsed.Config, reporter)
	if err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	orchestrator.commandCtx = runCtx
	if parsed.Config.RetainRawLogs {
		_, _ = fmt.Fprintln(os.Stderr, retainRawLogsNotice)
	}

	if enableTUI {
		err = RunTUIWithWorker(state, termWidth, termHeight, requestCancel, func() error { return orchestrator.Run() })
	} else {
		err = orchestrator.Run()
	}
	if err != nil {
		if isInterruptError(err) || interruptCount.Load() > 0 {
			reportCanceledRun(orchestrator, parsed.Config, orchestrator.RunRoot(), parsed.Config.GitBin)
			return 130
		}
		if isIncompleteRunError(err) {
			fmt.Fprintf(os.Stderr, "deepreview: run ended incomplete: %s\n", err.Error())
			if diag := orchestrator.SummaryDiagnostic(); diag != nil {
				fmt.Fprintf(os.Stderr, "deepreview: run summary diagnostic: %s\n", diag.Error())
			}
			if enableTUI {
				clearTerminalForCompletionSummary(os.Stdout)
			}
			printCompletionSummary(orchestrator, parsed.Config)
			return exitCodeIncomplete
		}
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		printFailureArtifactSummary(os.Stderr, orchestrator, parsed.Config)
		return 1
	}
	if interruptCount.Load() > 0 {
		reportCanceledRun(orchestrator, parsed.Config, orchestrator.RunRoot(), parsed.Config.GitBin)
		return 130
	}
	if enableTUI {
		clearTerminalForCompletionSummary(os.Stdout)
	}
	if diag := orchestrator.SummaryDiagnostic(); diag != nil {
		fmt.Fprintf(os.Stderr, "deepreview: run summary diagnostic: %s\n", diag.Error())
	}
	printCompletionSummary(orchestrator, parsed.Config)
	return 0
}
func shouldEnableTUI(noTUI, stdinIsTerminal, stdoutIsTerminal bool, termName string, width, height int, sizeErr error) bool {
	if noTUI || !stdinIsTerminal || !stdoutIsTerminal {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(termName), "dumb") {
		return false
	}
	if sizeErr != nil {
		return false
	}
	return width > 0 && height > 0
}
func clearTerminalForCompletionSummary(out io.Writer) {
	if out == nil {
		return
	}
	// Clear full screen and move cursor to the top-left before summary output.
	_, _ = io.WriteString(out, "\x1b[2J\x1b[H")
}
func isInterruptError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	var commandErr *CommandExecutionError
	if errors.As(err, &commandErr) && commandErr.Canceled {
		return true
	}
	return false
}

const retainRawLogsNotice = "deepreview: retaining raw Codex logs for this run. These files can contain source, credentials, and prompts. Delete this run's directory under runs/ when you no longer need them."

func isLocalDirectory(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	st, err := os.Stat(trimmed)
	return err == nil && st.IsDir()
}

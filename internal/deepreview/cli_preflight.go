package deepreview

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

type doctorCheck struct {
	Name   string
	Passed bool
	Detail string
}

func runDoctorCommand(args []string) int {
	if len(args) >= 1 && isHelpArg(args[0]) {
		fmt.Fprint(os.Stdout, DoctorHelpText())
		return 0
	}

	parsed, err := parseDoctorArgs(args, time.Now())
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	orchestrator, err := NewOrchestrator(parsed.Config, &NullProgressReporter{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}

	checks := buildDoctorChecks(orchestrator)
	fmt.Fprintf(os.Stdout, "deepreview doctor\n")
	fmt.Fprintf(os.Stdout, "repo: %s\n", orchestrator.repoIdentity.Slug())
	fmt.Fprintf(os.Stdout, "source branch: %s\n", parsed.Config.SourceBranch)
	fmt.Fprintf(os.Stdout, "mode: %s\n", parsed.Config.Mode)
	fmt.Fprintf(os.Stdout, "workspace root: %s\n\n", orchestrator.workspaceRoot)

	passedAll := true
	for _, check := range checks {
		state := "ok"
		if !check.Passed {
			state = "fail"
			passedAll = false
		}
		fmt.Fprintf(os.Stdout, "[%s] %s", state, check.Name)
		if strings.TrimSpace(check.Detail) != "" {
			fmt.Fprintf(os.Stdout, " - %s", check.Detail)
		}
		fmt.Fprintln(os.Stdout)
	}
	if passedAll {
		fmt.Fprintln(os.Stdout, "\ndoctor result: PASS")
		return 0
	}
	fmt.Fprintln(os.Stdout, "\ndoctor result: FAIL")
	return 1
}
func buildDoctorChecks(o *Orchestrator) []doctorCheck {
	cfg := o.config
	checks := make([]doctorCheck, 0, 12)
	checks = append(checks, doctorCheck{
		Name:   "repository execution trust",
		Passed: true,
		Detail: repositoryTrustDoctorDetail(cfg.TrustRepo),
	})

	for _, tool := range requiredHostTools(cfg) {
		path, err := exec.LookPath(tool)
		if err != nil {
			checks = append(checks, doctorCheck{
				Name:   fmt.Sprintf("tool available: %s", tool),
				Passed: false,
				Detail: "not found on PATH",
			})
			continue
		}
		checks = append(checks, doctorCheck{
			Name:   fmt.Sprintf("tool available: %s", tool),
			Passed: true,
			Detail: path,
		})
	}

	launcher, launcherErr := o.codexRunner.resolveLauncher()
	if launcherErr != nil {
		checks = append(checks, doctorCheck{
			Name:   "codex launcher",
			Passed: false,
			Detail: launcherErr.Error(),
		})
	} else {
		launcherHelp, err := RunCommand(launcher.withArgs("exec", "--help"), "", "", false, 20*time.Second)
		if err != nil {
			checks = append(checks, doctorCheck{
				Name:   "codex launcher",
				Passed: false,
				Detail: err.Error(),
			})
		} else if launcherHelp.ReturnCode != 0 {
			checks = append(checks, doctorCheck{
				Name:   "codex launcher",
				Passed: false,
				Detail: firstOutputLine(launcherHelp.Stdout, launcherHelp.Stderr),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "codex launcher",
				Passed: true,
				Detail: fmt.Sprintf("%s exec available", launcher.Display),
			})
		}
	}

	if err := o.checkPromptTemplates(); err != nil {
		checks = append(checks, doctorCheck{
			Name:   "prompt templates and execute queue",
			Passed: false,
			Detail: err.Error(),
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:   "prompt templates and execute queue",
			Passed: true,
			Detail: "ready",
		})
	}

	if launcherErr != nil {
		checks = append(checks, doctorCheck{
			Name:   "codex auth status",
			Passed: false,
			Detail: launcherErr.Error(),
		})
	} else if launcher.Display == "multicodex" {
		multicodexStatus, multicodexErr := RunCommand(launcher.withArgs("status"), "", "", false, 20*time.Second)
		if multicodexErr != nil {
			checks = append(checks, doctorCheck{
				Name:   "multicodex status",
				Passed: false,
				Detail: multicodexErr.Error(),
			})
		} else if multicodexStatus.ReturnCode != 0 {
			checks = append(checks, doctorCheck{
				Name:   "multicodex status",
				Passed: false,
				Detail: firstOutputLine(multicodexStatus.Stdout, multicodexStatus.Stderr),
			})
		} else if !strings.Contains(strings.ToLower(multicodexStatus.Stdout), "logged-in") {
			checks = append(checks, doctorCheck{
				Name:   "multicodex status",
				Passed: false,
				Detail: "no logged-in multicodex profiles detected",
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "multicodex status",
				Passed: true,
				Detail: "at least one logged-in profile available",
			})
		}
	} else {
		codexStatus, codexErr := RunCommand(launcher.withArgs("login", "status"), "", "", false, 20*time.Second)
		if codexErr != nil {
			checks = append(checks, doctorCheck{
				Name:   "codex login status",
				Passed: false,
				Detail: codexErr.Error(),
			})
		} else if codexStatus.ReturnCode != 0 {
			checks = append(checks, doctorCheck{
				Name:   "codex login status",
				Passed: false,
				Detail: firstOutputLine(codexStatus.Stdout, codexStatus.Stderr),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "codex login status",
				Passed: true,
				Detail: "authenticated",
			})
		}
	}

	if cfg.Mode == ModePR {
		ghStatus, ghErr := RunCommand([]string{cfg.GhBin, "auth", "status"}, "", "", false, 20*time.Second)
		if ghErr != nil {
			checks = append(checks, doctorCheck{
				Name:   "gh auth status",
				Passed: false,
				Detail: ghErr.Error(),
			})
		} else if ghStatus.ReturnCode != 0 {
			checks = append(checks, doctorCheck{
				Name:   "gh auth status",
				Passed: false,
				Detail: firstOutputLine(ghStatus.Stdout, ghStatus.Stderr),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "gh auth status",
				Passed: true,
				Detail: "authenticated",
			})
		}
	}

	sourceRef := "refs/heads/" + cfg.SourceBranch
	prefetchedRemoteRef := ""
	prefetchedRemoteSHA := ""
	lsRemote, lsRemoteErr := inspectRemote(cfg.GitBin, o.repoIdentity.CloneSource, sourceRef, 30*time.Second)
	if lsRemoteErr != nil {
		checks = append(checks, doctorCheck{
			Name:   "remote source branch reachable",
			Passed: false,
			Detail: lsRemoteErr.Error(),
		})
	} else if lsRemote.ReturnCode != 0 {
		checks = append(checks, doctorCheck{
			Name:   "remote source branch reachable",
			Passed: false,
			Detail: firstOutputLine(lsRemote.Stdout, lsRemote.Stderr),
		})
	} else {
		if fields := strings.Fields(lsRemote.Stdout); len(fields) > 0 && strings.TrimSpace(fields[0]) != "" {
			prefetchedRemoteRef = "origin/" + cfg.SourceBranch
			prefetchedRemoteSHA = fields[0]
		}
		checks = append(checks, doctorCheck{
			Name:   "remote source branch reachable",
			Passed: true,
			Detail: fmt.Sprintf("%s (%s)", cfg.SourceBranch, o.repoIdentity.CloneSource),
		})
	}
	if err := validateLocalBranchReadyForRemoteReviewWithRemoteSHA(
		cfg.GitBin,
		cfg.Repo,
		cfg.SourceBranch,
		prefetchedRemoteRef,
		prefetchedRemoteSHA,
	); err != nil {
		checks = append(checks, doctorCheck{
			Name:   "local source branch ready for review",
			Passed: false,
			Detail: err.Error(),
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:   "local source branch ready for review",
			Passed: true,
			Detail: "ready",
		})
	}

	if identity, err := ResolveCommitIdentity(cfg.GitBin, cfg.Repo); err != nil {
		checks = append(checks, doctorCheck{
			Name:   "git commit identity",
			Passed: false,
			Detail: err.Error(),
		})
	} else if err := validatePublicCommitIdentity(identity); err != nil {
		checks = append(checks, doctorCheck{
			Name:   "git commit identity",
			Passed: false,
			Detail: err.Error(),
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:   "git commit identity",
			Passed: true,
			Detail: "approved for public delivery",
		})
	}

	if active, stale, record, err := inspectRunLock(o.runLockFilePath()); err != nil {
		checks = append(checks, doctorCheck{
			Name:   "repo+branch run lock",
			Passed: false,
			Detail: err.Error(),
		})
	} else if active {
		detail := "active run lock present"
		if record.PID > 0 && strings.TrimSpace(record.RunID) != "" {
			detail = fmt.Sprintf("active run lock held by pid %d (run_id=%s)", record.PID, record.RunID)
		} else if record.PID > 0 {
			detail = fmt.Sprintf("active run lock held by pid %d", record.PID)
		}
		checks = append(checks, doctorCheck{
			Name:   "repo+branch run lock",
			Passed: false,
			Detail: detail,
		})
	} else if stale {
		checks = append(checks, doctorCheck{
			Name:   "repo+branch run lock",
			Passed: true,
			Detail: "stale lock detected; next run will reclaim",
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:   "repo+branch run lock",
			Passed: true,
			Detail: "no active run",
		})
	}

	return checks
}
func firstOutputLine(stdout, stderr string) string {
	line := firstNonEmptyLine(stderr)
	if line == "" {
		line = firstNonEmptyLine(stdout)
	}
	if line == "" {
		return "no output"
	}
	return trimForDisplay(line, 220)
}
func runDryRunCommand(args []string) int {
	if len(args) >= 1 && isHelpArg(args[0]) {
		fmt.Fprint(os.Stdout, DryRunHelpText())
		return 0
	}

	parsed, err := parseDryRunArgs(args, time.Now())
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	orchestrator, err := NewOrchestrator(parsed.Config, &NullProgressReporter{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	if err := validateLocalBranchReadyForRemoteReview(parsed.Config.GitBin, parsed.Config.Repo, parsed.Config.SourceBranch); err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	if err := orchestrator.checkPromptTemplates(); err != nil {
		fmt.Fprintf(os.Stderr, "deepreview error: %s\n", err.Error())
		return 1
	}
	printDryRunPlan(os.Stdout, orchestrator)
	return 0
}
func printDryRunPlan(out io.Writer, o *Orchestrator) {
	cfg := o.config
	launcherLabel := "unavailable"
	if launcher, err := o.codexRunner.resolveLauncher(); err == nil {
		launcherLabel = launcher.Display
	} else {
		launcherLabel = fmt.Sprintf("unavailable (%s)", err.Error())
	}
	policy := o.promptWatchdogPolicy()
	inactivityLabel := "disabled"
	if policy.inactivity > 0 {
		inactivityLabel = policy.inactivity.String()
	}

	fmt.Fprintln(out, "deepreview dry-run")
	fmt.Fprintf(out, "repo: %s\n", o.repoIdentity.Slug())
	fmt.Fprintf(out, "source branch: %s\n", cfg.SourceBranch)
	fmt.Fprintf(out, "mode: %s\n", cfg.Mode)
	fmt.Fprintf(out, "codex launcher: %s\n", launcherLabel)
	fmt.Fprintf(out, "inactivity timeout: %s\n", inactivityLabel)
	fmt.Fprintf(out, "max restarts: %d\n", policy.maxRestarts)
	fmt.Fprintf(out, "repository execution trust: %s\n", repositoryTrustStatus(cfg.TrustRepo))
	fmt.Fprintln(out, "dry-run does not execute repository instructions, tests, hooks, filters, or policy scripts.")
	fmt.Fprintf(out, "concurrency: %d\n", cfg.Concurrency)
	fmt.Fprintf(out, "max rounds: %d\n", cfg.MaxRounds)
	fmt.Fprintf(out, "workspace root: %s\n", o.workspaceRoot)
	fmt.Fprintf(out, "managed repo path: %s\n\n", o.managedRepoPath)

	fmt.Fprintln(out, "planned order:")
	fmt.Fprintln(out, "1. preflight checks")
	fmt.Fprintln(out, "2. acquire per-repo+branch run lock")
	fmt.Fprintln(out, "3. prepare stage")
	fmt.Fprintln(out, "   - sync branch-scoped managed repository copy")
	fmt.Fprintln(out, "   - resolve default branch and source branch head")
	fmt.Fprintln(out, "   - create candidate branch from source head")
	if cfg.Mode == ModeYolo {
		fmt.Fprintln(out, "   - if source branch is default branch, run yolo push preflight")
	}
	fmt.Fprintf(out, "4. round loop, up to %d round(s)\n", cfg.MaxRounds)
	fmt.Fprintln(out, "   - independent review stage, run parallel reviewers and collect review markdown reports")
	fmt.Fprintln(out, "   - execute stage, run queue steps in order:")

	if queue, err := o.readExecuteQueue(); err == nil {
		for idx, templateName := range queue {
			fmt.Fprintf(out, "     %d. %s\n", idx+1, executePromptLabel(templateName))
		}
	} else {
		fmt.Fprintln(out, "     1. triage and plan")
		fmt.Fprintln(out, "     2. implement, verify, finalize")
	}

	fmt.Fprintln(out, "   - if round status is `continue`, run another review round")
	fmt.Fprintln(out, "   - if execute changed the repository, run another review round")
	fmt.Fprintln(out, "   - if round status is `stop` and execute made no repository changes, stop the round loop")
	fmt.Fprintln(out, "5. delivery stage")
	if cfg.Mode == ModePR {
		fmt.Fprintln(out, "   - validate every outgoing commit and delivery file")
		fmt.Fprintln(out, "   - run one fresh Codex delivery stage")
		fmt.Fprintln(out, "   - confirm merge-readiness without mutating tracked repository content or history")
		fmt.Fprintln(out, "   - push the reviewed candidate branch to the deepreview PR branch, open the PR, and wait briefly for mergeability to settle")
	} else {
		fmt.Fprintln(out, "   - validate delivery files")
		fmt.Fprintln(out, "   - run one fresh Codex delivery stage and push the source branch after final verification")
	}
	fmt.Fprintln(out, "6. write final summary and print completion output")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "dry-run only: no prompts were executed, no commits were pushed, and no pull request was created.")
}

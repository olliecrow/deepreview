# deepreview

deepreview is a local CLI for deep branch reviews.
It runs parallel Codex reviews, validates and executes material fixes, and reviews every changed round before one final delivery.

<img width="1209" height="594" alt="image" src="https://github.com/user-attachments/assets/0fc6b1f5-28e2-4d4e-b061-cc24202e6515" />

## Current status

This is a public, actively maintained project intended for real repository review loops.

## What this project is trying to achieve

Give you a reliable review loop that finds issues, applies fixes safely, and delivers one final result to GitHub.

## What you experience as a user

1. You run deepreview for a repository and source branch.
2. It launches several independent review workers in parallel.
3. Each independent review worker must complete and write its review markdown report; deepreview monitors all Codex workers for activity and restarts stalled workers with bounded retries to avoid pipeline stalls.
4. The execute stage runs two prompts in one Codex thread: first triage/plan, which investigates proposed changes one by one and accepts only high-confidence material work, then implement/verify/finalize/commit.
5. Canonical round artifacts and logs are kept under `~/deepreview/runs/<run-id>/`; Codex stages prompt outputs inside the active worktree first, and deepreview copies the canonical artifacts back into the run directory.
6. Each completed run also writes a canonical run-health summary under `~/deepreview/runs/<run-id>/run-health.{md,json}` (and includes `## run health` in `final-summary.md`) so operators can inspect artifact coverage, inactivity restarts, and stderr noise without replaying raw logs.
7. If execute says `continue`, or if execute changed the repository, deepreview runs another review round.
8. If execute says `stop` and made no repository changes, the review loop ends without a redundant confirmation round.
9. In `pr` mode (default), it runs one fresh Codex delivery stage to confirm merge-ready local state without mutating tracked repository content or history. deepreview then validates every outgoing commit and either opens one pull request back into your source branch or fails before publication.
10. If completed execute rounds made validated repository changes but the run did not finish cleanly, that PR is still opened as a draft marked `[INCOMPLETE]`. That result exits 2. It is not a successful run.
11. The final PR title/body are deepreview-generated, human-readable summaries with clear change motivation, round outcomes, and verification highlights, while excluding raw worker/artifact dumps for privacy and size safety.
12. In yolo mode, it pushes directly to your source branch.
13. At completion, TUI mode exits automatically, clears terminal output, and prints a plain-text completion summary with final status and artifact paths.
14. In PR mode, deepreview performs bounded post-create mergeability validation after PR creation; it does not currently run a remote fix/retry/edit loop after the PR is opened.

## Requirements

- supported host operating systems: macOS and Linux
- Go 1.27.5 for development builds
- `git`
- `codex`
- `gh` for default pull request mode
- authenticated local sessions for required tools
- default pull request mode requires a GitHub-backed repo identity; local filesystem origin remotes are rejected in `pr` mode

Optional launcher:

- `multicodex`
  - when available on `PATH`, deepreview always uses `multicodex exec` for Codex prompt runs
  - when a multicodex-backed prompt creates a resumable Codex thread, deepreview records the selected multicodex profile and reuses that profile for later `resume` calls in the same logical context
  - fresh prompt families still start with normal multicodex lowest-usage selection
  - when unavailable, deepreview falls back to `codex exec`
  - set `DEEPREVIEW_REQUIRE_MULTICODEX=1` to fail fast instead of falling back
  - `DEEPREVIEW_CODEX_BIN` only changes the codex fallback path; it does not override a working `multicodex`

## Safety and isolation

- `review` runs repository instructions, tests, hooks, filters, and policy scripts with your user privileges. Pass `--trust-repo` only for a repository you trust. deepreview is not a sandbox.
- `doctor` and `dry-run` show whether that consent is set and do not execute those scripts.
- Managed clone, fetch, and worktree preparation disable inherited Git hooks and LFS filters for those commands. Verification hooks still run during execute.
- Review and execute work happen under `~/deepreview`, not in your local checkout.
- Run-scoped logs, canonical artifacts, temp directories, and caches live under `~/deepreview/runs/<run-id>/`.
- Codex workers stage prompt-written artifacts under reserved worktree-local `.deepreview/` paths, which deepreview excludes from delivery and copies back into the run directory for canonical storage.
- Codex prompt runs use your normal local Codex configuration by default; deepreview does not force a separate profile/model/runtime layer beyond pinning resumed multicodex-backed threads to the profile that created them.
- Managed repository state is isolated per repo and source branch, so different branches of the same repo can run concurrently without sharing a checkout.
- deepreview blocks concurrent runs only when both the repo and source branch match.
- `pr` mode (default) reviews and publishes the candidate branch itself, then opens a pull request.
- Default pull request mode requires a GitHub-backed repo identity.
- Your current branch and working directory stay untouched in `pr` mode.
- yolo mode is available, and it is off by default.
- Internal `.deepreview/*` artifacts are blocked from delivery commits and pull requests.
- Public delivery surfaces are privacy-guarded (PR title/body and delivery summaries are redacted/guarded before final delivery is accepted).
- Every outgoing commit is checked before publication, including sensitive content or operational artifacts added and removed in later commits.
- Candidate history is forward-only. deepreview does not rebase, reset, squash, amend, rebuild, or force-push it; an unsafe outgoing commit blocks delivery.
- Local terminal output is intentionally unredacted so operators can see literal paths and command errors while running deepreview.
- You can cancel at any time with `Ctrl+C`; deepreview prints an interrupt failure summary, cleans up locks/worktrees, and then exits.

## Exit status

- `0` means the run completed, or it found no deliverable repository changes.
- `2` means the run ended incomplete. A draft pull request may already exist. Read the blocker before you merge or rerun. Exit 2 is not success.
- `1` means the run failed.
- `130` means you canceled the run.

## Known limitations

- Windows is unsupported.
- Requires local `git` and `codex`; default pull request mode also requires `gh`.
- Local filesystem origin remotes are not supported in `pr` mode.
- Review quality depends on Codex outputs and repository test coverage.
- Deep runs can take significant time on large repositories or high `--max-rounds`.
- Execute prompt 1 receives review file paths plus a compact manifest, so Codex can inspect candidate items in detail and confirm them individually without forcing large review-summary blocks into the prompt.

## Quick start

1. Make sure tools are installed and authenticated.

- `git`
- `codex`
- `gh`, required for default pull request mode

2. Build deepreview.

```bash
go build -trimpath -o ./bin/deepreview ./cmd/deepreview
```

3. Run deepreview from inside a GitHub repo checkout. `review` requires `--trust-repo`.

```bash
./bin/deepreview review --trust-repo
```

4. Optional quick checks before a full run.

```bash
./bin/deepreview doctor
./bin/deepreview dry-run
```

Show command help.

```bash
./bin/deepreview --help
./bin/deepreview review --help
```

5. Optional explicit target repo and source branch.

```bash
./bin/deepreview review <repo> --source-branch <branch> --trust-repo
./bin/deepreview doctor <repo> --source-branch <branch>
./bin/deepreview dry-run <repo> --source-branch <branch>
```

If you want to require `multicodex` on a machine where it is expected to exist:

```bash
DEEPREVIEW_REQUIRE_MULTICODEX=1 ./bin/deepreview doctor
DEEPREVIEW_REQUIRE_MULTICODEX=1 ./bin/deepreview review --trust-repo
```

## Useful options

```bash
./bin/deepreview review <repo> --source-branch <branch> --trust-repo --concurrency 4 --max-rounds 5
./bin/deepreview review <repo> --source-branch <branch> --trust-repo --mode yolo
./bin/deepreview review <repo> --source-branch <branch> --trust-repo --no-tui
./bin/deepreview doctor <repo> --source-branch <branch> --mode pr
./bin/deepreview dry-run <repo> --source-branch <branch> --mode yolo
```

Install shell tab completion.

```bash
# bash
./bin/deepreview completion bash > ~/.local/share/bash-completion/completions/deepreview

# zsh
mkdir -p ~/.zsh/completions
./bin/deepreview completion zsh > ~/.zsh/completions/_deepreview
```

## Short example output

Doctor:

```text
deepreview doctor
repo: owner/repo
source branch: feature/login
mode: pr

[ok] tool available: git
[ok] codex launcher
[ok] gh auth status
[ok] remote source branch reachable
[ok] local source branch ready for review
[ok] git commit identity - approved for public delivery
[ok] repo+branch run lock - no active run

doctor result: PASS
```

Dry run:

```text
deepreview dry-run
repo: owner/repo
source branch: feature/login
mode: pr
codex launcher: multicodex
inactivity timeout: 5m0s
max restarts: 1

planned order:
1. preflight checks
2. acquire per-repo+branch run lock
3. prepare stage
4. round loop
5. delivery stage
6. final summary
```

## Optional shell shortcut

If you run deepreview often, add a short alias:

```bash
alias dr="/path/to/deepreview/bin/deepreview"
```

Then run:

```bash
dr review --trust-repo
```

If a launcher changes directories before it starts deepreview, set `DEEPREVIEW_CALLER_CWD` to the directory you started from. deepreview uses that checkout for repo and branch inference. An invalid non-empty value fails fast. deepreview does not read `OLDPWD`.

```bash
deepreview() {
  local caller_cwd="$PWD"
  DEEPREVIEW_CALLER_CWD="$caller_cwd" /path/to/deepreview review "$@"
}
```

An installed binary uses the embedded prompt pack. Set `DEEPREVIEW_PROMPTS_ROOT` to a prompt directory when you want to replace that pack without rebuilding.

Build the binary from a checkout of this repository:

```bash
go build -trimpath -o /path/to/deepreview ./cmd/deepreview
```

Rebuild after prompt or code changes. The embedded pack is fixed at build time.

If you also keep `multicodex` under active development, expose it as a real command on `PATH` rather than relying on a stale copied binary. deepreview only resolves launcher names (`multicodex` first, then `codex`) and does not hardcode repo-specific launcher paths.

## Command summary

- `deepreview review [<repo>] [--source-branch <branch>] --trust-repo`
- `deepreview doctor [<repo>] [--source-branch <branch>]`
- `deepreview dry-run [<repo>] [--source-branch <branch>]`
- `deepreview completion [bash|zsh]`
- `deepreview --help`
- `deepreview review --help`
- `deepreview doctor --help`
- `deepreview dry-run --help`
- `deepreview completion --help`

Common options.

- `--trust-repo` (required for `review`)
- `--concurrency <n>` from 1 to 64, default 4
- `--max-rounds <n>` from 1 to 100, default 5
- `--mode <pr|yolo>`
- `--yolo`
- `--no-tui` (`review` only: disable full-screen terminal user interface)
- `--retain-raw-logs` (`review` only: retain raw Codex stdout/stderr logs in the run directory)

## Delivery conventions

- Delivery branch prefix: `deepreview/`
- Pull request title prefix: `deepreview:`

## Documentation map

- [AGENTS.md](AGENTS.md): repository operating instructions and agent constraints
- [docs/spec.md](docs/spec.md): behavior contract
- [docs/architecture.md](docs/architecture.md): trust boundary and process flow
- [docs/decisions.md](docs/decisions.md): decision rationale
- [prompts/README.md](prompts/README.md): prompt template pack and execute queue

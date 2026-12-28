# Contributing to FinalHalo

Thank you for your interest in contributing to FinalHalo!

FinalHalo is a **thin, KV-cache-first Go agent harness** for long-running autonomous tasks. Contributions that improve correctness, reliability, observability, or documentation while keeping the harness minimal are very welcome.

## Guiding Principles

- **Keep the harness thin.** Prefer simple, deterministic mechanisms over heavy state machines or unnecessary abstractions.
- **Protect KV-cache stability.** Avoid injecting volatile metadata into prefixes that break prompt caching.
- **No secrets in git.** Never commit API keys, `config.toml`, `FINALHALO_DB_KEY` values, `build/` outputs, or session databases. Use `config.toml.example` for configuration changes.
- **Security first.** FinalHalo executes model-generated `bash` and `python3` commands with the host process permissions. For security bugs, follow [SECURITY.md](.github/SECURITY.md) instead of opening a public issue.

## Development Setup

- **Go**: `1.26.0` or newer (see `go.mod`)
- **Python 3**: optional, used for `scripts/test_audit_compaction.py`

```bash
git clone https://github.com/hadagaga/FinalHalo.git
cd FinalHalo
```

## Verification Before Submitting a PR

Run the standard checks locally:

```bash
go vet ./...
go test -race ./...
./scripts/build.sh
./build/finalhalo --version
```

If you change compaction or audit scripts, also run:

```bash
python3 -B scripts/test_audit_compaction.py
```

## Pull Request Workflow

1. Fork the repository and create a branch from `main`.
2. Make focused, minimal changes and add or update unit tests covering your behavior change.
3. Ensure the CI `check` workflow passes (it runs `go vet ./...`, `go test ./...`, and `./scripts/build.sh`).
4. Open a pull request describing **what** changed, **why**, and how you verified it.
5. Pull requests are merged using **squash merge** to keep `main` history clean.

## Reporting Bugs & Suggesting Features

Use the issue templates under `.github/ISSUE_TEMPLATE/` for bug reports and feature requests. For general questions or design discussions, please use **GitHub Discussions**.

## Code of Conduct

By participating in this project, you agree to abide by the [Code of Conduct](CODE_OF_CONDUCT.md).

# FinalHalo

English · [简体中文](README_zh.md)

> [!WARNING]
> **Security Notice** — The `bash` and `python3` tools execute model-generated commands and code directly with the permissions of the current process. FinalHalo has **no built-in sandbox**. Run it in an isolated Docker container or VM. Mount only the files needed for the task and keep host credentials and the Docker socket out of reach.

FinalHalo is a Go agent runtime for long-running tasks. Use the terminal interface to inspect context and resource usage as a task runs, or use the `run` command to capture a result in a script.

## Quick start

You need Go 1.26.0 or later, Bash for the build script, and access to an OpenAI-compatible API. Run these commands from the repository root inside your isolated environment.

```sh
./scripts/build.sh
./build/finalhalo --version
cp config.toml.example config.toml
```

Set `base_url` and `model` in the `[llm]` section of `config.toml`. Supply your key through `FINALHALO_API_KEY`. Environment variables take precedence over the file. Keep your local configuration private.

```sh
# Interactive session
./build/finalhalo

# Single task
./build/finalhalo run "Summarize the project structure"

# Read a task from stdin and save the JSON result
./build/finalhalo run --json --config config.toml < task.txt > result.json
```

See the [CLI reference (Chinese)](cmd/finalhalo/README.md) for session resumption, flags and exit codes.

## How it works

```mermaid
flowchart TD
  TUI[Interactive TUI] --> A[Agent loop]
  CLI[run command] --> A
  A <-->|Stream| L[OpenAI-compatible API]
  A <-->|Context| C[Compaction]
  A <-->|Sessions and messages| DB[(SQLite)]
  A --> T[File and command tools]
  A --> B[Token and time budget]
  B -->|Leases| S[Async subagents]
  S -->|Results| A
  A --> J[JSONL audit log]
```

- **Context management** keeps recent messages available and folds older tool output as the context window fills. The default `capacity` mode delays folding to preserve a stable prompt prefix. Choose `standard` for routine folding.
- **Resource budgets** limit the root task by tokens and elapsed time. Async subagents receive leases from that budget and can pause for renewal. The [example configuration](config.toml.example) allows 10 million tokens and 30 minutes. Adjust `root_tokens` and `root_seconds` under `[exploration]` to fit your cost and time limits.
- **Session history** persists in SQLite. Treat the database and JSONL audit logs as sensitive because they can contain task inputs and tool output.

Configuration lookup starts with `-config`, then checks `FINALHALO_CONFIG`, `./config.toml` and `~/.finalhalo/config.toml` in order.

## Development

```sh
go vet ./...
go test ./...
./scripts/build.sh linux
```

The Linux build targets amd64. The build script uses the exact Git tag or `dev` and includes the short commit hash when available. Set `VERSION` to override the version label.

## License

[MIT](LICENSE)

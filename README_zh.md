# FinalHalo

[English](README.md) · 简体中文

> [!WARNING]
> **安全声明与免责声明**
>
> FinalHalo 采用极简的薄 Harness 设计，不提供内置沙箱、命令审批或执行权限隔离。`bash` 和 `python3` 直接以当前进程权限执行模型生成的命令和代码。
>
> **严禁使用本项目进行任何未经授权的渗透测试、网络攻击或其他违法违规活动。** 测试前必须取得明确授权，严格遵守授权范围及适用法律法规。
>
> 使用者应自行承担使用本项目产生的风险。在适用法律允许的最大范围内，项目作者及贡献者不对因使用、误用或滥用本项目造成的任何损失或法律后果承担责任。
>
> 强烈建议仅在隔离的 Docker 容器或虚拟机中运行。仅挂载任务所需文件，避免暴露宿主机凭据和 Docker 套接字。

FinalHalo 是一个面向长程复杂任务的 Go Agent 运行时与终端交互工具（TUI）。项目采用**薄 Harness** 设计思路，在保持高 KV Cache 命中率的同时，提供上下文可见性管理、动态资源预算与异步子代理租约调度，以及完整的会话持久化与审计能力。

## 核心特性

- **KV Cache 友好的上下文管理**：采用容量感知的 MicroCompact（`micro_mode = "capacity"`）与 AutoCompact 归档机制，稳定前缀以维持高缓存命中率，并在窗口紧张时平滑回收历史上下文，同时保留按需回溯能力。
- **动态资源预算与子代理租约**：根 Agent 受总 Token 与墙钟时间预算约束；异步子代理通过租约（Token / 时间配额）受控运行，支持并发槽位隔离、暂停等待（`budget_wait`）、续约恢复与统一结算。
- **双模式入口**：
  - **交互式 TUI**：基于 Bubble Tea v2，提供流式输出、实时预算与上下文占用展示、思考强度切换及完整上下文审计视图。
  - **非交互式 `run` 模式**：支持单任务执行、会话续跑、标准 JSON 输出与明确退出码，便于自动化与批量评测（详见 [cmd/finalhalo/README.md](cmd/finalhalo/README.md)）。
- **持久化与审计**：基于纯 Go SQLite（`modernc.org/sqlite`）持久化会话与消息历史，并输出结构化 JSONL 审计日志。

## 环境要求

- Go `1.26+`
- OpenAI 兼容的 LLM API 端点与密钥

## 快速开始

### 1. 准备配置

复制配置模板并根据实际情况填写模型端点与密钥：

```sh
cp config.toml.example config.toml
```

配置文件查找顺序：`-config` 参数 → `$FINALHALO_CONFIG` → `./config.toml` → `~/.finalhalo/config.toml`。
优先级：`FINALHALO_*` 环境变量 > `config.toml` > 内置默认值。

### 2. 构建

```sh
go build -o finalhalo ./cmd/finalhalo
```

或使用构建脚本注入版本及提交信息。选择此方式时，后续命令使用 ./build/finalhalo。

```sh
./scripts/build.sh
./build/finalhalo --version
```

### 3. 运行

启动交互式 TUI：

```sh
./finalhalo
```

使用非交互模式执行单个任务：

```sh
./finalhalo run "列出当前目录中的文件"
./finalhalo run --json --config config.toml < task.txt > result.json
```

更多非交互模式参数、环境变量及退出码说明，请参阅 [cmd/finalhalo/README.md](cmd/finalhalo/README.md)。

## 核心配置项

完整注释请参考 [config.toml.example](config.toml.example)：

| 配置段 | 说明 | 关键参数 / 环境变量 |
| --- | --- | --- |
| `[llm]` | OpenAI 兼容模型连接 | `base_url` (`FINALHALO_BASE_URL`), `api_key` (`FINALHALO_API_KEY`), `model` (`FINALHALO_MODEL`), `timeout` |
| `[context]` | 上下文窗口与压缩策略 | `micro_mode` (仅支持 `capacity`), `context_window`, `max_output_tokens`, `keep_recent` |
| `[paths]` | 数据与资源目录 | `data_dir` (`FINALHALO_DATA_DIR`), `db_file` (`FINALHALO_DB`), `memory_dir`, `tool_dir`, `skills_dir` |
| `[tools]` | 内置工具执行限制 | `max_tool_output`, `exec_timeout`, `max_read_lines` |
| `[subagent]` | 异步子代理并发控制 | `max_concurrent` (`FINALHALO_MAX_SUBAGENTS`) |
| `[exploration]` | 根预算与子代理租约 | `root_tokens`, `root_seconds`, `parent_token_reserve`, `max_lease_seconds`, `default_lease_tokens`, `default_lease_seconds` |
| `[log]` | 结构化审计日志 | `level`, `format`, `file` (`FINALHALO_LOG_FILE`) |

## 核心架构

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

## 项目结构

```text
.
├── cmd/finalhalo/        # 主程序入口（TUI 与 run 非交互子命令）
├── internal/
│   ├── agent/            # Agent 主循环与异步子代理调度
│   ├── budget/           # 动态 Token/时间预算与租约管理
│   ├── compaction/       # MicroCompact / AutoCompact 上下文可见性管理
│   ├── config/           # TOML 与环境变量配置加载
│   ├── llm/              # OpenAI 兼容流式客户端与用量统计
│   ├── logging/          # 控制台与 JSONL 审计日志
│   ├── prompt/           # 系统提示词与模板组装
│   ├── store/            # SQLite 会话与消息存储
│   └── tools/            # 内置工具集（文件、命令执行、子代理管理等）
├── tui/                  # Bubble Tea v2 终端交互界面与审计弹窗
├── scripts/              # 构建脚本
└── config.toml.example   # 配置文件模板
```

## 测试

```sh
go test ./...
```

## 许可证

[MIT](LICENSE)

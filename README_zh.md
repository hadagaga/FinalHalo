<div align="center">
  <img src="assets/banner.jpg" alt="FinalHalo Banner" width="100%" />
  <h1>FinalHalo</h1>
  <p><strong>面向长程自主任务的薄 Harness Go Agent 运行时 —— KV Cache 优先，确定性预算与租约调度。</strong></p>
  <p><a href="README.md">English</a> · 简体中文</p>
  <p>
    <a href="https://github.com/hadagaga/FinalHalo/actions/workflows/ci.yml"><img src="https://github.com/hadagaga/FinalHalo/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
    <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white" alt="Go Version" /></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-22C55E.svg" alt="License: MIT" /></a>
    <a href="scripts/build.sh"><img src="https://img.shields.io/badge/Build-Zero%20CGO-6366F1.svg" alt="Zero CGO" /></a>
  </p>
</div>

> [!WARNING]
> **安全声明** — FinalHalo 采用极简薄 Harness 设计，**不提供内置沙箱、命令审批或权限隔离**。`bash` 与 `python3` 会直接以当前进程权限执行模型生成的命令和代码。强烈建议仅在隔离的 Docker 容器或虚拟机中运行，仅挂载任务所需文件，避免暴露宿主机凭据与 Docker 套接字。

<details>
<summary>完整法律与授权免责声明</summary>
<p><strong>FinalHalo 面向通用软件工程、数据处理及已获授权的自动化工作流。</strong> 请仅在您拥有或已获得明确授权的系统、代码仓库与环境中运行，并严格遵守适用法律法规。使用者应自行承担使用本项目产生的风险；在适用法律允许的最大范围内，项目作者及贡献者不对因使用、误用或滥用本项目造成的任何损失或法律后果承担责任。</p>
</details>

---

## 为什么选择 FinalHalo？

许多重型 Agent 框架在长程复杂任务中会遇到两个痛点：频繁改写历史打碎 KV Cache 导致账单暴涨，以及缺乏确定性的资源边界。FinalHalo 反其道而行之：

| 核心理念 | FinalHalo 的实现方式 |
| --- | --- |
| **薄 Harness（Thin Harness）** | 单二进制零 CGO（纯 Go SQLite），极简系统提示词，不把模型绑死在僵硬的编排状态机里，让模型直接驱动工具完成探索。 |
| **KV Cache 优先的上下文管理** | 容量驱动的 `MicroCompact`（仅 `capacity` 模式）+ 尾部追加式 `AutoCompact` 归档。窗口未吃紧时不轻易折叠，稳定 Prompt 前缀以维持高缓存命中率，同时保留按 ID 回溯历史的能力。 |
| **确定性预算与子代理租约** | 根任务仅对**总 Token 消耗**与**墙钟时间**设硬上限（不对请求数与工具次数做脆弱硬限制）。异步子代理按租约配额运行，耗尽即挂起进入 `budget_wait`，支持续约恢复与统一账本结算。 |
| **双模式入口与全链路审计** | 内置 **Bubble Tea v2 交互式 TUI**（实时预算与上下文占比、思考强度切换、完整上下文审计弹窗）+ 适合自动化与评测的 **`run --json`** 非交互模式，底层 SQLite 持久化 + 自动脱敏 JSONL 审计日志。 |

---

## 核心架构

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {'background': 'transparent', 'edgeLabelBackground': 'transparent', 'lineColor': '#64748B', 'fontFamily': 'ui-sans-serif, system-ui, -apple-system, sans-serif'}}}%%
flowchart TB
  subgraph Entry["双模式入口 · ENTRYPOINTS"]
    direction LR
    TUI["交互式 TUI<br/>Bubble Tea v2"]:::entry
    CLI["非交互 CLI<br/>finalhalo run --json"]:::entry
  end

  Loop["Agent 主循环<br/>Thin Orchestration Core"]:::hub

  subgraph Core["运行时核心能力 · RUNTIME"]
    direction LR
    Comp["容量驱动压缩<br/>前缀稳定 Micro + Auto"]:::core
    LLM["OpenAI 兼容客户端<br/>流式响应 + 用量统计"]:::core
    Tools["内置工具集<br/>bash · python3 · 文件 · 历史"]:::core
  end

  subgraph Budget["确定性预算与租约 · LEDGER"]
    direction LR
    Pool["根预算池<br/>总 Token + 墙钟时间"]:::budget
    Sub["异步子代理<br/>租约 · budget_wait · 续约"]:::budget
  end

  subgraph Storage["持久化与审计 · STORAGE"]
    direction LR
    DB[("SQLite<br/>纯 Go 实现")]:::store
    Log["JSONL 审计日志<br/>自动脱敏"]:::store
  end

  TUI --> Loop
  CLI --> Loop
  Loop <--> Comp
  Loop <--> LLM
  Loop --> Tools
  Loop <--> Pool
  Pool <-->|授权 · 续租 · 回传| Sub
  Loop <--> DB
  Loop --> Log

  classDef entry fill:#0F172A,stroke:#38BDF8,stroke-width:1.5px,color:#F8FAFC,rx:8,ry:8
  classDef hub fill:#1E1B4B,stroke:#818CF8,stroke-width:2px,color:#FFFFFF,rx:10,ry:10
  classDef core fill:#111827,stroke:#6366F1,stroke-width:1.5px,color:#E2E8F0,rx:8,ry:8
  classDef budget fill:#06281E,stroke:#10B981,stroke-width:1.5px,color:#D1FAE5,rx:8,ry:8
  classDef store fill:#1E293B,stroke:#94A3B8,stroke-width:1.5px,color:#F1F5F9,rx:8,ry:8

  style Entry fill:transparent,stroke:#38BDF8,stroke-width:1px,stroke-dasharray:4 4,color:#0284C7
  style Core fill:transparent,stroke:#6366F1,stroke-width:1px,stroke-dasharray:4 4,color:#4F46E5
  style Budget fill:transparent,stroke:#10B981,stroke-width:1px,stroke-dasharray:4 4,color:#059669
  style Storage fill:transparent,stroke:#94A3B8,stroke-width:1px,stroke-dasharray:4 4,color:#64748B
```

---

## 快速开始

**环境要求：** Go `1.26+`、Bash，以及 OpenAI 兼容的 LLM API 端点。请在隔离容器或虚拟机中执行：

### 1. 构建与配置

```sh
./scripts/build.sh
./build/finalhalo --version
cp config.toml.example config.toml
```

在 `config.toml` 的 `[llm]` 段填写 `base_url` 与 `model`，并通过环境变量注入密钥：

```sh
export FINALHALO_API_KEY="sk-..."
```

交互启动目前需每次提供相同的 FINALHALO_DB_KEY（32 个随机字节编码为 64 位十六进制），请单独保管，丢失无法找回。首次将指定 TOML 导入 ~/.finalhalo/finalhalo.db，可用 FINALHALO_DB 指定库位置。相对路径按导入文件目录解析，环境覆盖仅当次生效。个人库禁止整库明文导出。以下文件查找规则仅适用于批量 run。

> 配置查找顺序：`-config` → `$FINALHALO_CONFIG` → `./config.toml` → `~/.finalhalo/config.toml`。
> 优先级：`FINALHALO_*` 环境变量 > `config.toml` > 内置默认值。

### 2. 运行

```sh
# 仅首次交互安装
./build/finalhalo --config config.toml

# 后续交互启动
./build/finalhalo

# 查看完整 CLI 使用手册
./build/finalhalo help
./build/finalhalo run --help

# 非交互模式执行单个任务
./build/finalhalo run "列出当前目录中的文件"

# 管道读取任务并输出结构化 JSON 结果（可选 --prompts 按次覆盖主/子代理等提示词）
./build/finalhalo run --json --config config.toml --prompts domain.toml < task.txt > result.json
```

更多非交互模式参数、会话续跑与退出码说明，请参阅 [cmd/finalhalo/README.md](cmd/finalhalo/README.md)。

---

## 核心配置与项目结构

### 核心配置项速查

完整注释见 [`config.toml.example`](config.toml.example)。

| 配置段 | 说明 | 关键参数 / 环境变量 |
| --- | --- | --- |
| `[llm]` | OpenAI 兼容模型连接 | `base_url` (`FINALHALO_BASE_URL`), `api_key` (`FINALHALO_API_KEY`), `model` (`FINALHALO_MODEL`), `timeout` |
| `[context]` | 上下文窗口与压缩策略 | `context_window`, `max_output_tokens`, `keep_recent` |
| `[paths]` | 数据与资源目录 | `data_dir` (`FINALHALO_DATA_DIR`), `db_file` (`FINALHALO_DB`), `memory_dir`, `tool_dir`, `skills_dir` |
| `[tools]` | 内置工具执行限制 | `max_tool_output`, `exec_timeout`, `max_read_lines` |
| `[subagent]` | 异步子代理并发控制 | `max_concurrent` (`FINALHALO_MAX_SUBAGENTS`) |
| `[exploration]` | 根预算与子代理租约 | `root_tokens`, `root_seconds`, `parent_token_reserve`, `max_lease_seconds`, `default_lease_tokens`, `default_lease_seconds` |
| `[log]` | 结构化审计日志 | `level`, `file` (`FINALHALO_LOG_FILE`) |

> 提示：`config.toml.example` 默认面向长程任务（`root_tokens = 100000000`、`root_seconds = 7200`），日常使用请按需在 `[exploration]` 中下调。

### 项目目录结构

```text
.
├── cmd/finalhalo/        # 主程序入口（交互式 TUI、`run`、`serve` 与 `skill` 子命令）
├── internal/
│   ├── agent/            # Agent 主循环、启动快照、历史回读与交接摘要
│   ├── api/              # HTTP JSON API 与 SSE 事件流服务（`serve`）
│   ├── budget/           # 动态 Token/墙钟预算池与子代理租约管理
│   ├── compaction/       # 容量驱动 MicroCompact 与 AutoCompact 归档
│   ├── config/           # TOML 与环境变量配置加载
│   ├── infra/            # 运行生命周期、安全边界暂停/恢复与审计引擎
│   ├── llm/              # OpenAI 兼容流式客户端与用量统计
│   ├── logging/          # 自动脱敏 JSONL 审计日志
│   ├── prompt/           # 极简系统提示词与模式定义
│   ├── skills/           # 本地技能目录加载与 LLM 路由提示词组装
│   ├── store/            # 纯 Go SQLite 会话与消息存储
│   └── tools/            # 内置工具集（bash、python3、文件读写、子代理控制）
├── tui/                  # Bubble Tea v2 终端交互界面与上下文审计弹窗
├── scripts/build.sh      # 零 CGO 本机与 linux/amd64 构建脚本
└── config.toml.example   # 配置文件模板
```

---

## 开发与测试

```sh
go vet ./...
go test ./...
./scripts/build.sh linux   # 交叉编译静态 linux/amd64 二进制
```

## 许可证

本项目基于 [MIT License](LICENSE) 开源。

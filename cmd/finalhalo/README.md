# FinalHalo 非交互入口

在项目根目录运行 `go build -o finalhalo ./cmd/finalhalo`。交互模式需提供 FINALHALO_DB_KEY，首次用 `./finalhalo --config config.toml` 安装，之后直接启动进入 TUI。个人库禁止整库明文导出。
`run` 每次执行一个任务，等待结算后退出。并发调度和结果汇总由调用方负责。

```sh
./finalhalo help
./finalhalo run --help
./finalhalo run "列出当前目录中的文件"
./finalhalo run --json --config config.toml < task.txt > result.json
./finalhalo run --json --config config.toml --prompts domain-prompts.toml < task.txt > result.json
./finalhalo run --json --session 21 "继续上次的任务"
./finalhalo run -- "- 开头的任务文本"
```

选项放在任务文本之前。任务文本只接受一个参数，省略时读取 stdin 到 EOF，空白输入返回 2。
默认新建会话，`--session` 接受当前数据库中已存在的正整数 ID，0 表示新建。
恢复会话会加载历史并追加新消息，每次调用均创建新的根预算。

### 按次覆盖提示词（`--prompts`）

批量在不同领域测试时，可通过 `--prompts <path>` 传入一个扁平 TOML 文件，仅对本次运行覆盖内置提示词（不写回数据库）。支持 `default`（主代理）、`subagent`（子代理）、`archive`（Auto 归档摘要）、`notice`（预算检查点提示）四个键；省略或留空的键自动回退到个人库或内置默认值，出现未知键时直接返回退出码 `2`。

```toml
default = """
主代理定制 System Prompt...
"""
subagent = """
子代理定制 System Prompt...
"""
archive = """
Auto 归档摘要定制 Prompt...
"""
notice = "[进展提示] 自定义检查点提示..."
```

## 批量调用

每个任务、对照组和重复轮次各用一个新目录。仅设置 `FINALHALO_DATA_DIR` 无法覆盖继承的数据库和日志路径。以下示例适用于允许明文落盘的合成任务，在项目根目录执行。

```sh
(
  set -eu
  umask 077
  mkdir -p "$PWD/runs"
  case_dir=$(mktemp -d "$PWD/runs/case.XXXXXXXX")
  printf '实验目录 %s\n' "$case_dir" >&2
  unset FINALHALO_DB_KEY
  export FINALHALO_DATA_DIR="$case_dir/data"
  export FINALHALO_DB="$case_dir/session.db"
  export FINALHALO_LOG_FILE="$case_dir/audit.jsonl"
  export FINALHALO_ROOT_TOKENS=10000000 FINALHALO_ROOT_SECONDS=1800
  ./finalhalo run --json --config config.toml < task.txt \
    > "$case_dir/result.json" 2> "$case_dir/stderr.log"
)
```

- 加密实验将 `unset FINALHALO_DB_KEY` 替换为 `export FINALHALO_DB_KEY="${CASE_DB_KEY:?缺少实验专用密钥}"`，随后执行 `unset CASE_DB_KEY`，避免工具继承密钥副本。由调度器注入每组独立的 64 位十六进制密钥，保存在实验目录外。不要复用个人密钥或开启 shell 跟踪。数据库加密不覆盖日志、工具文件和结果。
- 续聊时复用原目录、数据库及相同密钥设置，使用结果中的 `--session ID`，为每轮另取输出文件名。会话锁仅在单个进程内生效，同一会话串行续跑。
- 工具默认工作目录位于数据目录下的 `session-<id>`。如实验会写入记忆或自定义工具目录，另行隔离 `FINALHALO_MEMORY_DIR` 和 `FINALHALO_TOOL_DIR`。

## 输出与退出状态

文本模式下 stdout 只写最终回答，失败信息写入 stderr。自动化建议将 `--json` 放在
`run` 后的第一位，确保后续参数解析失败时也能得到 JSON。帮助和参数诊断写入 stderr。
日志沿用现有配置。JSON 模式下 stdout 仅写一个对象，例如

```json
{"session_id":1,"status":"completed","answer":"ok","usage":{"prompt_tokens":20,"cached_tokens":8,"completion_tokens":1,"total_tokens":21,"requests":1,"tool_calls":0,"unknown_usage_requests":0},"duration_ms":18,"error":null}
```

用量来自本次根任务结算，包括子代理与摘要请求。缓存命中量已计入输入。
`unknown_usage_requests` 非零表示存在用量字段不全的请求。
`duration_ms` 包含等待输入、初始化和清理时间。失败时 `error` 为字符串，
会话尚未建立时 `session_id` 为 0。已执行的工具可能产生持久副作用，重试前应核对运行记录。

| 退出码 | status | 含义 |
|---:|---|---|
| 0 | completed | 模型正常结束，任务结果由调用方验收 |
| 1 | failed | 运行失败，包括单次模型请求超时 |
| 2 | invalid_input | 参数、任务、会话 ID 或配置无效 |
| 3 | budget_exhausted | 根 Token 预算拒绝继续执行 |
| 4 | timeout | 根墙钟到期 |
| 130 | interrupted | SIGINT 或 SIGTERM 中断 |

## 外部调度接口（serve）

```sh
./finalhalo serve --addr 127.0.0.1:7878 --config config.toml
```

`serve` 启动 HTTP JSON API 与 SSE 事件流，供外部调度器按会话隔离地创建会话、运行、暂停/恢复/取消、查询历史与 Context、Split 历史与订阅事件。`run` 同时支持 `--workdir DIR`，为本次及后续该会话的工具执行指定工作目录。

## 容器评测与数据库导出

本机默认仍将数据库和日志写入数据目录。容器评测按任务设置以下变量，无需挂载卷。

```sh
export FINALHALO_DATA_DIR=/app/output/runs/task-001
export FINALHALO_DB=/var/lib/finalhalo/task-001/finalhalo.db
export FINALHALO_LOG_FILE=/var/lib/finalhalo/task-001/finalhalo.log
```

启动前由调度器注入 FINALHALO_DB_KEY，值为 32 个随机字节的 64 位十六进制编码，可用
`openssl rand -hex 32` 生成。密钥在容器外保存，同一任务续跑必须复用。未设置或为空时使用
普通 SQLite。既有库不自动转换，密钥错误或格式不匹配会导致打开失败。工具进程不继承
上述数据库、日志路径和密钥变量。加密仅用于防止普通 SQLite 直接查库，不提供权限隔离或防篡改。

容器销毁前取回数据库。直接复制前先关闭所有连接，若仍有 WAL，须一起保留。
建议在评测环境外使用相同密钥执行以下命令，导出标准 SQLite 明文快照。

```sh
./finalhalo db export /path/to/finalhalo.db /path/to/analysis.db
```

导出无需模型配置。目标目录须已存在并支持硬链接，目标文件须不存在。不要把明文快照放进任务工作区。

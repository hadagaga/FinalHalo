# FinalHalo 非交互入口

在项目根目录运行 `go build -o finalhalo ./cmd/finalhalo`。直接启动仍进入 TUI。
`run` 每次执行一个任务，等待结算后退出。并发调度和结果汇总由调用方负责。

```sh
./finalhalo run "列出当前目录中的文件"
./finalhalo run --json --config config.toml < task.txt > result.json
./finalhalo run --json --session 21 "继续上次的任务"
./finalhalo run -- "- 开头的任务文本"
```

选项放在任务文本之前。任务文本只接受一个参数，省略时读取 stdin 到 EOF，空白输入返回 2。
默认新建会话，`--session` 接受当前数据库中已存在的正整数 ID，0 表示新建。
恢复会话会加载历史并追加新消息，每次调用均创建新的根预算。

## 批量调用

```sh
FINALHALO_DATA_DIR=./runs/001 \
FINALHALO_ROOT_TOKENS=10000000 \
FINALHALO_ROOT_SECONDS=1800 \
./finalhalo run --json < task.txt > result.json
```

工具默认工作目录位于数据目录下的 `session-<id>`。并发任务使用独立数据目录。
如果配置中指定了数据库和日志路径，也应分别设置 `FINALHALO_DB` 和 `FINALHALO_LOG_FILE`。
会话锁仅在单个进程内生效，避免多个进程同时写同一会话。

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

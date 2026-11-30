# ghr-collect

[English](README.md) | **简体中文**

ghr-collect 是用于 GitHub Actions self-hosted runner 的采集器。它记录每个 job 的资源用量。它在 Linux 主机上持续运行。每次轮询时，它读取 `/proc`，找出主机上的所有 runner。一个 job 结束时，采集器向输出文件追加一行 JSONL。

采集器只使用 Go 标准库。它需要 Linux 和 cgroup v2。

## 用法

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/ghr-collect .
./dist/ghr-collect [--out FILE] [--interval 1s] [--proc /proc] [--cgroup-root /sys/fs/cgroup]
```

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--out` | `$XDG_STATE_HOME/ghr-collect/YYYY-MM.jsonl`；没有设置 `XDG_STATE_HOME` 时用 `~/.local/state` | 输出文件。如果不设置，采集器每个 UTC 月份使用一个文件 |
| `--interval` | `1s` | 轮询间隔 |
| `--proc` | `/proc` | proc 根目录（测试用） |
| `--cgroup-root` | `/sys/fs/cgroup` | cgroup v2 根目录（测试用） |

采集器收到 SIGINT 或 SIGTERM 时，为每个正在运行的 job 写一行 `partial`（原因 `collector_stopped`）。然后它写 `collector_stop` 并停止。

## 工作方式

```
每次轮询
  扫 /proc：argv[0] 以 /Runner.Listener 结尾的进程 = runner
    runner 目录 = argv[0] 的上两级；runner 名 = <runner 目录>/.runner 的 agentName
    检查是否受支持（见下），读一次 runner 服务 cgroup 的计数
  Listener 的子进程中 argv[0] 以 /Runner.Worker 结尾的 = job，键 = (boot_id, pid, starttime)
    新出现     → 这次的读数作为开始快照；采集器第一次轮询就已存在的标 left_censored
    仍然活着   → 这次的读数作为最后快照，更新内存和 swap 峰值，检查 escaped 和 cgroup inode
    已经退出   → 先用 /proc/<pid>/stat（同一个 starttime）确认确实不在了
                 → 最后快照 − 开始快照，从 _diag 日志取 job 身份，写一行 job
```

采集器分两步找出 job 的身份。两步都使用精确匹配。采集器不使用"最新的日志"。

1. 采集器在 `_diag/Runner_*.log` 中查找 `Process started with process id <PID>` 这一行。日志时间必须与 Worker 启动时间（`btime + starttime/100`）相差 5 分钟以内。它之后的第一行 `Send job request message to worker for job <GUID>` 给出 job GUID。如果后面有 `Worker finished for job <GUID>` 行，两个 GUID 必须相同。
2. 候选 Worker 日志的文件名 `Worker_YYYYMMDD-HHMMSS-utc.log` 中的时间与 Worker 启动时间相差 5 分钟以内。采集器解析每个候选日志中 `Job message:` 之后的 JSON。必须恰好有一个日志的 `jobId` 等于这个 GUID。采集器从这些字段获取身份：
   - `jobDisplayName`。
   - `contextData.github` 顶层的 `repository`、`run_id` 和 `run_attempt`。
   - `contextData.job` 顶层的 `check_run_id`。（`github` 中没有 `check_run_id`。）

   `github.event` 内部的同名字段不算，例如 `workflow_run` 事件的 `run_id`。日志把 `check_run_id` 写成浮点数（`141790245154.0`）。采集器用精确的十进制运算把它转成整数字符串。它不使用 float64。

如果某一步不精确，采集器不猜测。在以下情况下，它把所有身份字段设为 null，并添加 `identity:<原因>`：

- Listener 日志在时间窗口内两次出现同一个 PID（`pid_ambiguous_in_listener_log`）。
- `Send job request` 和 `Worker finished` 的 GUID 不同（`guid_conflict`）。
- 两个 Worker 日志有同一个 GUID（`2_worker_logs_for_job`）。
- 采集器无法读取某个候选日志（`listener_log_unreadable`、`worker_log_unreadable`）。

采集器只根据拓扑判断是否支持一个 runner。以下条件必须全部成立：

- 主机使用 cgroup v2。
- Listener 所在 cgroup 的最后一级名字以 `.service` 结尾。
- 这个 cgroup 中只有一个 Listener。
- 采集器能读取 `cgroup.procs`。

采集器在发现 runner 时读取一次 `.runner` 和 `_diag`。如果读不到，只影响身份字段（`runner_name:<原因>`、`identity:<原因>`）。runner 仍然受支持。如果采集器读不到某个计数文件，只有对应字段为 null。如果某个条件不成立，`collector_start` 中该 runner 的 `status` 为 `unsupported`，并写明原因。这个 runner 的 job 行也是 `unsupported`，所有资源字段为 null。如果 job 期间有一次轮询发现条件不成立，该 job 为 `unsupported`。

孤儿进程是 job 留在 runner cgroup 中的进程。如果一个进程不是以下进程之一，采集器就把它算作孤儿：

- Listener
- Listener 的后代
- Listener 在同一 cgroup 中的祖先（`runsvc.sh`、`node RunnerService.js`）

例如，job 用 `&` 在后台启动一个进程。父 shell 停止后，`systemd --user` 收养该进程。孤儿是 runner 的负载。它们不会让 runner 变成 `unsupported`。有时 cgroup 中有比新 Worker 启动更早的孤儿。这时 job 行为 `partial`，原因 `preexisting_orphans:<个数>`。这些进程可能带有上一个 job 的负载。job 期间启动的孤儿属于这个 job。采集器不标记它。

## 输出

每行是一个 JSON 对象。`v` 是格式版本（当前为 1）。`type` 区分三种行。

### `collector_start`

| 字段 | 说明 |
|---|---|
| `time` | 启动时间（UTC，RFC 3339） |
| `boot_id` | `/proc/sys/kernel/random/boot_id` |
| `interval_s` | 轮询间隔，单位秒 |
| `runners[]` | 采集器启动时发现的 runner：`runner_name`、`dir`、`cgroup`、`listener_pid`、`status`（`supported` / `unsupported`）、`reasons[]` |

### `collector_stop`

`time`、`reason`（采集器收到的信号名）。采集器只在 `collector_start` 到 `collector_stop` 之间有覆盖。覆盖范围之外，runner 是否空闲是未知的。

### `job`

| 字段 | 类型 | 说明 |
|---|---|---|
| `host` | string | 主机名 |
| `runner_name` | string / null | `.runner` 中的 `agentName` |
| `repo` | string / null | `github.repository`，例如 `example-org/example-app` |
| `run_id` | string / null | |
| `run_attempt` | string / null | |
| `check_run_id` | string / null | 等于 REST API 的 job id。用这个键与 GitHub API 比对 |
| `job_name` | string / null | `jobDisplayName` |
| `start` | string | Worker 启动时间（由 `/proc/<pid>/stat` 中的 starttime 算出，精度为 1 秒） |
| `end` | string / null | 发现 Worker 已停止的那次轮询的时间（比实际停止晚不到一个间隔）。采集器停止时 job 仍在运行则为 null |
| `status` | string | `complete`：没有原因；`partial`：`reasons` 非空；`unsupported`：runner 不受支持 |
| `reasons` | string[] | 数据缺失或不可靠的原因；见下表 |
| `left_censored` | bool | 采集器启动时 Worker 已在运行 |
| `escaped` | bool | job 期间，Worker 的后代运行过 `docker`、`podman` 或 `systemd-run` |
| `cpu_user_s`、`cpu_sys_s` | number / null | service cgroup 的 `cpu.stat` 中 `user_usec` 和 `system_usec` 的差值，单位秒 |
| `mem_anon_shmem_peak_bytes` | number / null | 每次轮询采样的 `memory.stat` 中 `anon + shmem` 的最大值。它不包含页缓存。因此，用它而不是 `memory.peak` 判断 OOM 风险 |
| `swap_peak_bytes` | number / null | 每次轮询采样的 `memory.swap.current` 的最大值 |
| `mem_limit_bytes` | number / null | 从 service 到 cgroup 根的下一层，数值型 `memory.max` 的最小值。所有层都是 `max` 时为 null，且没有原因 |
| `psi_mem_some_s`、`psi_mem_full_s` | number / null | `memory.pressure` 中 `total` 的差值，单位秒 |
| `psi_cpu_some_s` | number / null | `cpu.pressure` 中 some 的 `total` 差值，单位秒 |
| `events` | object / null | 键是 cgroup 路径（写法同 `/proc/<pid>/cgroup`），从 service 到 cgroup 根的下一层。值是 `memory.events` 中 `max`、`oom` 和 `oom_kill` 的差值。采集器读不到的层为 null。触顶通常记在上级 slice，service 层为 0 |

每个差值都是"Worker 仍存活时的最后一次读数"减去"开始读数"。有些原因会让所有资源字段为 null：`left_censored`、`single_sample`、`cgroup_recreated`、`cgroup_gone`、`collector_stopped` 和不受支持的原因。如果一个值不确定，它总是 null，并带有原因。它从不写成 0。

| 原因 | 含义 |
|---|---|
| `left_censored` | 采集器启动时 Worker 已在运行。开始读数不是 job 的开始 |
| `single_sample` | 只有一次轮询看到这个 Worker。开始读数和最后读数相同。时间窗口为 0 |
| `cgroup_recreated` | job 期间，service cgroup 目录的 inode 变了（服务重启后重新创建了该目录） |
| `cgroup_gone` | job 期间，service cgroup 目录被删除 |
| `collector_stopped` | 采集器停止时 job 仍在运行 |
| `preexisting_orphans:N` | Worker 启动时，cgroup 中已有 N 个更早启动的孤儿进程。数据可能包含上一个 job 的负载。资源字段照常有值 |
| `no_cgroup_v2`、`cgroup_not_service`、`cgroup_shared_by_listeners:N`、`cgroup_changed`、`missing:cgroup.procs` 等 | runner 不受支持的原因，同 `collector_start`。job 行的 `status` 为 `unsupported` |
| `<字段>:missing:<文件>` | 文件不存在，例如 `psi_mem_some:missing:memory.pressure` |
| `<字段>:unreadable:<文件>`、`<字段>:parse:<文件>` | 采集器无法读取该文件，或文件格式不正确 |
| `<字段>:counter_reset` | 累计计数变小了 |
| `identity:<原因>` | 采集器找不到身份字段，或匹配不精确。例如：`identity:pid_not_in_listener_log`、`identity:no_worker_log_for_job`、`identity:guid_conflict`、`identity:missing:_diag`。对应字段为 null |
| `runner_name:<原因>` | 采集器无法读取 `.runner` |

## 限制

- **job 数据包含 runner 自身的负载。** Listener、`runsvc.sh`、`RunnerService.js` 和 job 在同一个 cgroup 中。采集器不扣除它们的负载。数据还包含上一个 job 仍在运行的孤儿进程。这种情况下，该行带有 `preexisting_orphans`。
- **数据不包含 docker 容器。** 容器由 dockerd 启动，因此不在 runner cgroup 中。`podman` 或 `systemd-run` 启动的单元同理。这种情况下 `escaped` 为 true，但该行不包含它们的用量。只有轮询看到该进程时，采集器才设置 `escaped`。运行不到一个间隔的命令可能被漏掉。
- **以 runner 的 uid 或 root 运行采集器。** 采集器需要这个权限来读取 `_diag` 日志和 `.runner`。有时采集器读不到某个 runner，例如用 `svc.sh` 安装的 root 系统服务。这时 `collector_start` 中的 `reasons` 给出原因。job 行的身份字段为 null，并带有原因。采集器仍然记录资源数据。
- 开始读数和最后读数都跟随轮询间隔。job 开头和结尾各有最多一个间隔的用量可能被漏掉。峰值是采样值。采集器看不到两次轮询之间的尖峰。
- `_diag` 日志使用 runner 的内部格式，不是公开契约。如果格式变化，身份字段变为 null，并带有原因。资源数据仍然正确。
- 采集器按 100 计算 clock ticks（所有 Linux 架构的 USER_HZ）。
- 采集器只在启动时读取一次开机时间 `btime`。如果系统时钟突然变化，算出的 `start` 会有误差。WSL 在睡眠后校正时间时会出现这种情况。如果误差超过 5 分钟，身份匹配失败，并带有原因。资源数据仍然正确。
- 采集器只支持 Linux 和 cgroup v2。它不支持 macOS 或 Windows runner。它不按 step 记录用量。

## 测试

`go test ./...` 通过 `--proc` 和 `--cgroup-root` 参数使用 `testdata/host`。它不读取真实系统。`testdata/host/runners/org-1/_diag` 包含来自真实主机的日志片段。这些日志不包含 token 或带凭据的 URL。

## 构建 release

部署脚本下载 release `collector-v<版本>` 中的资产 `ghr-collect-linux-amd64`。要发布新版本，做这些步骤：

1. 在你的工作站上运行 `bash collector/release.sh <输出目录>`。该脚本构建一个静态的 linux/amd64 二进制文件，并显示它的 sha256。相同的源码和相同的 Go 版本得到相同的 sha256。
2. 创建 GitHub release `collector-v<版本>`。
3. 把 `<输出目录>/ghr-collect-linux-amd64` 上传到该 release。
4. 在 `runner-host-setup.sh` 中，把 `COLLECTOR_VERSION` 和 `COLLECTOR_SHA256` 设为新值。如果你使用 fork，同时设置 `COLLECTOR_REPO`。

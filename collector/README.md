# ghr-collect

**English** | [简体中文](README.zh-CN.md)

ghr-collect is a collector for GitHub Actions self-hosted runners. It records the resource use of each job. It runs continuously on a Linux host. At each poll, it reads `/proc` and finds all runners on the host. When a job ends, the collector adds one JSONL line to its output file.

The collector uses only the Go standard library. It needs Linux and cgroup v2.

## Usage

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/ghr-collect .
./dist/ghr-collect [--out FILE] [--interval 1s] [--proc /proc] [--cgroup-root /sys/fs/cgroup]
```

| Parameter | Default | Description |
|---|---|---|
| `--out` | `$XDG_STATE_HOME/ghr-collect/YYYY-MM.jsonl`; `~/.local/state` if `XDG_STATE_HOME` is not set | The output file. If you do not set it, the collector uses one file for each UTC month |
| `--interval` | `1s` | The poll interval |
| `--proc` | `/proc` | The proc root directory (for tests) |
| `--cgroup-root` | `/sys/fs/cgroup` | The cgroup v2 root directory (for tests) |

When the collector gets SIGINT or SIGTERM, it writes one `partial` line (reason `collector_stopped`) for each running job. Then it writes `collector_stop` and stops.

## How it works

```
At each poll
  Scan /proc: a process whose argv[0] ends with /Runner.Listener = a runner
    runner directory = two levels above argv[0]; runner name = agentName in <runner directory>/.runner
    check whether it is supported (see below), read the counters of the runner service cgroup once
  A child of the Listener whose argv[0] ends with /Runner.Worker = a job, key = (boot_id, pid, starttime)
    New             → this reading is the start snapshot; a job that already exists at the first poll of the collector gets left_censored
    Still alive     → this reading is the last snapshot; update the memory and swap peaks, check escaped and the cgroup inode
    Has exited      → first confirm with /proc/<pid>/stat (same starttime) that it is really gone
                      → last snapshot − start snapshot; take the job identity from the _diag logs; write one job line
```

The collector finds the identity of a job in two steps. Both steps use exact matches. The collector does not use "the newest log".

1. In `_diag/Runner_*.log`, the collector finds the line `Process started with process id <PID>`. The log time must be within 5 minutes of the Worker start time (`btime + starttime/100`). The first line `Send job request message to worker for job <GUID>` after it gives the job GUID. If a `Worker finished for job <GUID>` line follows, the two GUIDs must be equal.
2. The candidate Worker logs have a time within 5 minutes of the Worker start time in the file name `Worker_YYYYMMDD-HHMMSS-utc.log`. The collector parses the JSON after `Job message:` in each candidate log. Exactly one log must have a `jobId` equal to this GUID. The collector gets the identity from these fields:
   - `jobDisplayName`.
   - `repository`, `run_id` and `run_attempt` at the top level of `contextData.github`.
   - `check_run_id` at the top level of `contextData.job`. (`github` does not have `check_run_id`.)

   Fields with the same name inside `github.event` do not count, for example `run_id` of a `workflow_run` event. The log gives `check_run_id` as a float (`141790245154.0`). The collector changes it to an integer string with exact decimal arithmetic. It does not use float64.

If a step is not exact, the collector does not guess. It sets all identity fields to null and adds `identity:<reason>` in these cases:

- The Listener log has the same PID two times in the window (`pid_ambiguous_in_listener_log`).
- The GUIDs of `Send job request` and `Worker finished` are different (`guid_conflict`).
- Two Worker logs have the same GUID (`2_worker_logs_for_job`).
- The collector cannot read a candidate log (`listener_log_unreadable`, `worker_log_unreadable`).

The collector uses only the topology to decide if it supports a runner. All of these conditions must be true:

- The host uses cgroup v2.
- The name of the last level of the Listener cgroup ends with `.service`.
- This cgroup has only one Listener.
- The collector can read `cgroup.procs`.

The collector reads `.runner` and `_diag` one time, when it finds the runner. If it cannot read them, this has an effect only on the identity fields (`runner_name:<reason>`, `identity:<reason>`). The runner stays supported. If the collector cannot read one counter file, only the related field is null. If a condition is false, the `status` of the runner in `collector_start` is `unsupported`, with the reason. The job lines of this runner are also `unsupported`, and all resource fields are null. If one poll during a job finds a false condition, the job is `unsupported`.

An orphan is a process that a job left in the runner cgroup. The collector counts a process as an orphan if it is not one of these processes:

- the Listener
- a descendant of the Listener
- an ancestor of the Listener in the same cgroup (`runsvc.sh`, `node RunnerService.js`)

For example, a job starts a process in the background with `&`. When the parent shell stops, `systemd --user` adopts the process. Orphans are load of the runner. They do not make the runner `unsupported`. Sometimes the cgroup has orphans that started before a new Worker. Then the job line is `partial` with the reason `preexisting_orphans:<count>`. These processes can contain the load of the previous job. An orphan that starts during the job is part of this job. The collector does not mark it.

## Output

Each line is one JSON object. `v` is the format version (now 1). `type` identifies the three types of line.

### `collector_start`

| Field | Description |
|---|---|
| `time` | The start time (UTC, RFC 3339) |
| `boot_id` | `/proc/sys/kernel/random/boot_id` |
| `interval_s` | The poll interval, in seconds |
| `runners[]` | The runners that the collector found at start: `runner_name`, `dir`, `cgroup`, `listener_pid`, `status` (`supported` / `unsupported`), `reasons[]` |

### `collector_stop`

`time`, `reason` (the name of the signal that the collector got). The collector has coverage only from `collector_start` to `collector_stop`. Outside the coverage, it is unknown if a runner is idle.

### `job`

| Field | Type | Description |
|---|---|---|
| `host` | string | The host name |
| `runner_name` | string / null | `agentName` in `.runner` |
| `repo` | string / null | `github.repository`, for example `example-org/example-app` |
| `run_id` | string / null | |
| `run_attempt` | string / null | |
| `check_run_id` | string / null | Equal to the job id of the REST API. Use this key to compare with the GitHub API |
| `job_name` | string / null | `jobDisplayName` |
| `start` | string | The Worker start time (from starttime in `/proc/<pid>/stat`, with a resolution of 1 second) |
| `end` | string / null | The time of the poll that found the Worker stopped (less than one interval after the real stop). Null if the job was running when the collector stopped |
| `status` | string | `complete`: no reason; `partial`: `reasons` is not empty; `unsupported`: the runner is not supported |
| `reasons` | string[] | The reasons for missing or unreliable data; see the table below |
| `left_censored` | bool | The Worker was running when the collector started |
| `escaped` | bool | During the job, a descendant of the Worker ran `docker`, `podman` or `systemd-run` |
| `cpu_user_s`, `cpu_sys_s` | number / null | The difference of `user_usec` and `system_usec` in `cpu.stat` of the service cgroup, in seconds |
| `mem_anon_shmem_peak_bytes` | number / null | The maximum of `anon + shmem` in `memory.stat`, sampled at each poll. It does not include the page cache. Thus, use it, not `memory.peak`, to find the OOM risk |
| `swap_peak_bytes` | number / null | The maximum of `memory.swap.current`, sampled at each poll |
| `mem_limit_bytes` | number / null | The minimum of the numeric `memory.max` values from the service to the level below the cgroup root. Null, with no reason, when all levels are `max` |
| `psi_mem_some_s`, `psi_mem_full_s` | number / null | The difference of `total` in `memory.pressure`, in seconds |
| `psi_cpu_some_s` | number / null | The difference of `total` of some in `cpu.pressure`, in seconds |
| `events` | object / null | The keys are cgroup paths (as in `/proc/<pid>/cgroup`), from the service to the level below the cgroup root. The values are the differences of `max`, `oom` and `oom_kill` in `memory.events`. A level that the collector cannot read is null. Usually the parent slice counts a limit hit, and the service level is 0 |

Each difference is "the last reading while the Worker was alive" minus "the start reading". Some reasons make all resource fields null: `left_censored`, `single_sample`, `cgroup_recreated`, `cgroup_gone`, `collector_stopped` and the unsupported reasons. If a value is not certain, it is always null, with a reason. It is never 0.

| Reason | Meaning |
|---|---|
| `left_censored` | The Worker was running when the collector started. The start reading is not the start of the job |
| `single_sample` | Only one poll saw this Worker. The start reading and the last reading are the same. The time window is 0 |
| `cgroup_recreated` | During the job, the inode of the service cgroup directory changed (a restart of the service made the directory again) |
| `cgroup_gone` | During the job, the service cgroup directory was removed |
| `collector_stopped` | The job was running when the collector stopped |
| `preexisting_orphans:N` | When the Worker started, the cgroup had N orphan processes that started before it. The data can include load of the previous job. The resource fields have values as usual |
| `no_cgroup_v2`, `cgroup_not_service`, `cgroup_shared_by_listeners:N`, `cgroup_changed`, `missing:cgroup.procs` and others | The reasons why the runner is not supported, as in `collector_start`. The `status` of the job line is `unsupported` |
| `<field>:missing:<file>` | The file does not exist, for example `psi_mem_some:missing:memory.pressure` |
| `<field>:unreadable:<file>`, `<field>:parse:<file>` | The collector cannot read the file, or the file format is incorrect |
| `<field>:counter_reset` | A cumulative counter decreased |
| `identity:<reason>` | The collector cannot find an identity field, or the match is not exact. For example: `identity:pid_not_in_listener_log`, `identity:no_worker_log_for_job`, `identity:guid_conflict`, `identity:missing:_diag`. The related fields are null |
| `runner_name:<reason>` | The collector cannot read `.runner` |

## Limits

- **The job data includes the load of the runner.** The Listener, `runsvc.sh`, `RunnerService.js` and the job are in the same cgroup. The collector does not subtract their load. The data also includes orphan processes of the previous job that are still running. In that case, the line has `preexisting_orphans`.
- **The data does not include docker containers.** dockerd starts the containers, thus they are not in the runner cgroup. This is also true for units that `podman` or `systemd-run` start. In that case, `escaped` is true, but the line does not include their usage. The collector sets `escaped` only when a poll sees the process. It can miss a command that runs for less than one interval.
- **Run the collector as the runner uid or as root.** The collector needs this access to read the `_diag` logs and `.runner`. Sometimes the collector cannot read a runner, for example a root system service that `svc.sh` installed. Then `reasons` in `collector_start` gives the cause. The identity fields of the job lines are null, with the reason. The collector still records the resource data.
- The start reading and the last reading follow the poll interval. The collector can miss up to one interval of usage at the start and at the end of a job. A peak is a sampled value. The collector does not see a spike between two polls.
- The `_diag` logs use an internal format of the runner, not a public contract. If the format changes, the identity fields become null, with a reason. The resource data stays correct.
- The collector uses 100 for clock ticks (USER_HZ on all Linux architectures).
- The collector reads the boot time `btime` one time, at start. If the system clock changes suddenly, the calculated `start` has an error. This can occur when WSL corrects the time after sleep. If the error is more than 5 minutes, the identity match fails, with a reason. The resource data stays correct.
- The collector supports only Linux and cgroup v2. It does not support macOS or Windows runners. It does not record usage for each step.

## Tests

`go test ./...` uses `testdata/host` through the `--proc` and `--cgroup-root` parameters. It does not read the real system. `testdata/host/runners/org-1/_diag` contains log parts from a real host. These logs do not contain tokens or URLs with credentials.

## Building a release

The setup script downloads the asset `ghr-collect-linux-amd64` of the release `collector-v<version>`. To make a new release, do these steps:

1. On your workstation, run `bash collector/release.sh <output directory>`. The script builds a static linux/amd64 binary and shows its sha256. The same source and the same Go version give the same sha256.
2. Create the GitHub release `collector-v<version>`.
3. Upload `<output directory>/ghr-collect-linux-amd64` to the release.
4. In `runner-host-setup.sh`, set `COLLECTOR_VERSION` and `COLLECTOR_SHA256` to the new values. If you use a fork, also set `COLLECTOR_REPO`.

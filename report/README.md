# report

**English** | [简体中文](README.zh-CN.md)

On your workstation, this tool copies the ghr-collect JSONL files from the hosts. It compares them with the job data from the GitHub API. It uses only bash, ssh, tar, the python3 standard library and `gh`. `gh` must be logged in.

```sh
report/pull.sh <ssh alias>...
python3 report/join.py
```

`pull.sh` copies `~/.local/state/ghr-collect/*.jsonl` from each host to `report/data/<alias>/`. The alias is a name that `ssh <alias>` accepts. `pull.sh` also writes `_pulled.json` with the current UTC time of the host and the state of ghr-collect. If it copies 0 files for one alias, its exit code is not 0. The tool does not change the hosts.

`join.py` writes `report/out/jobs.csv` and `report/out/summary.md`, and shows the summary. Its parameters are `--data` (default `report/data`), `--cache` (default `report/cache`), `--csv` and `--md`. `data/`, `cache/` and `out/` are in `.gitignore`.

A runner pool is a group of runners with the same pool label: heavy, general or light. These are the labels of the default setup. To use other labels, change `POOLS` and `NAME_POOL` in `join.py`.

## Reconciliation

- The key is (repo, `check_run_id`). `check_run_id` is the job id in `gh api repos/<repo>/actions/jobs/<id>`.
- The tool keeps the API result of a completed job in `report/cache/`. A second run does not request it again. The tool does not keep the results of jobs that are not completed.
- Queue time = `started_at` - `created_at`. `run_s` = `completed_at` - `started_at` (from the API). `collector_run_s` = `end` - `start` (from the collector).
- The tool gets the runner pool from the `labels` of the API job. If the labels do not have a pool, the tool uses the runner name `*-org-N` (1 heavy, 2 general, 3 light).
- Sometimes one (host, repo, id) has more than one line, for example after a collector restart during a job. Then the tool keeps one line. It prefers `complete`, and then a line with `end`.
- The tool counts these lines separately in "Data accounting" in the summary:
  - lines with a null `check_run_id` (not compared)
  - lines with a `status` that is not `complete`
  - API query failures
  - lines that the tool cannot parse

## Summary rules

- Null is always null. In the CSV, null is an empty cell. The statistics use only values that are not null. Each row shows n. The percentiles use the nearest-rank method, thus p95 is a value that really occurred.
- A limit hit is a difference of `max`, `oom` or `oom_kill` greater than 0 at a level in `events`. If `events` is null, the result is unknown (empty). The result is also unknown if a level is not readable and no level has a hit. Unknown does not count as "no hit". `hit/known` in the table counts only known lines.
- The observation window of a host is the sum of all `collector_start`..`collector_stop` segments. The time from a stop to the next start is a gap. A gap is not in the window and does not count as busy time.
- Sometimes a `collector_start` follows a segment without `collector_stop` (a crash). Then this segment ends at the `end` of the last job.
- Sometimes the last segment has no stop, because the collector still runs. Then the segment end comes from `_pulled.json`:
  - The collector was running at pull time: the segment ends at the pull time.
  - The collector was not running: the segment ends at the last line.
  - There is no `_pulled.json`: the segment ends at the `end` of the last job. The table shows `last job end`. The busy ratio is then too high, because the tool does not count the idle time at the end.
- The tool calculates busy time from the merged lines. The runner is the collector name. If the collector name is empty, the runner is the `runner_name` from the API.
- Busy time is the length of the union of the job [start, end] intervals, limited to the window segments. Overlapping lines on the same runner count one time. The key of a runner is (host, name).
- A line with a null `end` was running when the collector stopped. It counts until the end of the first window segment after its start.
- Busy ratio = busy time / window length. Sometimes a host has no window segment (only job lines, no `collector_start`). Then the busy time and the ratio are unknown (`-`). These lines count in "not placed" in the summary.
- A line with an empty runner name goes only into the runner group. It does not go into the busy time or the window of the runner pool.
- Busy ratio of a runner pool = busy time of the runner pool / sum of the windows of its runners. Its runners are the runners that ran jobs of the runner pool, or whose name maps to it. A runner that serves two runner pools counts one time in each runner pool.

## Tests

```sh
python3 -m unittest discover -s report -p 'test_*.py'
```

The tests use small JSONL files and fake API results. They do not use the network. CI runs them on GitHub-hosted `ubuntu-latest` for each pull request and each push to `main` (`.github/workflows/collector.yml`).

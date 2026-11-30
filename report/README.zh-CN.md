# report

[English](README.md) | **简体中文**

在你的工作站上，这个工具从各主机复制 ghr-collect 的 JSONL 文件。它把这些文件与 GitHub API 的 job 数据比对。它只使用 bash、ssh、tar、python3 标准库和 `gh`。`gh` 必须已登录。

```sh
report/pull.sh <ssh alias>...
python3 report/join.py
```

`pull.sh` 把每台主机上的 `~/.local/state/ghr-collect/*.jsonl` 复制到 `report/data/<alias>/`。alias 是 `ssh <alias>` 能接受的名字。`pull.sh` 还写入 `_pulled.json`，内容是主机当前的 UTC 时间和 ghr-collect 的状态。如果某个 alias 复制了 0 个文件，它的退出码不为 0。这个工具不修改主机。

`join.py` 写入 `report/out/jobs.csv` 和 `report/out/summary.md`，并显示汇总。它的参数是 `--data`（默认 `report/data`）、`--cache`（默认 `report/cache`）、`--csv` 和 `--md`。`data/`、`cache/` 和 `out/` 都在 `.gitignore` 中。

runner 池是带有相同池标签的一组 runner：heavy、general 或 light。这些是默认部署的标签。要使用其他标签，修改 `join.py` 中的 `POOLS` 和 `NAME_POOL`。

## 对账

- 键是 (repo, `check_run_id`)。`check_run_id` 是 `gh api repos/<repo>/actions/jobs/<id>` 中的 job id。
- 工具把已完成 job 的 API 结果保存在 `report/cache/`。再次运行时不再请求。工具不保存未完成 job 的结果。
- 排队时间 = `started_at` - `created_at`。`run_s` = `completed_at` - `started_at`（来自 API）。`collector_run_s` = `end` - `start`（来自采集器）。
- 工具从 API job 的 `labels` 获取 runner 池。如果 labels 中没有池，工具使用 runner 名 `*-org-N`（1 heavy、2 general、3 light）。
- 有时同一个 (host, repo, id) 有多行，例如 job 期间采集器重启之后。这时工具只保留一行。它优先选 `complete`，然后选有 `end` 的行。
- 工具在汇总的 "Data accounting" 中单独统计这些行：
  - `check_run_id` 为 null 的行（不比对）
  - `status` 不是 `complete` 的行
  - API 查询失败
  - 工具无法解析的行

## 汇总规则

- null 永远是 null。CSV 中 null 是空单元格。统计只使用非 null 的值。每行显示 n。分位数使用最近秩法，因此 p95 是实际出现过的值。
- 触顶是 `events` 中某一层的 `max`、`oom` 或 `oom_kill` 差值大于 0。如果 `events` 为 null，结果是未知（空）。如果某层不可读且没有任何层触顶，结果也是未知。未知不算作"没有触顶"。表中的 `hit/known` 只统计已知的行。
- 一台主机的观测窗口是所有 `collector_start`..`collector_stop` 段的总和。从一次停止到下一次启动之间是缺口。缺口不在窗口内，也不算作忙碌时间。
- 有时一个没有 `collector_stop` 的段后面跟着 `collector_start`（崩溃）。这时该段在最后一个 job 的 `end` 处结束。
- 有时最后一段没有 stop，因为采集器仍在运行。这时段的结束时间来自 `_pulled.json`：
  - 拉取时采集器在运行：该段在拉取时间结束。
  - 采集器没有运行：该段在最后一行结束。
  - 没有 `_pulled.json`：该段在最后一个 job 的 `end` 处结束。表中显示 `last job end`。此时忙碌比例偏高，因为工具不计算末尾的空闲时间。
- 工具根据合并后的行计算忙碌时间。runner 取采集器的名字。如果采集器的名字为空，runner 取 API 中的 `runner_name`。
- 忙碌时间是各 job [start, end] 区间限制在窗口段内之后的并集长度。同一 runner 上重叠的行只算一次。runner 的键是 (host, name)。
- `end` 为 null 的行在采集器停止时仍在运行。它计算到它开始之后第一个窗口段的结尾。
- 忙碌比例 = 忙碌时间 / 窗口时长。有时一台主机没有任何窗口段（只有 job 行，没有 `collector_start`）。这时忙碌时间和比例是未知（`-`）。这些行计入汇总中的 "not placed"。
- runner 名为空的行只进入 runner 组。它不进入 runner 池的忙碌时间或窗口。
- runner 池的忙碌比例 = runner 池的忙碌时间 / 其各 runner 的窗口之和。其 runner 是运行过该 runner 池 job 的 runner，或名字映射到该池的 runner。服务两个 runner 池的 runner 在每个 runner 池中各算一次。

## 测试

```sh
python3 -m unittest discover -s report -p 'test_*.py'
```

测试使用小的 JSONL 文件和假的 API 结果。它们不使用网络。CI 在每个 pull request 和每次推送到 `main` 时，在 GitHub 托管的 `ubuntu-latest` 上运行它们（`.github/workflows/collector.yml`）。

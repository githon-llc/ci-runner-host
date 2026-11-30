# ci-runner-host

[English](README.md) | **简体中文**

ci-runner-host 把一台装有 WSL 2 的 Windows 计算机部署成 4 个 GitHub Actions self-hosted runner 的主机。本文中的"主机"指这台 Windows 计算机及其 WSL 发行版（"发行版"）。runner 是组织（"org"）级的。本工具面向在自己的计算机上为私有仓库运行 CI 的团队。一个脚本完成全部部署。脚本运行时不等待输入。结束时，它显示一份"follow-up 项"列表，即仍需人工完成的步骤。你可以随时再次运行这个脚本。本工具不管理云主机，也不改变 runner 的数量。它不把 job 与主机隔离。

## 安全警告

警告：runner 用户有免密 sudo（`/etc/sudoers.d/90-<user>`），并在 `docker` 组中。所有 job 都以这个用户运行。因此，任何 job 都能在主机上获得 root 权限。脚本不关闭 WSL 对 Windows 磁盘和 Windows 程序的访问（`/etc/wsl.conf` 中的 `[automount]` 和 `[interop]`）。

警告：只为你信任的私有仓库注册这些 runner。如果公开仓库使用这些 runner，来自 fork 的 pull request 可以在主机上运行任意代码。

警告：runner 是 org 级的。org 中能访问该 runner group 的所有仓库都能使用它们。用 `-RunnerGroup` 把 runner 放进访问受限的 group。脚本只在注册 runner 时设置 group。已注册的 runner 保留它的 group。

## 环境要求

- 装有 WSL 2 的 Windows。
- 管理员 PowerShell。
- x86_64 CPU。runner、采集器和下载的工具只支持 amd64。
- Debian 或 Ubuntu 发行版。如果计算机上没有该发行版，脚本会安装它。
- 发行版中 systemd 作为 PID 1。脚本在 `/etc/wsl.conf` 中设置 `systemd=true`。
- cgroup v2。内存限制和采集器需要它。
- 该 org 的 runner 注册 token（"token"）。或者，Windows 计算机上的 `gh` 以 org 管理员身份登录。
- 能访问 apt 镜像、GitHub、Google、Tailscale 和 npm 的互联网连接。
- 可选：Tailscale auth key。脚本总是安装 Tailscale（如有必要）并启动 `tailscaled`。如果发行版没有登录 Tailscale，且你没有提供 `-TailscaleAuthKey`，脚本不登录。它添加一条带登录命令的 follow-up 项。

## 快速开始

1. 把本仓库 clone 或下载到 Windows 计算机上。
2. 把 `Install-RunnerHost.ps1` 和 `runner-host-setup.sh` 放在同一目录中。
3. 获取 token。在 `gh` 以 org 管理员身份登录的计算机上，运行这条命令：

   ```sh
   gh api -X POST orgs/example-org/actions/runners/registration-token --jq .token
   ```

   token 在 1 小时内有效。如果 Windows 计算机上的 `gh` 已以 org 管理员身份登录，跳过这一步。脚本会自己获取 token。
4. 在仓库目录中打开管理员 PowerShell。
5. 运行这些命令：

   ```powershell
   Set-ExecutionPolicy -Scope Process Bypass
   .\Install-RunnerHost.ps1 -Org example-org -HostLabel host-a -RegistrationToken <token>
   ```

6. 完成脚本在结束时显示的 follow-up 项。

之后，org 的 runner 页面（`https://github.com/organizations/example-org/settings/actions/runners`）显示 4 个空闲的 runner：`host-a-org-1`、`host-a-org-2`、`host-a-org-3` 和 `host-a-org-4`。4 个 runner 都有标签 `self-hosted, Linux, X64, wsl, wsl-host-a`。它们还依次有标签 `heavy, priority`、`general`、`light` 和 `driver`。要在 workflow 中选择 runner，使用 `runs-on` 键，例如 `runs-on: [self-hosted, heavy]`。

## 参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-Org` | 必填 | runner 所属的 org。runner 注册到 `https://github.com/<Org>`。systemd slice 名为 `<Org>-runners*.slice` |
| `-HostLabel` | 必填 | 主机短名。runner 名为 `<HostLabel>-org-1..4`。标签和 Tailscale 主机名为 `wsl-<HostLabel>` |
| `-LinuxUser` | `git` | 运行 runner 的 Linux 用户。如果该用户不存在，脚本会创建它 |
| `-Distro` | `Debian` | `Debian` 或 `Ubuntu`。如果该发行版不存在，脚本运行 `wsl --install -d <Distro> --no-launch` |
| `-RegistrationToken` | 空 | token。只有未注册的 runner 需要它。如果为空，脚本尝试 `gh` |
| `-RunnerGroup` | `Default` | 新注册 runner 所在的 org runner group |
| `-TailscaleAuthKey` | 空 | 脚本只在发行版第一次登录 Tailscale 时使用它 |
| `-TmpSize` | `4G` | `/tmp` 的大小上限（tmpfs，占用内存） |
| `-WriteWslConfig` | 关 | 脚本用 `networkingMode=mirrored`、`memory` 和 `swap` 替换 `%USERPROFILE%\.wslconfig`。它保留一份备份。改动在 `wsl --shutdown` 之后生效。不加这个开关时，脚本只显示该文件 |
| `-WslMemory` | `24GB` | `.wslconfig` 中的 `memory`（仅配合 `-WriteWslConfig`） |
| `-WslSwap` | `4GB` | `.wslconfig` 中的 `swap`（仅配合 `-WriteWslConfig`） |

## 脚本对主机做的改动

在 Windows 上，脚本做这些步骤：

- 如果发行版不存在，它安装该发行版。只有加 `-WriteWslConfig` 时它才写 `.wslconfig`。
- 它创建计划任务 `WSL Keepalive (<Distro>)`。该任务以当前用户身份（S4U，无需登录）运行 `wsl.exe -d <Distro> --exec /bin/sleep infinity`。任务在系统启动时（延迟 30 秒）和用户登录时启动。失败后，它每分钟重新启动一次。因此，发行版和其中的 runner 持续运行。

在发行版中，以 root 身份（`runner-host-setup.sh root`），脚本做这些步骤：

- 它运行 `apt-get upgrade`，并保留现有的配置文件。
- 它安装软件包：构建工具、git、jq、python3、Node.js、npm、Docker、shellcheck、rsync 和其他工具。`install_ci_tools` 再加上 gh、Google Chrome、pnpm 和 oasdiff。
- 它创建 runner 用户，写入该用户的 sudoers 文件，并把该用户加入 `docker` 组。
- 如果 `/etc/wsl.conf` 没有 `systemd=true` 或默认用户，它会补上。如果 systemd 原来是关闭的，脚本重启发行版并再次运行这一阶段。
- 它把 `/tmp` 的大小上限设为 `-TmpSize`。它删除 `/tmp` 中超过 1 天、`/var/tmp` 中超过 30 天的文件。
- 如果没有安装 Tailscale，它安装 Tailscale。它启动 `tailscaled`。
- 如果发行版已登录 Tailscale，或你提供了 `-TailscaleAuthKey`，它打开 Tailscale SSH。
- 它启用 Docker 和用户 linger。

在发行版中，以 runner 用户身份（`runner-host-setup.sh runners`），脚本做这些步骤：

- 它把 GitHub Actions runner（`RUNNER_VERSION`，带 sha256 校验）下载到 `~/runners/org-1..4`。
- 它用 `config.sh --replace` 注册每个未注册的 runner。
- 它写入 systemd 用户单元、slice、内存限制和 `.env` 文件（见下表）。有了 `OOMPolicy=continue`，cgroup OOM kill 只停止 job，不停止 runner 服务。
- 它写入健康检查脚本 `~/runners/job-started.sh`。
- 它把采集器 `ghr-collect` 安装为用户服务。

默认布局按 24 GB 的 WSL 虚拟机设计：

| Runner | 标签 | Slice（上限 + swap） | MemoryMax | CPUWeight | 额外 `.env` |
|---|---|---|---|---|---|
| org-1 | heavy, priority | `<Org>-runners-heavy`（12G + 2G） | 12G | 200 | `VITEST_MAX_WORKERS=16` |
| org-2 | general | `<Org>-runners-general`（9G + 1G） | 6G | 100 | — |
| org-3 | light | `<Org>-runners-general` | 3G | 100 | — |
| org-4 | driver | `<Org>-runners-general` | 6G | 100 | — |

4 个 runner 还都在父 slice `<Org>-runners` 中（19G + 2G swap）。

`driver` 是给构建 job 用的池：这些 job 需要几 GB 内存，但不能排在等 heavy-test 锁的 job 后面。

## 重跑

脚本每次运行都让主机达到同一个最终状态：

- 如果 runner 的配置没有变化，脚本不重启该 runner。
- 如果 runner 的配置变了，脚本只在它空闲时重启它。如果 runner 正在运行 job，脚本不写它的文件，而是添加一条 follow-up 项。原因：更低的内存限制会立即作用于正在运行的 job，可能使它停止。
- 脚本只在 4 个 runner 都空闲时修改共用的 slice 文件。
- 脚本只在 `ghr-collect` 的二进制或单元变化时，或它仍在运行已被替换的二进制时，才重启它。这次重启不影响 runner。
- 有时本主机的 runner 注册在另一个 Linux 用户下。这时 root 阶段在创建用户或修改 runner 之前停止。这可以防止 `--replace` 接管这些 runner 的注册。apt 步骤在这项检查之前运行。
- 如果某个 runner 目录以另一个名字注册，脚本停止。先在 GitHub 上删除那个 runner。然后删除该目录。
- token 通过环境变量 `ACTIONS_RUNNER_INPUT_TOKEN` 传给 `config.sh`，不经过命令行参数。

要从头重新部署一台主机，做这些步骤：

1. 确认所有 runner 都空闲。

   注意：下一步会删除发行版中的所有数据。
2. 运行 `wsl --unregister <Distro>`。
3. 用相同的参数运行脚本。

通过 `--replace`，脚本接管 GitHub 上同名 runner 的注册。新发行版有新的 SSH 主机密钥和新的 Tailscale 节点。follow-up 项会告诉你要做什么。

## 主机健康检查

每个 job 开始前，每个 runner 都运行 `~/runners/job-started.sh`。`.env` 中的变量 `ACTIONS_RUNNER_HOOK_JOB_STARTED` 设置了这一点。如果某项检查失败，job 在开头几秒内就失败。job 日志显示原因。

| 检查 | 上限 |
|---|---|
| `getent hosts localhost` | 1 秒 |
| `getent ahosts github.com` | 3 秒 |
| `$HOME` 和 `/tmp` 可写 | 文件系统变为只读时失败 |

DNS 错误信息中的修复说明针对 Tailscale MagicDNS。它说明 `100.100.100.100` 必须经过 `tailscale0` 路由。它给出修复命令 `sudo systemctl restart tailscaled`。如果你的主机使用其他 DNS，修改 `phase_runners` 中的 `hookbody` 文本。修改检查后，不需要重启 runner。下一个 job 会使用新的检查。

## 说明与限制

- 默认值针对作者的 CI。请按你的 job 修改它们：
  - 工具：`phase_root` 中的软件包列表和函数 `install_ci_tools`。这个函数设置 gh、Chrome、pnpm（`PNPM_VERSION`）、oasdiff（`OASDIFF_VERSION`）以及它检查的命令列表。
  - runner 标签、内存限制、CPU 权重和额外的 `.env` 行（org-1 上的 `VITEST_MAX_WORKERS=16`）：`RUNNERS` 数组。
  - slice 上限：`phase_runners` 中的 slice 文本。
  - 虚拟机大小：`-WslMemory` 和 `-WslSwap`。
  - 健康检查的修复说明：见[主机健康检查](#主机健康检查)。
- 每台主机正好有 4 个 runner。你不能用参数改变这个数量。
- 同一台 Windows 计算机上的所有 WSL 发行版共用同一个网络栈。不要在有 runner 的主机上试装第二个发行版。如果已经装了，在原发行版中运行 `sudo systemctl restart tailscaled`。
- 再次运行时，`apt-get upgrade` 可能重启 Docker、Tailscale 等服务。只在 runner 空闲时运行脚本。
- 如果你手动输入 token，它会留在 PowerShell 历史中。token 在 1 小时后过期。

## 采集器与报表

- [`collector/`](collector/README.zh-CN.md)：`ghr-collect` 为每个 job 写一行 JSONL。这一行包含 runner 的 CPU、内存、swap 和压力数据。部署脚本把它安装到 `~/.local/bin/ghr-collect`。`COLLECTOR_VERSION` 和 `COLLECTOR_SHA256` 设置版本和 sha256。脚本依次尝试 3 个来源：本地文件 `GHR_COLLECT_BIN`、从 `COLLECTOR_REPO` 的 release 下载、`gh release download`。如果所有来源都失败，脚本添加一条 follow-up 项。runner 继续正常运行。
- [`report/`](report/README.zh-CN.md)：这个工具通过 SSH 从各主机复制 JSONL 文件。它把这些文件与 GitHub API 比对，并写出一个 CSV 文件和一份汇总。

## 参与贡献

`Install-RunnerHost.ps1` 和 `runner-host-setup.sh` 中只使用 ASCII 字符。Windows PowerShell 5.1 按系统代码页读取没有 BOM 的文件。CI 会检查这条规则。

## 许可证

MIT。见 [LICENSE](LICENSE)。

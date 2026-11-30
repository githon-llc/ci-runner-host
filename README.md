# ci-runner-host

**English** | [简体中文](README.zh-CN.md)

ci-runner-host sets up a Windows computer with WSL 2 as a host for 4 GitHub Actions self-hosted runners. In this document, the "host" is the Windows computer and its WSL distribution ("distro"). The runners are at the organization ("org") level. The tool is for teams that run CI for private repositories on their own computers. One script does the full setup. The script does not stop for input. At the end, it shows a list of "follow-up items". These are the manual steps that remain. You can run the script again at any time. The tool does not manage cloud computers or change the number of runners. It does not isolate jobs from the host.

## Security warning

WARNING: The runner user has passwordless sudo (`/etc/sudoers.d/90-<user>`) and is in the `docker` group. All jobs run as this user. Thus, any job can get root access on the host. The script does not disable WSL access to Windows drives and Windows programs (`[automount]` and `[interop]` in `/etc/wsl.conf`).

WARNING: Register these runners only for private repositories that you trust. If a public repository uses these runners, a pull request from a fork can run any code on the host.

WARNING: The runners are at the org level. All repositories in the org with access to the runner group can use them. Use `-RunnerGroup` to put the runners in a group with limited access. The script sets the group only when it registers a runner. A registered runner keeps its group.

## Requirements

- Windows with WSL 2.
- An administrator PowerShell.
- An x86_64 CPU. The runner, the collector and the downloaded tools are for amd64 only.
- A Debian or Ubuntu distro. If the distro is not on the computer, the script installs it.
- systemd as PID 1 in the distro. The script sets `systemd=true` in `/etc/wsl.conf`.
- cgroup v2. The memory limits and the collector use it.
- A runner registration token ("token") for the org. Or, `gh` on the Windows computer, logged in as an org admin.
- Internet access to apt mirrors, GitHub, Google, Tailscale and npm.
- Optional: a Tailscale auth key. The script always installs Tailscale (if necessary) and starts `tailscaled`. If the distro is not logged in to Tailscale and you do not give `-TailscaleAuthKey`, the script does not log in. It adds a follow-up item with the login command.

## Quick start

1. Clone or download this repository to the Windows computer.
2. Keep `Install-RunnerHost.ps1` and `runner-host-setup.sh` in the same directory.
3. Get a token. On a computer with `gh` logged in as an org admin, run this command:

   ```sh
   gh api -X POST orgs/example-org/actions/runners/registration-token --jq .token
   ```

   The token is valid for 1 hour. If `gh` on the Windows computer is logged in as an org admin, skip this step. The script then gets the token.
4. Open an administrator PowerShell in the repository directory.
5. Run these commands:

   ```powershell
   Set-ExecutionPolicy -Scope Process Bypass
   .\Install-RunnerHost.ps1 -Org example-org -HostLabel host-a -RegistrationToken <token>
   ```

6. Do the follow-up items that the script shows at the end.

The runners page of the org (`https://github.com/organizations/example-org/settings/actions/runners`) then shows 4 idle runners: `host-a-org-1`, `host-a-org-2`, `host-a-org-3` and `host-a-org-4`. All 4 runners have the labels `self-hosted, Linux, X64, wsl, wsl-host-a`. They also have the labels `heavy, priority`, `general`, `light` and `driver`, in that sequence. To select a runner in a workflow, use a `runs-on` key, for example `runs-on: [self-hosted, heavy]`.

## Parameters

| Parameter | Default | Description |
|---|---|---|
| `-Org` | Required | The org of the runners. The runners register at `https://github.com/<Org>`. The systemd slice names are `<Org>-runners*.slice` |
| `-HostLabel` | Required | The short host name. The runner names are `<HostLabel>-org-1..4`. The label and the Tailscale host name are `wsl-<HostLabel>` |
| `-LinuxUser` | `git` | The Linux user that runs the runners. If the user does not exist, the script makes it |
| `-Distro` | `Debian` | `Debian` or `Ubuntu`. If the distro does not exist, the script runs `wsl --install -d <Distro> --no-launch` |
| `-RegistrationToken` | Empty | The token. Only runners that are not registered need it. If it is empty, the script tries `gh` |
| `-RunnerGroup` | `Default` | The org runner group for new registrations |
| `-TailscaleAuthKey` | Empty | The script uses it only for the first Tailscale login of the distro |
| `-TmpSize` | `4G` | The size limit of `/tmp` (tmpfs, in memory) |
| `-WriteWslConfig` | Off | The script replaces `%USERPROFILE%\.wslconfig` with `networkingMode=mirrored`, `memory` and `swap`. It keeps a backup. The change starts after `wsl --shutdown`. Without this switch, the script only shows the file |
| `-WslMemory` | `24GB` | `memory` in `.wslconfig` (only with `-WriteWslConfig`) |
| `-WslSwap` | `4GB` | `swap` in `.wslconfig` (only with `-WriteWslConfig`) |

## What the script changes on the host

On Windows, the script does these steps:

- If the distro does not exist, it installs the distro. It writes `.wslconfig` only with `-WriteWslConfig`.
- It makes the scheduled task `WSL Keepalive (<Distro>)`. The task runs `wsl.exe -d <Distro> --exec /bin/sleep infinity` as the current user (S4U, no logon necessary). The task starts at system start (30 s delay) and at logon. After a failure, it starts again each minute. Thus, the distro and its runners continue to run.

In the distro, as root (`runner-host-setup.sh root`), the script does these steps:

- It runs `apt-get upgrade` and keeps the current configuration files.
- It installs packages: build tools, git, jq, python3, Node.js, npm, Docker, shellcheck, rsync and other tools. `install_ci_tools` adds gh, Google Chrome, pnpm and oasdiff.
- It makes the runner user, writes the sudoers file of the user and adds the user to the `docker` group.
- If `/etc/wsl.conf` does not have `systemd=true` or a default user, it adds them. If systemd was off, the script restarts the distro and runs this phase again.
- It sets the size limit of `/tmp` to `-TmpSize`. It deletes files in `/tmp` after 1 day and in `/var/tmp` after 30 days.
- If Tailscale is not installed, it installs Tailscale. It starts `tailscaled`.
- If the distro is logged in to Tailscale, or you give `-TailscaleAuthKey`, it sets Tailscale SSH on.
- It enables Docker and user linger.

In the distro, as the runner user (`runner-host-setup.sh runners`), the script does these steps:

- It downloads the GitHub Actions runner (`RUNNER_VERSION`, with a sha256 check) to `~/runners/org-1..4`.
- It registers each runner that is not registered, with `config.sh --replace`.
- It writes the systemd user units, slices, memory limits and `.env` files (see the table below). With `OOMPolicy=continue`, a cgroup OOM kill stops the job, but not the runner service.
- It writes the health check `~/runners/job-started.sh`.
- It installs the collector `ghr-collect` as a user service.

The default layout is for a 24 GB WSL VM:

| Runner | Labels | Slice (limit + swap) | MemoryMax | CPUWeight | Extra `.env` |
|---|---|---|---|---|---|
| org-1 | heavy, priority | `<Org>-runners-heavy` (12G + 2G) | 12G | 200 | `VITEST_MAX_WORKERS=16` |
| org-2 | general | `<Org>-runners-general` (9G + 1G) | 6G | 100 | — |
| org-3 | light | `<Org>-runners-general` | 3G | 100 | — |
| org-4 | driver | `<Org>-runners-general` | 6G | 100 | — |

All 4 runners are also in the parent slice `<Org>-runners` (19G + 2G swap).

`driver` is a pool for build jobs that need several GB but must not queue behind jobs that wait for the heavy-test lock.

## Re-running

Each run of the script gives the same end state on the host:

- If the configuration of a runner did not change, the script does not restart the runner.
- If the configuration of a runner changed, the script restarts the runner only when it is idle. If the runner has a job, the script does not write its files. It adds a follow-up item. The reason: a lower memory limit applies immediately to a running job and can stop it.
- The script changes the shared slice files only when all 4 runners are idle.
- The script restarts `ghr-collect` only when its binary or unit changed, or when it runs a replaced binary. This restart has no effect on the runners.
- Sometimes the runners of this host are registered under a different Linux user. Then the root phase stops before it makes the user or changes the runners. This stop prevents `--replace` from taking the registrations of these runners. The apt steps run before this check.
- If a runner directory is registered under a different name, the script stops. First, delete that runner on GitHub. Then delete the directory.
- The token goes to `config.sh` through the environment variable `ACTIONS_RUNNER_INPUT_TOKEN`, not through command-line arguments.

To set up a host again from the start, do these steps:

1. Make sure that all runners are idle.

   CAUTION: The next step deletes all data in the distro.
2. Run `wsl --unregister <Distro>`.
3. Run the script with the same parameters.

With `--replace`, the script takes the GitHub registrations of the runners with the same names. The new distro has a new SSH host key and a new Tailscale node. The follow-up items tell you what to do.

## Host health check

Before each job, each runner runs `~/runners/job-started.sh`. The variable `ACTIONS_RUNNER_HOOK_JOB_STARTED` in `.env` sets this. If a check fails, the job fails in its first seconds. The job log shows the reason.

| Check | Limit |
|---|---|
| `getent hosts localhost` | 1 second |
| `getent ahosts github.com` | 3 seconds |
| `$HOME` and `/tmp` are writable | Fails when the file system is read-only |

The repair text in the DNS error message is for Tailscale MagicDNS. It tells you that `100.100.100.100` must route through `tailscale0`. It gives the repair command `sudo systemctl restart tailscaled`. If your host uses a different DNS, change the `hookbody` text in `phase_runners`. The DNS check tries up to three times, one second apart. It fails only when all three tries are slow or fail, so a short network stall does not fail a job. After a change to the check, you do not need to restart the runners. The next job uses the new check.

## Notes and limitations

- The default values are for the CI of the author. Change them for your jobs:
  - Tools: the package list in `phase_root` and the function `install_ci_tools`. This function sets gh, Chrome, pnpm (`PNPM_VERSION`), oasdiff (`OASDIFF_VERSION`) and the list of commands that it checks.
  - Runner labels, memory limits, CPU weights and the extra `.env` line (`VITEST_MAX_WORKERS=16` on org-1): the `RUNNERS` array.
  - Slice limits: the slice text in `phase_runners`.
  - VM size: `-WslMemory` and `-WslSwap`.
  - Health check repair text: see [Host health check](#host-health-check).
- Each host has exactly 4 runners. You cannot change this number with a parameter.
- All WSL distros on one Windows computer use the same network stack. Do not do a test installation of a second distro on a host with runners. If you did, run `sudo systemctl restart tailscaled` in the original distro.
- On a second run, `apt-get upgrade` can restart services, for example Docker and Tailscale. Run the script only when the runners are idle.
- If you type the token, it stays in the PowerShell history. The token expires after 1 hour.

## Collector and report

- [`collector/`](collector/README.md): `ghr-collect` writes one JSONL line for each job. The line has the CPU, memory, swap and pressure data of the runner. The setup script installs it to `~/.local/bin/ghr-collect`. `COLLECTOR_VERSION` and `COLLECTOR_SHA256` set the version and the sha256. The script tries 3 sources in sequence: the local file `GHR_COLLECT_BIN`, a download from the releases of `COLLECTOR_REPO`, and `gh release download`. If all sources fail, the script adds a follow-up item. The runners continue to operate.
- [`report/`](report/README.md): this tool copies the JSONL files from the hosts through SSH. It compares them with the GitHub API and writes a CSV file and a summary.

## Contributing

Use only ASCII characters in `Install-RunnerHost.ps1` and `runner-host-setup.sh`. Windows PowerShell 5.1 reads a file without a BOM in the system code page. CI checks this rule.

## License

MIT. See [LICENSE](LICENSE).

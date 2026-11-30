#!/usr/bin/env bash
# Linux half of Install-RunnerHost.ps1. Run as root inside the WSL distro:
#   bash runner-host-setup.sh root   -> packages, Linux user, wsl.conf, /tmp, linger
#                                       exit 10 = wsl.conf changed, restart the distro and run again
#   bash runner-host-setup.sh runners -> as $RUNNER_USER: download, register, systemd units, layout
# Re-runnable. A runner that is already registered under the same name is not re-registered,
# and a runner that is running a job is not restarted.
#
# Inputs (environment, passed from Windows through WSLENV, never on the command line):
#   RUNNER_USER        Linux user that owns the runners (created when missing)
#   HOST_LABEL         short host name: runner names <HOST_LABEL>-org-N, label wsl-<HOST_LABEL>
#   RUNNER_ORG         GitHub org that owns the runners (required)
#   RUNNER_REG_TOKEN   org registration token (only needed for runners not registered yet)
#   TMP_SIZE           /tmp tmpfs ceiling (default 4G)
#   RUNNER_GROUP       org runner group for new registrations (default: Default)
#   TS_AUTHKEY         optional Tailscale auth key for the first login (else a follow-up item)
#   GHR_COLLECT_BIN    optional local file of ghr-collect-linux-amd64, readable by RUNNER_USER
#                      (first install source, sha256-checked)
set -euo pipefail

PHASE=${1:?usage: runner-host-setup.sh root|runners}
RUNNER_USER=${RUNNER_USER:?}
HOST_LABEL=${HOST_LABEL:?}
RUNNER_ORG=${RUNNER_ORG:?}
[[ $RUNNER_ORG =~ ^[A-Za-z0-9][A-Za-z0-9-]*$ ]] || { echo "bad RUNNER_ORG '$RUNNER_ORG'"; exit 1; }
SLICE=$RUNNER_ORG-runners   # systemd slice prefix: <org>-runners.slice
TMP_SIZE=${TMP_SIZE:-4G}

RUNNER_VERSION=2.338.2
RUNNER_SHA256=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40

# ghr-collect (collector/ of this repo): release asset of tag collector-v<version>
COLLECTOR_VERSION=0.1.1
COLLECTOR_SHA256=9a24b148929a3d803939de7569e3cb871b464e285e2bfe99314adc36f1da590b
COLLECTOR_REPO=githon-llc/ci-runner-host
COLLECTOR_ASSET=ghr-collect-linux-amd64

# Org runner layout (validated with a 24 GB WSL VM):
#   <org>-runners.slice            19G + 2G swap  (all org runners)
#   |- <org>-runners-heavy.slice   12G + 2G swap  org-1  heavy,priority  CPUWeight 200
#   `- <org>-runners-general.slice  9G + 1G swap  org-2  general 6G / org-3 light 3G / org-4 driver 6G
# Why: per-job anon+shmem peaks measured by the collector 2026-11-30..12-01: org-1 heaviest test job 11.5G,
# org-2 gated test job 2.4G, driver 4.1G, driver-android 3.4G, org-3 max 1.4G. The per-host heavy lock keeps
# the org-1 and org-2 test steps apart, so the worst case is 11.5 + 4.1 + 1.4 + ~0.3 = 17.3G of
# the 19G parent; general = 2.4 + 4.1 + 1.4 = 7.9G, hence 9G.
# name  labels           slice    MemoryMax CPUWeight  extra .env
RUNNERS=(
  "1 heavy,priority  heavy   12G 200 VITEST_MAX_WORKERS=16"
  "2 general         general 6G  100 -"
  "3 light           general 3G  100 -"
  "4 driver          general 6G  100 -"
)
# runner ids (first field of RUNNERS): every per-runner loop uses this list
RUNNER_IDS=$(for s in "${RUNNERS[@]}"; do printf '%s ' "${s%% *}"; done)

log() { printf '[%s] %s\n' "$PHASE" "$*"; }

# Unattended: nothing here waits for a person. What still needs one is appended to FOLLOWUPS,
# one item per line, and Install-RunnerHost.ps1 prints the list at the end.
FOLLOWUPS=/var/lib/runner-host/followups.txt
followup() {
  log "follow-up: $*"
  # Recording must never stop the run: the item is already in the log line above.
  if [ "$(id -u)" = 0 ]; then { mkdir -p "${FOLLOWUPS%/*}" && printf '%s\n' "$*" >>"$FOLLOWUPS"; }
  else { sudo -n mkdir -p "${FOLLOWUPS%/*}" && printf '%s\n' "$*" | sudo -n tee -a "$FOLLOWUPS" >/dev/null; }
  fi || log "could not record the follow-up in $FOLLOWUPS"
}

# Tools the CI jobs on these runners call by name. Add tools here when a project needs them.
# Versions match the hosts that were set up by hand.
PNPM_VERSION=9.15.0
OASDIFF_VERSION=1.22.0

apt_repo() {   # list-name keyring-name keyring-url armored deb-line
  local key=/etc/apt/keyrings/$2
  install -d -m755 /etc/apt/keyrings
  if [ "$4" = 1 ]; then curl -fsSL "$3" | gpg --dearmor --yes -o "$key"
  else curl -fsSL -o "$key" "$3"; fi
  chmod 644 "$key"
  printf 'deb [arch=amd64 signed-by=%s] %s\n' "$key" "$5" >"/etc/apt/sources.list.d/$1.list"
}

install_ci_tools() {
  # Add a vendor repo only when its package is missing: once installed, the package (Chrome) or an
  # earlier run owns the source entry, and a second entry with another keyring breaks apt-get update.
  local repos=0
  if ! command -v gh >/dev/null; then
    apt_repo github-cli githubcli-archive-keyring.gpg https://cli.github.com/packages/githubcli-archive-keyring.gpg 0 \
      "https://cli.github.com/packages stable main"; repos=1
  fi
  if ! command -v google-chrome >/dev/null; then
    apt_repo google-chrome google-chrome.gpg https://dl.google.com/linux/linux_signing_key.pub 1 \
      "https://dl.google.com/linux/chrome/deb/ stable main"; repos=1
  fi
  if [ "$repos" = 1 ]; then
    log "gh + google-chrome"
    apt-get update -qq
    apt-get install -y -qq gh google-chrome-stable >/dev/null
  fi

  if [ "$(pnpm -v 2>/dev/null)" != "$PNPM_VERSION" ]; then
    log "pnpm $PNPM_VERSION"; npm i -g -s "pnpm@$PNPM_VERSION"
  fi
  if ! oasdiff --version 2>/dev/null | grep -q "$OASDIFF_VERSION"; then
    log "oasdiff $OASDIFF_VERSION"
    local t; t=$(mktemp -d)
    curl -fsSL -o "$t/o.tgz" \
      "https://github.com/oasdiff/oasdiff/releases/download/v$OASDIFF_VERSION/oasdiff_${OASDIFF_VERSION}_linux_amd64.tar.gz"
    tar -xzf "$t/o.tgz" -C "$t" oasdiff && install -m755 "$t/oasdiff" /usr/local/bin/oasdiff
    rm -f "$t/o.tgz" "$t/oasdiff"; rmdir "$t"
  fi
  local c missing=""
  for c in gh node npm pnpm google-chrome docker oasdiff shellcheck perl jq git curl rsync; do
    command -v "$c" >/dev/null || missing="$missing $c"
  done
  [ -z "$missing" ] || { echo "missing after install:$missing"; exit 1; }
}

# Tailscale with Tailscale SSH on. Needs systemd (tailscaled). The first login uses TS_AUTHKEY when
# given (through a 0600 file, never argv); otherwise `tailscale up` prints a login URL and waits.
setup_tailscale() {
  command -v tailscale >/dev/null || { log "install tailscale"; curl -fsSL https://tailscale.com/install.sh | sh; }
  systemctl enable --now tailscaled.service >/dev/null
  if tailscale status >/dev/null 2>&1; then
    log "tailscale already logged in: turn on SSH"; tailscale set --ssh
  else
    if [ -n "${TS_AUTHKEY:-}" ]; then
      log "tailscale up --ssh as wsl-$HOST_LABEL (auth key)"
      local k; k=$(mktemp); chmod 600 "$k"; printf '%s' "$TS_AUTHKEY" >"$k"
      tailscale up --ssh --hostname="wsl-$HOST_LABEL" --auth-key="file:$k" --timeout=60s \
        || followup "Tailscale login with the auth key failed: in the distro run 'sudo tailscale up --ssh --hostname=wsl-$HOST_LABEL' and approve the printed login URL"
      rm -f "$k"
    else
      # an interactive login would block an unattended run
      followup "Tailscale is not logged in: in the distro run 'sudo tailscale up --ssh --hostname=wsl-$HOST_LABEL' and approve the printed login URL (or re-run with -TailscaleAuthKey)"
    fi
  fi
  log "tailscale: $(tailscale status --self --peers=false 2>/dev/null | head -1)"
}

phase_root() {
  [ "$(id -u)" = 0 ] || { echo "run the root phase as root"; exit 1; }
  export DEBIAN_FRONTEND=noninteractive
  export NEEDRESTART_MODE=l NEEDRESTART_SUSPEND=1   # Ubuntu: needrestart must not prompt or restart services

  log "apt update + upgrade"
  apt-get update -qq
  # -y + confold = `yes | apt upgrade` without hanging on a config-file prompt
  apt-get -y -qq -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold upgrade >/dev/null

  log "packages"
  apt-get install -y -qq curl ca-certificates gnupg git jq python3 perl sudo unzip zip xz-utils \
    build-essential dbus-user-session dbus-x11 rsync lsof shellcheck nodejs npm docker.io >/dev/null
  install_ci_tools

  # Runners of this host already owned by another Linux user: refuse, or --replace would steal
  # their GitHub registrations and leave two sets of services fighting over the same names.
  local other
  other=$(grep -ls "\"agentName\": *\"$HOST_LABEL-org-" /home/*/runners/org-*/.runner 2>/dev/null \
    | grep -v "^/home/$RUNNER_USER/" || true)
  if [ -n "$other" ]; then
    echo "runners for $HOST_LABEL already exist under another user:"; echo "$other"
    echo "re-run with -LinuxUser <that user>, or remove those runners first"; exit 1
  fi

  if ! id "$RUNNER_USER" >/dev/null 2>&1; then
    log "create user $RUNNER_USER"
    useradd -m -s /bin/bash -G sudo "$RUNNER_USER"
  fi
  echo "$RUNNER_USER ALL=(ALL:ALL) NOPASSWD: ALL" >"/etc/sudoers.d/90-$RUNNER_USER"
  chmod 0440 "/etc/sudoers.d/90-$RUNNER_USER"
  usermod -aG docker "$RUNNER_USER"   # oasdiff/docker gates; runners pick it up at their next start

  # wsl.conf: add only what is missing, so a running host is not restarted for nothing.
  # Only a missing systemd=true needs a distro restart; [user] default applies at the next start.
  local changed=0
  touch /etc/wsl.conf
  if ! grep -Eq '^[[:space:]]*systemd[[:space:]]*=[[:space:]]*true[[:space:]]*(#.*)?$' /etc/wsl.conf; then
    cp /etc/wsl.conf "/etc/wsl.conf.bak-$(date +%Y%m%d%H%M%S)"
    if grep -Eq '^[[:space:]]*\[boot\]' /etc/wsl.conf; then sed -i '0,/^[[:space:]]*\[boot\]/{//a systemd=true
}' /etc/wsl.conf
    else printf '\n[boot]\nsystemd=true\n' >>/etc/wsl.conf; fi
    changed=1
  fi
  grep -Eq '^[[:space:]]*\[user\]' /etc/wsl.conf || printf '\n[user]\ndefault=%s\n' "$RUNNER_USER" >>/etc/wsl.conf

  # /tmp is tmpfs (RAM). Size is a ceiling: a runaway writer gets ENOSPC instead of OOM-killing the VM.
  mkdir -p /etc/systemd/system/tmp.mount.d
  printf '[Mount]\nOptions=mode=1777,strictatime,nosuid,nodev,size=%s,nr_inodes=1m\n' "$TMP_SIZE" \
    >/etc/systemd/system/tmp.mount.d/size.conf
  # CI jobs leave temp dirs behind; age them out after 1 day.
  printf 'q /tmp 1777 root root 1d\nq /var/tmp 1777 root root 30d\n' >/etc/tmpfiles.d/tmp.conf

  if [ ! -d /run/systemd/system ]; then
    log "systemd is not PID 1 yet"
    exit 10
  fi
  [ "$changed" = 1 ] && { log "wsl.conf changed"; exit 10; }

  systemctl daemon-reload
  mount -o remount,size="$TMP_SIZE" /tmp 2>/dev/null || true
  systemctl enable --now docker.service >/dev/null 2>&1 || true
  setup_tailscale
  loginctl enable-linger "$RUNNER_USER"
  systemctl start "user@$(id -u "$RUNNER_USER").service"
  log "ok: systemd on, linger on, /tmp $(findmnt -no SIZE /tmp)"
}

# ghr-collect (collector/README.md): one JSONL row per job, for every runner on this host.
# A user service in app.slice, outside the runner slices, so a job's numbers do not include it.
# Install sources, in order; the first one that gives the pinned sha256 wins:
#   1. the local file $GHR_COLLECT_BIN   2. anonymous release download (needs a public repo)
#   3. gh release download, when gh is logged in
# No source: one follow-up that names why each source failed; the unit and any running collector
# stay as they are. The service is restarted only when its binary or unit changed, or when it
# still runs a replaced binary (an earlier run stopped between the install and the restart).
# Called with errexit off (`install_collector ... || followup`), so every step checks itself.
install_collector() {   # unit-dir cache-dir
  local U=$1 cache=$2 bin=$HOME/.local/bin/ghr-collect unit=ghr-collect.service
  local tag=collector-v$COLLECTOR_VERSION changed=0 reload=0 tmp="" src="" why="" rc pid exe
  sha_ok() { echo "$COLLECTOR_SHA256  $1" | sha256sum -c --quiet >/dev/null 2>&1; }
  # the temp file goes on every return; a run killed by a signal leaves it for the sweep below
  trap 'rm -f "${tmp:-}"; trap - RETURN' RETURN

  if sha_ok "$bin"; then
    log "ghr-collect $COLLECTOR_VERSION already installed"
  else
    mkdir -p "$cache" "${bin%/*}" || return 1
    rm -f "$cache"/ghr-collect.??????   # left by an interrupted run
    tmp=$(mktemp "$cache/ghr-collect.XXXXXX") || return 1
    if [ -z "${GHR_COLLECT_BIN:-}" ]; then why="GHR_COLLECT_BIN not set"
    elif [ ! -r "$GHR_COLLECT_BIN" ]; then why="GHR_COLLECT_BIN=$GHR_COLLECT_BIN missing or not readable by $USER"
    elif ! cp -- "$GHR_COLLECT_BIN" "$tmp" 2>/dev/null; then why="GHR_COLLECT_BIN=$GHR_COLLECT_BIN could not be copied"
    elif ! sha_ok "$tmp"; then why="GHR_COLLECT_BIN=$GHR_COLLECT_BIN set but sha256 differs"
    else src="GHR_COLLECT_BIN ($GHR_COLLECT_BIN)"; fi
    [ -n "$src" ] || log "ghr-collect: $why"
    if [ -z "$src" ]; then
      rc=0; curl -fsSL --connect-timeout 10 --max-time 300 -o "$tmp" \
        "https://github.com/$COLLECTOR_REPO/releases/download/$tag/$COLLECTOR_ASSET" 2>/dev/null || rc=$?
      if [ "$rc" != 0 ]; then why="$why; anonymous download failed (curl exit $rc, repo private?)"
      elif ! sha_ok "$tmp"; then why="$why; anonymous download sha256 differs"
      else src="anonymous download"; fi
      [ -n "$src" ] || log "ghr-collect: ${why##*; }"
    fi
    if [ -z "$src" ]; then
      rc=0
      if ! command -v gh >/dev/null; then why="$why; gh not installed"
      elif ! timeout 300 gh auth status >/dev/null 2>&1; then why="$why; gh not logged in (or gh auth status timed out)"
      elif timeout 300 gh release download "$tag" -R "$COLLECTOR_REPO" -p "$COLLECTOR_ASSET" -O "$tmp" --clobber \
        >/dev/null 2>&1; rc=$?; [ "$rc" != 0 ]; then why="$why; gh release download failed (exit $rc, 124 = timeout)"
      elif ! sha_ok "$tmp"; then why="$why; gh release download sha256 differs"
      else src="gh release download"; fi
      [ -n "$src" ] || log "ghr-collect: ${why##*; }"
    fi
    if [ -z "$src" ]; then
      followup "ghr-collect $COLLECTOR_VERSION is not installed ($why): on a machine with access run 'gh release download $tag -R $COLLECTOR_REPO -p $COLLECTOR_ASSET', copy the file to this host, as $RUNNER_USER run 'install -D -m 755 <file> $bin', then re-run the script (it checks the sha256)"
      return 0
    fi
    # rename, not copy over: a running collector keeps its old file until the restart below
    if ! chmod 755 "$tmp" || ! mv -f "$tmp" "$bin"; then log "ghr-collect: cannot write $bin"; return 1; fi
    log "ghr-collect $COLLECTOR_VERSION installed from $src"; changed=1
  fi

  # no --out: rows go to the default $XDG_STATE_HOME/ghr-collect/YYYY-MM.jsonl (~/.local/state).
  # GOMEMLIMIT keeps the Go heap under MemoryMax; no swap, so a leak ends in an OOM kill + restart.
  local body="[Unit]
Description=ghr-collect: per-job resource usage of the GitHub Actions runners on this host

[Service]
ExecStart=$bin
Environment=GOMEMLIMIT=48MiB
Slice=app.slice
MemoryMax=64M
MemorySwapMax=0
CPUWeight=20
Restart=always
RestartSec=10

[Install]
WantedBy=default.target"
  if differs "$U/$unit" "$body"; then
    printf '%s\n' "$body" >"$U/$unit" || return 1
    log "wrote $U/$unit"; changed=1; reload=1
  fi
  if ! systemctl --user is-enabled --quiet "$unit" 2>/dev/null; then
    systemctl --user enable --no-reload "$unit" >/dev/null 2>&1 || return 1
    reload=1
  fi
  # the unit file on disk differs from what the manager loaded (an earlier run stopped early)
  [ "$(systemctl --user show -p NeedDaemonReload --value "$unit" 2>/dev/null)" != yes ] || reload=1
  if [ "$reload" = 1 ]; then systemctl --user daemon-reload || return 1; fi
  # still running a replaced binary (an earlier run stopped between the install and the restart)
  pid=$(systemctl --user show -p MainPID --value "$unit" 2>/dev/null)
  if [ -n "$pid" ] && [ "$pid" != 0 ]; then
    exe=$(readlink "/proc/$pid/exe" 2>/dev/null)
    if [[ $exe == *" (deleted)" ]]; then log "ghr-collect: PID $pid runs a replaced binary"; changed=1; fi
  fi
  if ! systemctl --user is-active --quiet "$unit"; then
    systemctl --user start "$unit" || return 1
    log "$unit started"
  elif [ "$changed" = 1 ]; then
    # the collector restart writes collector_stop/collector_start; the runners are not touched
    systemctl --user restart "$unit" || return 1
    log "$unit restarted for its new binary or unit"
  else
    log "$unit unchanged: not restarted"
  fi
}

phase_runners() {
  if [ "$(id -u)" = 0 ]; then
    # re-enter as the runner user with a clean login environment; keep only our inputs
    # -w passes our inputs through the environment, so the token never appears in a command line
    export RUNNER_REG_TOKEN=${RUNNER_REG_TOKEN:-}
    export RUNNER_GROUP=${RUNNER_GROUP:-Default}
    # absolute, because runuser -l starts in the runner user's home
    [ -z "${GHR_COLLECT_BIN:-}" ] || GHR_COLLECT_BIN=$(readlink -f -- "$GHR_COLLECT_BIN" || printf '%s' "$GHR_COLLECT_BIN")
    export GHR_COLLECT_BIN=${GHR_COLLECT_BIN:-}
    exec runuser -l "$RUNNER_USER" -w RUNNER_USER,HOST_LABEL,RUNNER_ORG,RUNNER_REG_TOKEN,RUNNER_GROUP,GHR_COLLECT_BIN \
      -c "bash $(printf %q "$(readlink -f "$0")") runners"
  fi
  [ "$USER" = "$RUNNER_USER" ] || { echo "expected user $RUNNER_USER, got $USER"; exit 1; }
  export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus

  local R=$HOME/runners U=$HOME/.config/systemd/user
  local TARBALL=$R/.cache/actions-runner-linux-x64-$RUNNER_VERSION.tar.gz
  mkdir -p "$R/.cache" "$U"

  if ! { [ -f "$TARBALL" ] && echo "$RUNNER_SHA256  $TARBALL" | sha256sum -c --quiet >/dev/null 2>&1; }; then
    log "download runner $RUNNER_VERSION"
    curl -fsSL -o "$TARBALL" \
      "https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-x64-$RUNNER_VERSION.tar.gz"
    echo "$RUNNER_SHA256  $TARBALL" | sha256sum -c --quiet
  fi

  busy() { pgrep -f "$R/org-$1/bin.*/Runner.Worker" >/dev/null; }
  differs() { [ "$(cat "$1" 2>/dev/null)" != "$2" ]; }
  # Writing a limit and reloading applies it to a running cgroup at once (a lower MemoryMax
  # can OOM-kill a live job), so files that belong to a busy runner are never touched.
  local any_busy=0 RELOAD=0 fail=0 n
  for n in $RUNNER_IDS; do busy "$n" && any_busy=1; done

  # slices are shared by all runners: change them only when no runner is busy
  local f body
  for f in "$SLICE.slice|[Slice]
MemoryMax=19G
MemorySwapMax=2G" "$SLICE-heavy.slice|[Slice]
MemoryMax=12G
MemorySwapMax=2G" "$SLICE-general.slice|[Slice]
MemoryMax=9G
MemorySwapMax=1G"; do
    body=${f#*|}; f=$U/${f%%|*}
    differs "$f" "$body" || continue
    if [ "$any_busy" = 1 ]; then followup "$(basename "$f") needs an update but a runner is running a job: re-run the script when all runners are idle"
    else printf '%s\n' "$body" >"$f"; RELOAD=1; fi
  done

  # Host health check that every runner runs before each job (ACTIONS_RUNNER_HOOK_JOB_STARTED).
  # A broken host fails the job in its first seconds with the reason, instead of as a timeout
  # with empty stderr minutes later (lost tailscale routes made every DNS lookup
  # wait 5 s, and a local migration step ran past a 180 s timeout).
  # The runner reads the file at each job start, so a content change needs no restart.
  local hook=$R/job-started.sh
  local hookbody='#!/bin/bash
# Generated by runner-host-setup.sh. Runs before every job on this host.
fail=0
probe() { # name limit_ms getent-database
  # A lost route makes every lookup slow, so three slow tries in a row fail the job.
  # One slow try is a short network stall (all resolvers stall ~4 s together on some hosts): retry.
  local n s rc t
  for n in 1 2 3; do
    s=$(date +%s%N); timeout 15 getent "$3" "$1" >/dev/null 2>&1; rc=$?
    t=$(( ($(date +%s%N) - s) / 1000000 ))
    if [ "$rc" = 0 ] && [ "$t" -le "$2" ]; then return 0; fi
    sleep 1
  done
  echo "::error::host health: resolving $1 took ${t} ms (exit $rc, limit $2 ms, 3 tries). DNS on this host is broken. Check: ip route get 100.100.100.100 must use tailscale0; fix: sudo systemctl restart tailscaled"
  fail=1
}
probe localhost 1000 hosts
probe github.com 3000 ahosts
for dir in "$HOME" /tmp; do
  f=$dir/.runner-health.$$
  if : >"$f" 2>/dev/null; then rm -f "$f"
  else echo "::error::host health: cannot write to $dir (read-only file system?)"; fail=1; fi
done
[ "$fail" = 0 ] && echo "host health: ok"
exit $fail'
  if differs "$hook" "$hookbody"; then printf '%s\n' "$hookbody" >"$hook"; chmod +x "$hook"; log "wrote $hook"; fi

  local spec labels slice mem weight extra d unit name cur
  local -A CHANGED=()
  for spec in "${RUNNERS[@]}"; do
    read -r n labels slice mem weight extra <<<"$spec"
    d=$R/org-$n
    unit=actions.runner.$RUNNER_ORG-org-$n.service
    name=$HOST_LABEL-org-$n

    cur=""
    [ -f "$d/.runner" ] && cur=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1],encoding="utf-8-sig"))["agentName"])' "$d/.runner")
    if [ "$cur" = "$name" ]; then
      log "$name already registered"
    else
      [ -z "$cur" ] || { echo "$d is registered as '$cur', not '$name'. Remove it on GitHub and delete $d first."; exit 1; }
      if [ -z "${RUNNER_REG_TOKEN:-}" ]; then
        followup "$name is not registered (no registration token): get one with 'gh api -X POST orgs/$RUNNER_ORG/actions/runners/registration-token --jq .token' and re-run the script with -RegistrationToken"
        continue
      fi
      mkdir -p "$d"
      [ -x "$d/config.sh" ] || tar xzf "$TARBALL" -C "$d"
      # once per host: it probes libicu80, 79, ... down to the distro's version and prints an
      # error for every miss, so its output is shown only when it fails
      if [ ! -f "$R/.deps-ok" ]; then
        log "runner dependencies"
        local out
        out=$(sudo -n env DEBIAN_FRONTEND=noninteractive "$d/bin/installdependencies.sh" </dev/null 2>&1) \
          || { echo "$out"; echo "installdependencies.sh failed"; exit 1; }
        touch "$R/.deps-ok"
      fi
      # The runner reads ACTIONS_RUNNER_INPUT_<OPTION> from the environment: the token stays out of argv.
      # --replace takes over a GitHub registration with the same name (re-deploying a host).
      (cd "$d" && ACTIONS_RUNNER_INPUT_TOKEN=$RUNNER_REG_TOKEN ./config.sh --unattended --replace \
        --runnergroup "${RUNNER_GROUP:-Default}" --url "https://github.com/$RUNNER_ORG" --name "$name" --labels "wsl,wsl-$HOST_LABEL,$labels" --work _work)
    fi
    [ -f "$d/runsvc.sh" ] || cp "$d/bin/runsvc.sh" "$d/runsvc.sh"
    chmod +x "$d/runsvc.sh"

    local envbody="LANG=en_US.UTF-8"$'\n'"ACTIONS_RUNNER_HOOK_JOB_STARTED=$hook"
    [ "$extra" = - ] || envbody+=$'\n'"$extra"
    local -a files=(
      "$d/.env|$envbody"
      "$U/$unit|[Unit]
Description=GitHub Actions Runner ($RUNNER_ORG, $name)
After=network-online.target

[Service]
ExecStart=$d/runsvc.sh
WorkingDirectory=$d
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=5min
Restart=always
RestartSec=10

[Install]
WantedBy=default.target"
      "$U/$unit.d/slice.conf|[Service]
Slice=$SLICE-$slice.slice"
      "$U/$unit.d/limits.conf|[Service]
MemoryMax=$mem
CPUWeight=$weight"
      # A cgroup OOM kill fails the job, not the whole runner service.
      "$U/$unit.d/oom.conf|[Service]
OOMPolicy=continue"
    )
    local pending=0 entry
    for entry in "${files[@]}"; do differs "${entry%%|*}" "${entry#*|}" && pending=1; done
    [ "$pending" = 1 ] || continue
    if busy "$n"; then
      followup "$name was running a job, so its new config was not written: re-run the script when it is idle"
      continue
    fi
    mkdir -p "$U/$unit.d"
    for entry in "${files[@]}"; do
      differs "${entry%%|*}" "${entry#*|}" && printf '%s\n' "${entry#*|}" >"${entry%%|*}"
    done
    CHANGED[$n]=1; RELOAD=1
  done

  # enable before the reload, so the manager sees the final unit state before any start
  for n in $RUNNER_IDS; do
    unit=actions.runner.$RUNNER_ORG-org-$n.service
    [ -f "$U/$unit" ] || continue   # not registered (no token): already a follow-up
    systemctl --user is-enabled --quiet "$unit" 2>/dev/null || { systemctl --user enable --no-reload "$unit" >/dev/null 2>&1; RELOAD=1; }
  done
  [ "$RELOAD" = 1 ] && systemctl --user daemon-reload
  for n in $RUNNER_IDS; do
    unit=actions.runner.$RUNNER_ORG-org-$n.service
    [ -f "$U/$unit" ] || continue   # not registered (no token): already a follow-up
    if ! systemctl --user is-active --quiet "$unit"; then
      systemctl --user start "$unit"; log "$unit started"
    elif [ -n "${CHANGED[$n]:-}" ] && ! busy "$n"; then
      # only a runner whose config changed is restarted, and only while it is idle
      systemctl --user restart "$unit"; log "$unit restarted for new config"
    fi
  done
  # after the runners: the collector never holds up or fails the runner setup
  install_collector "$U" "$R/.cache" \
    || followup "ghr-collect setup did not finish (see the [runners] log above): fix it and re-run the script"
  sleep 3
  for n in $RUNNER_IDS; do
    unit=actions.runner.$RUNNER_ORG-org-$n.service
    [ -f "$U/$unit" ] || continue   # not registered (no token): already a follow-up
    if systemctl --user is-active --quiet "$unit"; then
      log "$unit active $(systemctl --user show "$unit" -p Slice -p MemoryMax -p CPUWeight | tr '\n' ' ')"
    else
      log "$unit NOT active"; journalctl --user -u "$unit" -n 15 --no-pager || true; fail=1
      followup "$unit did not start: in the distro, as $RUNNER_USER, run 'journalctl --user -u $unit -n 50' to see why"
    fi
  done
  if [ -f "$U/ghr-collect.service" ]; then
    if systemctl --user is-active --quiet ghr-collect.service; then
      log "ghr-collect.service active $(systemctl --user show ghr-collect.service -p MainPID -p ControlGroup | tr '\n' ' ')"
    else
      log "ghr-collect.service NOT active"; journalctl --user -u ghr-collect.service -n 15 --no-pager || true
      followup "ghr-collect.service did not start: in the distro, as $RUNNER_USER, run 'journalctl --user -u ghr-collect.service -n 50' to see why"
    fi
  fi
  return $fail
}

case $PHASE in
  root) phase_root ;;
  runners) phase_runners ;;
  *) echo "unknown phase $PHASE"; exit 2 ;;
esac

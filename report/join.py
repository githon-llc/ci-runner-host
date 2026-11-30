#!/usr/bin/env python3
"""Join ghr-collect JSONL with GitHub API job data; write a CSV and a summary.

Usage: report/join.py [--data DIR] [--cache DIR] [--csv FILE] [--md FILE]

Input : DIR/<alias>/*.jsonl (made by pull.sh).
Join  : (repo, check_run_id) -> `gh api repos/<repo>/actions/jobs/<id>`.
Rules : a null stays null. It is never counted as 0 in any aggregate, and every
        statistic prints the n it used.
Python 3 standard library plus the `gh` CLI only.
"""
import argparse
import csv
import datetime
import glob
import json
import math
import os
import re
import subprocess
import sys

POOLS = ("heavy", "general", "light")
# Fallback only, used when the API job has no pool label: runner name host-a-org-N.
NAME_POOL = {"1": "heavy", "2": "general", "3": "light"}
UNKNOWN = "(unknown)"
RANK = {"complete": 0, "partial": 1, "unsupported": 2}
REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
ID_RE = re.compile(r"^[0-9]+$")

COLUMNS = [
    "host", "runner", "pool", "repo", "run_id", "check_run_id", "job_name",
    "conclusion", "status", "reasons", "start", "queue_s", "run_s",
    "collector_run_s", "mem_anon_shmem_peak_bytes", "swap_peak_bytes",
    "mem_limit_bytes", "cpu_s", "psi_mem_some_s", "psi_mem_full_s",
    "psi_cpu_some_s", "events_max", "events_oom", "events_oom_kill",
    "limit_hit", "api",
]


def parse_ts(s):
    if not isinstance(s, str) or not s:
        return None
    try:
        t = datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
    except ValueError:
        return None
    if t.tzinfo is None:
        t = t.replace(tzinfo=datetime.timezone.utc)
    return t


def diff_s(a, b):
    """b - a in seconds, or None when either side is missing."""
    if a is None or b is None:
        return None
    return (b - a).total_seconds()


def num(x):
    if isinstance(x, bool) or not isinstance(x, (int, float)):
        return None
    return x


def read_pulled(path):
    """(pulled_at datetime, collector_active bool) from _pulled.json, or None."""
    try:
        with open(path, encoding="utf-8") as f:
            d = json.load(f)
        t = parse_ts(d.get("pulled_at"))
        if t is None:
            return None
        return (t, d.get("collector") == "active")
    except (OSError, ValueError, AttributeError):
        return None


def read_rows(data_dir):
    """Return (rows, bad_line_count, pulled). Rows from all files, in file order.

    pulled maps host -> (pulled_at, collector_active) from the alias directory's
    _pulled.json; a host without that file is absent.
    """
    rows, bad, pulled = [], 0, {}
    for adir in sorted(glob.glob(os.path.join(data_dir, "*", ""))):
        info = read_pulled(os.path.join(adir, "_pulled.json"))
        hosts = set()
        for path in sorted(glob.glob(os.path.join(adir, "*.jsonl"))):
            with open(path, encoding="utf-8", errors="replace") as f:
                for line in f:
                    line = line.strip()
                    if not line:
                        continue
                    try:
                        r = json.loads(line)
                    except ValueError:
                        bad += 1
                        continue
                    if not isinstance(r, dict) or r.get("v") != 1 or not r.get("host"):
                        bad += 1
                        continue
                    rows.append(r)
                    hosts.add(r["host"])
        if info is not None:
            for h in hosts:
                pulled[h] = info
    return rows, bad, pulled


# --- observed window -------------------------------------------------------

def segments_for(rows, pulled=None):
    """Covered time segments of one host: [(start, end)] as datetimes."""
    return segments_basis(rows, pulled)[0]


def segments_basis(rows, pulled=None):
    """Return (segments, basis) for one host.

    A segment opens at collector_start. It closes at the next collector_stop.
    With no stop before the next start (crash, kill -9) it closes at the last
    sign of life: the latest job `end` inside it. Time between segments is a
    gap: no coverage, so it is not in any denominator, and a job that ran in a
    gap is not counted as busy there.

    The last segment may have no stop (collector still running). pulled is
    (pull time, collector active at pull) from pull.sh:
      active at pull -> it ends at the pull time        basis "pull time"
      not active     -> it ends at the last line         basis "last line"
      no pull info   -> it ends at the last job end      basis "last job end"
    A last segment closed by a stop has basis "stop"; no segment: "none".
    """
    ctrl, evidence = [], []
    for r in rows:
        if r.get("type") in ("collector_start", "collector_stop"):
            t = parse_ts(r.get("time"))
            if t is not None:
                ctrl.append((t, r["type"]))
                evidence.append(t)
        elif r.get("type") == "job":
            e = parse_ts(r.get("end"))
            if e is not None:
                evidence.append(e)
    ctrl.sort(key=lambda x: x[0])
    segs, open_at = [], None
    for t, kind in ctrl:
        if kind == "collector_start":
            if open_at is not None:
                last = [e for e in evidence if open_at <= e < t]
                segs.append((open_at, max([open_at] + last)))
            open_at = t
        elif open_at is not None:
            segs.append((open_at, t))
            open_at = None
    if open_at is None:
        return segs, ("stop" if segs else "none")
    last = [e for e in evidence if e >= open_at]
    end, basis = max([open_at] + last), "last job end"
    if pulled is not None:
        basis = "last line"
        if pulled[1]:
            end, basis = max(end, pulled[0]), "pull time"
    segs.append((open_at, end))
    return segs, basis


def job_interval(job, segs):
    """(start, end) of a job as datetimes, or None when it cannot be placed.

    A job row with end null was cut by a collector stop: it ran until the end
    of the first segment that closes after its start.
    """
    s = parse_ts(job.get("start"))
    if s is None or not segs:
        return None
    e = parse_ts(job.get("end"))
    if e is None:
        later = [b for _, b in segs if b > s]
        if not later:
            return None
        e = min(later)
    return (s, e) if e > s else None


def busy_seconds(intervals, segs):
    """Union of the intervals, clipped to the covered segments, in seconds."""
    clipped = []
    for s, e in intervals:
        for a, b in segs:
            lo, hi = max(s, a), min(e, b)
            if hi > lo:
                clipped.append((lo, hi))
    clipped.sort()
    total, cur = 0.0, None
    for lo, hi in clipped:
        if cur is None or lo > cur[1]:
            if cur is not None:
                total += (cur[1] - cur[0]).total_seconds()
            cur = [lo, hi]
        elif hi > cur[1]:
            cur[1] = hi
    if cur is not None:
        total += (cur[1] - cur[0]).total_seconds()
    return total


# --- GitHub API ------------------------------------------------------------

def gh_fetch(repo, job_id):
    p = subprocess.run(
        ["gh", "api", "repos/%s/actions/jobs/%s" % (repo, job_id)],
        capture_output=True, text=True, timeout=60,
    )
    if p.returncode != 0:
        raise LookupError((p.stderr or p.stdout).strip()[:200] or "gh failed")
    return json.loads(p.stdout)


def lookup(repo, job_id, cache_dir, fetch):
    """Return (api_dict, 'cache'|'api'). Raise on failure.

    Only a completed job is cached: a running job changes.
    """
    if not REPO_RE.match(repo) or any(p in (".", "..") for p in repo.split("/")):
        raise ValueError("invalid repo %r" % repo)
    if not ID_RE.match(job_id):
        raise ValueError("invalid id %r" % job_id)
    path = os.path.join(cache_dir, repo.replace("/", "__"), job_id + ".json")
    if os.path.exists(path):
        try:
            with open(path, encoding="utf-8") as f:
                d = json.load(f)
            if isinstance(d, dict):
                return d, "cache"
        except ValueError:
            pass  # damaged cache file: fetch again
    d = fetch(repo, job_id)
    if not isinstance(d, dict):
        raise ValueError("API answer is not an object")
    if d.get("status") == "completed":
        os.makedirs(os.path.dirname(path), exist_ok=True)
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(d, f)
        os.replace(tmp, path)
    return d, "api"


# --- rows ------------------------------------------------------------------

def pool_from_labels(labels):
    if isinstance(labels, list):
        for p in POOLS:
            if p in labels:
                return p
    return None


def pool_from_name(name):
    m = re.search(r"-org-([0-9]+)$", name or "")
    return NAME_POOL.get(m.group(1)) if m else None


def event_summary(events):
    """(max, oom, oom_kill, hit): per key, the max over cgroup layers.

    A key is None when any layer's value for it is unreadable, unless a known
    layer already shows more than 0 (then that known max is a true lower bound
    and hit is certain). hit is True/False/None; None = unknown, never "no hit".
    """
    keys = ("max", "oom", "oom_kill")
    if not isinstance(events, dict) or not events:
        return None, None, None, None
    vals = {k: [] for k in keys}
    unknown = {k: False for k in keys}
    for v in events.values():
        for k in keys:
            x = num(v.get(k)) if isinstance(v, dict) else None
            if x is None:
                unknown[k] = True
            else:
                vals[k].append(x)
    top = []
    for k in keys:
        m = max(vals[k]) if vals[k] else None
        top.append(m if m is not None and (m > 0 or not unknown[k]) else None)
    if any(x > 0 for k in keys for x in vals[k]):
        hit = True
    elif any(unknown.values()) or all(t is None for t in top):
        hit = None
    else:
        hit = False
    return top[0], top[1], top[2], hit


def build_row(job, api, api_status):
    api = api or {}
    pool = pool_from_labels(api.get("labels")) or pool_from_name(
        job.get("runner_name") or api.get("runner_name")
    )
    cu, cs = num(job.get("cpu_user_s")), num(job.get("cpu_sys_s"))
    ev = event_summary(job.get("events"))
    created = parse_ts(api.get("created_at"))
    started = parse_ts(api.get("started_at"))
    done = parse_ts(api.get("completed_at"))
    return {
        "host": job.get("host"),
        "runner": job.get("runner_name") or api.get("runner_name"),
        "pool": pool,
        "repo": job.get("repo"),
        "run_id": job.get("run_id"),
        "check_run_id": job.get("check_run_id"),
        "job_name": job.get("job_name"),
        "conclusion": api.get("conclusion"),
        "status": job.get("status"),
        "reasons": ";".join(job.get("reasons") or []),
        "start": job.get("start"),
        "queue_s": diff_s(created, started),
        "run_s": diff_s(started, done),
        "collector_run_s": diff_s(parse_ts(job.get("start")), parse_ts(job.get("end"))),
        "mem_anon_shmem_peak_bytes": num(job.get("mem_anon_shmem_peak_bytes")),
        "swap_peak_bytes": num(job.get("swap_peak_bytes")),
        "mem_limit_bytes": num(job.get("mem_limit_bytes")),
        "cpu_s": None if cu is None or cs is None else cu + cs,
        "psi_mem_some_s": num(job.get("psi_mem_some_s")),
        "psi_mem_full_s": num(job.get("psi_mem_full_s")),
        "psi_cpu_some_s": num(job.get("psi_cpu_some_s")),
        "events_max": ev[0],
        "events_oom": ev[1],
        "events_oom_kill": ev[2],
        "limit_hit": ev[3],
        "api": api_status,
    }


def dedupe(jobs):
    """One row per (host, repo, check_run_id): prefer complete, then an end time.

    A job cut by a collector restart can appear twice (partial, then
    left_censored). Rows without an id are never merged.
    """
    keep, order, dropped = {}, [], 0
    for j in jobs:
        if not j.get("check_run_id") or not j.get("repo"):
            order.append(j)
            continue
        k = (j["host"], j["repo"], j["check_run_id"])
        score = (RANK.get(j.get("status"), 3), 0 if j.get("end") else 1)
        if k not in keep:
            keep[k] = (score, len(order))
            order.append(j)
        else:
            dropped += 1
            if score < keep[k][0]:
                order[keep[k][1]] = j
                keep[k] = (score, keep[k][1])
    return order, dropped


class Result:
    pass


def run(data_dir, cache_dir, fetch=gh_fetch):
    rows, bad, pulled = read_rows(data_dir)
    res = Result()
    res.bad_lines = bad
    by_host = {}
    for r in rows:
        by_host.setdefault(r["host"], []).append(r)
    res.segments, res.basis = {}, {}
    for h, rs in by_host.items():
        res.segments[h], res.basis[h] = segments_basis(rs, pulled.get(h))
    raw_jobs = [r for r in rows if r.get("type") == "job"]
    res.job_rows = len(raw_jobs)
    res.null_check_run_id = sum(1 for j in raw_jobs if not j.get("check_run_id"))
    res.null_repo = sum(1 for j in raw_jobs if j.get("check_run_id") and not j.get("repo"))
    jobs, res.duplicates = dedupe(raw_jobs)
    res.not_complete = sum(1 for j in jobs if j.get("status") != "complete")

    res.lookups = {"api": 0, "cache": 0, "failed": 0}
    res.failures = []
    out = []
    for j in jobs:
        api, status = None, "skipped"
        if j.get("check_run_id") and j.get("repo"):
            try:
                api, status = lookup(j["repo"], j["check_run_id"], cache_dir, fetch)
                res.lookups[status] += 1
            except (LookupError, OSError, ValueError, subprocess.SubprocessError) as e:
                api, status = None, "failed"
                res.lookups["failed"] += 1
                res.failures.append("%s/%s: %s" % (j["repo"], j["check_run_id"], e))
        out.append(build_row(j, api, status))
    res.rows = out

    # Busy time comes from the merged rows, with the runner and pool that
    # build_row resolved (collector name, else API name; API label, else name).
    covered = {h: sum((b - a).total_seconds() for a, b in s) for h, s in res.segments.items()}
    res.covered = covered
    res.unplaced = 0       # no segment to place the row in: busy unknown
    res.unattributed = 0   # runner unknown: counted in the runner group only
    iv_runner, iv_pool = {}, {}
    for j, row in zip(jobs, out):
        iv = job_interval(j, res.segments.get(j["host"], []))
        if iv is None:
            res.unplaced += 1
            continue
        name = row["runner"] or UNKNOWN
        pool = row["pool"] or UNKNOWN
        if name == UNKNOWN:
            res.unattributed += 1
        iv_runner.setdefault((j["host"], name), []).append(iv)
        iv_pool.setdefault((j["host"], name, pool), []).append(iv)

    runners = set((r["host"], r["runner"] or UNKNOWN) for r in out)
    for r in rows:
        if r.get("type") == "collector_start":
            for x in r.get("runners") or []:
                if isinstance(x, dict) and x.get("runner_name"):
                    runners.add((r["host"], x["runner_name"]))
    # busy is None (unknown) when the host has no covered time.
    res.busy_runner = {}
    for h, name in runners:
        if covered.get(h, 0.0) > 0:
            res.busy_runner[(h, name)] = busy_seconds(
                iv_runner.get((h, name), []), res.segments[h])
        else:
            res.busy_runner[(h, name)] = None
    # Pool capacity: each (host, runner) once per pool, only runners with a
    # name and a window. A pool lists a runner that ran one of its jobs, or
    # whose name maps to it.
    members = {}
    for h, name, pool in iv_pool:
        if name != UNKNOWN:
            members.setdefault(pool, set()).add((h, name))
    for h, name in runners:
        p = pool_from_name(name)
        if p:
            members.setdefault(p, set()).add((h, name))
    res.pool_capacity, res.busy_pool, res.pool_basis = {}, {}, {}
    for pool, ms in members.items():
        ms = [m for m in ms if covered.get(m[0], 0.0) > 0]
        if not ms:
            continue
        res.pool_basis[pool] = "/".join(sorted(set(res.basis[h] for h, _ in ms)))
        res.pool_capacity[pool] = sum(covered[h] for h, _ in ms)
        res.busy_pool[pool] = sum(
            busy_seconds(iv_pool.get((h, n, pool), []), res.segments[h]) for h, n in ms)
    return res


# --- statistics and output -------------------------------------------------

def pctl(sorted_vals, p):
    """Nearest-rank percentile of a sorted, non-empty list."""
    k = max(int(math.ceil(p / 100.0 * len(sorted_vals))), 1)
    return sorted_vals[k - 1]


def stats(values):
    """n, p50, p95, max over the non-null values only."""
    v = sorted(x for x in values if x is not None)
    if not v:
        return {"n": 0, "p50": None, "p95": None, "max": None}
    return {"n": len(v), "p50": pctl(v, 50), "p95": pctl(v, 95), "max": v[-1]}


def fmt(x, nd=2):
    return "-" if x is None else ("%.*f" % (nd, x))


def groups(rows):
    """Pool groups first, then runner groups: [(label, kind, key, rows)].

    A runner key is (host, name); the label shows @host only when two hosts
    use the same runner name.
    """
    out = []
    d = {}
    for r in rows:
        d.setdefault(r["pool"] or UNKNOWN, []).append(r)
    out += [("pool:%s" % k, "pool", k, d[k]) for k in sorted(d)]
    d = {}
    for r in rows:
        d.setdefault((r["host"], r["runner"] or UNKNOWN), []).append(r)
    count = {}
    for _, name in d:
        count[name] = count.get(name, 0) + 1
    for k in sorted(d):
        label = "runner:%s" % k[1] if count[k[1]] == 1 else "runner:%s@%s" % (k[1], k[0])
        out.append((label, "runner", k, d[k]))
    return out


def render_markdown(res):
    L = []
    L.append("# ghr-collect report\n")
    L.append("## Data accounting\n")
    L.append("- job rows read: %d (duplicates merged: %d, unparseable lines: %d)"
             % (res.job_rows, res.duplicates, res.bad_lines))
    L.append("- rows with null check_run_id (not joined): %d" % res.null_check_run_id)
    L.append("- rows with check_run_id but null repo (not joined): %d" % res.null_repo)
    L.append("- merged rows with status != complete: %d (kept; their null resource values stay null)"
             % res.not_complete)
    L.append("- API lookups: %d fetched, %d from cache, %d failed"
             % (res.lookups["api"], res.lookups["cache"], res.lookups["failed"]))
    for f in res.failures[:10]:
        L.append("  - failed: %s" % f)
    L.append("- rows not placed in time (host has no covered segment, bad start, or cut and no later segment): %d"
             % res.unplaced)
    L.append("- placed rows with unknown runner (in the runner group only, not in pool busy): %d"
             % res.unattributed)
    L.append("")
    L.append("Window per host = covered segments: collector_start to collector_stop. Time between")
    L.append("a stop and the next start (or after a crash, from the last job end to the next")
    L.append("start) is a gap: it is left out of the window and of busy time. A segment with no")
    L.append("stop ends at the pull time if the collector was active at pull (_pulled.json),")
    L.append("else at the last line; with no _pulled.json it ends at the last job end, so an")
    L.append("idle tail is missing and busy % is too high. Statistics skip nulls; n is the count used.\n")
    L.append("| host | segments | covered_s | window end |")
    L.append("|---|---|---|---|")
    for h in sorted(res.segments):
        L.append("| %s | %d | %s | %s |" % (
            h, len(res.segments[h]), fmt(res.covered[h], 0), res.basis[h]))
    L.append("")

    gs = groups(res.rows)
    L.append("## Overview\n")
    L.append("| group | jobs | complete | other | limit hit (hit/known) | busy_s | window_s | busy % | window end |")
    L.append("|---|---|---|---|---|---|---|---|---|")
    for label, kind, key, rs in gs:
        done = sum(1 for r in rs if r["status"] == "complete")
        known = [r for r in rs if r["limit_hit"] is not None]
        hits = sum(1 for r in known if r["limit_hit"])
        busy = win = None
        basis = "-"
        if kind == "runner":
            busy = res.busy_runner.get(key)
            if key[1] != UNKNOWN and res.covered.get(key[0], 0.0) > 0:
                win = res.covered[key[0]]
            basis = res.basis[key[0]]
        elif key in res.busy_pool:
            busy, win, basis = res.busy_pool[key], res.pool_capacity[key], res.pool_basis[key]
        pct = None if busy is None or not win else 100.0 * busy / win
        L.append("| %s | %d | %d | %d | %d/%d | %s | %s | %s | %s |" % (
            label, len(rs), done, len(rs) - done, hits, len(known),
            fmt(busy, 0), fmt(win, 0), fmt(pct, 1), basis))
    L.append("")
    L.append("Pool busy % = busy_s / sum of the window of each runner that ran a job in")
    L.append("that pool (or whose name maps to it). A runner serving two pools is in both.")
    L.append("A dash means unknown, not 0.\n")

    metrics = [
        ("Memory peak, anon+shmem (MiB)", "mem_anon_shmem_peak_bytes", 1.0 / 1048576, 1),
        ("CPU seconds (user+sys)", "cpu_s", 1, 2),
        ("Memory PSI some (s)", "psi_mem_some_s", 1, 3),
        ("Memory PSI full (s)", "psi_mem_full_s", 1, 3),
        ("Queue time (s)", "queue_s", 1, 0),
    ]
    for title, field, scale, nd in metrics:
        L.append("## %s\n" % title)
        L.append("| group | n | p50 | p95 | max |")
        L.append("|---|---|---|---|---|")
        for label, _, _, rs in gs:
            s = stats([None if r[field] is None else r[field] * scale for r in rs])
            L.append("| %s | %d | %s | %s | %s |" % (
                label, s["n"], fmt(s["p50"], nd), fmt(s["p95"], nd), fmt(s["max"], nd)))
        L.append("")
    return "\n".join(L) + "\n"


def write_csv(rows, path):
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    with open(path, "w", newline="", encoding="utf-8") as f:
        w = csv.writer(f)
        w.writerow(COLUMNS)
        for r in rows:
            w.writerow(["" if r[c] is None else r[c] for c in COLUMNS])


def main(argv=None):
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--data", default=os.path.join(here, "data"))
    ap.add_argument("--cache", default=os.path.join(here, "cache"))
    ap.add_argument("--csv", default=os.path.join(here, "out", "jobs.csv"))
    ap.add_argument("--md", default=os.path.join(here, "out", "summary.md"))
    a = ap.parse_args(argv)
    res = run(a.data, a.cache)
    write_csv(res.rows, a.csv)
    md = render_markdown(res)
    os.makedirs(os.path.dirname(os.path.abspath(a.md)), exist_ok=True)
    with open(a.md, "w", encoding="utf-8") as f:
        f.write(md)
    sys.stdout.write(md)
    return 0


if __name__ == "__main__":
    sys.exit(main())

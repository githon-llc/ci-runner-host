import json
import os
import tempfile
import unittest

import join


def ts(h, m, s=0):
    return "2026-11-30T%02d:%02d:%02dZ" % (h, m, s)


def start_row(t, host="H1", runners=("r-org-1",)):
    return {"v": 1, "type": "collector_start", "host": host, "time": t,
            "runners": [{"runner_name": n, "status": "supported"} for n in runners]}


def stop_row(t, host="H1"):
    return {"v": 1, "type": "collector_stop", "host": host, "time": t, "reason": "SIGTERM"}


def job_row(cid="1", start=ts(10, 0), end=ts(10, 5), host="H1", runner="r-org-1",
            status="complete", **kw):
    r = {"v": 1, "type": "job", "host": host, "runner_name": runner,
         "repo": "o/r", "run_id": "9", "run_attempt": "1", "check_run_id": cid,
         "job_name": "build", "start": start, "end": end, "status": status,
         "reasons": [], "left_censored": False, "escaped": False,
         "cpu_user_s": 3.0, "cpu_sys_s": 1.0,
         "mem_anon_shmem_peak_bytes": 1048576, "swap_peak_bytes": 0,
         "mem_limit_bytes": None, "psi_mem_some_s": 0.5, "psi_mem_full_s": 0.0,
         "psi_cpu_some_s": 0.1, "events": None}
    r.update(kw)
    return r


def api(created, started, done, conclusion="success", labels=("self-hosted", "light"),
        status="completed"):
    return {"status": status, "conclusion": conclusion, "created_at": created,
            "started_at": started, "completed_at": done, "labels": list(labels),
            "runner_name": "r-org-1"}


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.data = os.path.join(self.tmp.name, "data")
        self.cache = os.path.join(self.tmp.name, "cache")

    def write(self, rows, alias="a1", name="2026-11.jsonl", extra=""):
        d = os.path.join(self.data, alias)
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, name), "w") as f:
            for r in rows:
                f.write(json.dumps(r) + "\n")
            f.write(extra)

    def fetcher(self, table):
        self.calls = []

        def fetch(repo, jid):
            self.calls.append((repo, jid))
            if jid not in table:
                raise LookupError("404")
            return table[jid]
        return fetch


class StatsTest(unittest.TestCase):
    def test_nulls_are_skipped_not_zero(self):
        s = join.stats([None, 4.0, None, 2.0])
        self.assertEqual(s, {"n": 2, "p50": 2.0, "p95": 4.0, "max": 4.0})

    def test_all_null(self):
        s = join.stats([None, None])
        self.assertEqual(s["n"], 0)
        self.assertIsNone(s["max"])

    def test_nearest_rank(self):
        v = list(range(1, 101))
        self.assertEqual(join.pctl(v, 50), 50)
        self.assertEqual(join.pctl(v, 95), 95)

    def test_event_summary(self):
        ev = {"/a": {"max": 0, "oom": 0, "oom_kill": 0},
              "/a/b": {"max": 3, "oom": 0, "oom_kill": 0}}
        self.assertEqual(join.event_summary(ev), (3, 0, 0, True))
        self.assertEqual(join.event_summary({"/a": {"max": 0, "oom": 0, "oom_kill": 0}}),
                         (0, 0, 0, False))
        self.assertEqual(join.event_summary(None), (None, None, None, None))
        # one unreadable layer and no hit: everything unknown, not 0 and not False
        self.assertEqual(join.event_summary(
            {"/a": {"max": 0, "oom": 0, "oom_kill": 0}, "/b": None}),
            (None, None, None, None))
        # a known hit stays certain; keys that stay unreadable are None
        self.assertEqual(join.event_summary(
            {"/a": {"max": 2, "oom": 0, "oom_kill": 0}, "/b": None}),
            (2, None, None, True))
        # one key unreadable in one layer: only that key is None
        self.assertEqual(join.event_summary(
            {"/a": {"max": 0, "oom": None, "oom_kill": 0}}),
            (0, None, 0, None))


class WindowTest(unittest.TestCase):
    def segs(self, rows):
        return [(a.strftime("%H:%M:%S"), b.strftime("%H:%M:%S"))
                for a, b in join.segments_for(rows)]

    def test_stop_restart_gap(self):
        rows = [start_row(ts(10, 0)), stop_row(ts(10, 10)), start_row(ts(10, 20)),
                job_row(end=ts(10, 30))]
        self.assertEqual(self.segs(rows), [("10:00:00", "10:10:00"), ("10:20:00", "10:30:00")])

    def test_crash_closes_at_last_job_end(self):
        rows = [start_row(ts(10, 0)), job_row(end=ts(10, 7)), start_row(ts(10, 20))]
        self.assertEqual(self.segs(rows), [("10:00:00", "10:07:00"), ("10:20:00", "10:20:00")])

    def test_busy_clipped_and_cut_job(self):
        rows = [start_row(ts(10, 0)), stop_row(ts(10, 10)), start_row(ts(10, 20)),
                stop_row(ts(10, 30))]
        segs = join.segments_for(rows)
        # job started before the window and was cut by the stop at 10:10: end null
        cut = job_row(start=ts(9, 55), end=None, status="partial")
        iv = join.job_interval(cut, segs)
        self.assertEqual(join.busy_seconds([iv], segs), 600.0)
        # a job spanning the gap counts only the covered part
        span = (join.parse_ts(ts(10, 5)), join.parse_ts(ts(10, 25)))
        self.assertEqual(join.busy_seconds([span], segs), 300.0 + 300.0)

    def test_overlapping_rows_are_one_busy_interval(self):
        segs = join.segments_for([start_row(ts(10, 0)), stop_row(ts(11, 0))])
        a = (join.parse_ts(ts(10, 0)), join.parse_ts(ts(10, 10)))
        b = (join.parse_ts(ts(10, 5)), join.parse_ts(ts(10, 20)))
        self.assertEqual(join.busy_seconds([a, b], segs), 1200.0)


class RunTest(Base):
    def test_join_counts_and_queue(self):
        rows = [
            start_row(ts(10, 0)),
            job_row("1", start=ts(10, 1), end=ts(10, 3)),
            job_row("2", start=ts(10, 3), end=ts(10, 4), status="partial",
                    reasons=["left_censored"], cpu_user_s=None, cpu_sys_s=None,
                    mem_anon_shmem_peak_bytes=None),
            job_row(None, start=ts(10, 5), end=ts(10, 6), status="partial"),
            job_row("3", start=ts(10, 6), end=ts(10, 7)),
            stop_row(ts(10, 10)),
        ]
        self.write(rows, extra="{broken\n")
        fetch = self.fetcher({
            "1": api(ts(9, 59), ts(10, 1), ts(10, 3)),
            "2": api(ts(10, 0), ts(10, 3), ts(10, 4), "cancelled"),
        })
        res = join.run(self.data, self.cache, fetch)
        self.assertEqual(res.job_rows, 4)
        self.assertEqual(res.null_check_run_id, 1)
        self.assertEqual(res.not_complete, 2)  # merged rows: "2" and the null-id row
        self.assertEqual(res.bad_lines, 1)
        self.assertEqual(res.lookups, {"api": 2, "cache": 0, "failed": 1})
        self.assertEqual(len(res.failures), 1)
        by = {r["check_run_id"]: r for r in res.rows if r["check_run_id"]}
        self.assertEqual(by["1"]["queue_s"], 120.0)
        self.assertEqual(by["1"]["run_s"], 120.0)
        self.assertEqual(by["1"]["conclusion"], "success")
        self.assertEqual(by["1"]["pool"], "light")
        self.assertEqual(by["1"]["cpu_s"], 4.0)
        self.assertEqual(by["2"]["conclusion"], "cancelled")
        self.assertIsNone(by["2"]["cpu_s"])
        self.assertEqual(by["3"]["api"], "failed")
        self.assertIsNone(by["3"]["queue_s"])
        # failed lookup: pool falls back to the runner name (org-1 = heavy)
        self.assertEqual(by["3"]["pool"], "heavy")

    def test_null_stays_null_in_summary(self):
        rows = [start_row(ts(10, 0)),
                job_row("1", mem_anon_shmem_peak_bytes=2097152),
                job_row("2", mem_anon_shmem_peak_bytes=None, status="partial")]
        self.write(rows)
        fetch = self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5)),
                              "2": api(ts(9, 59), ts(10, 0), ts(10, 5))})
        res = join.run(self.data, self.cache, fetch)
        s = join.stats([r["mem_anon_shmem_peak_bytes"] for r in res.rows])
        self.assertEqual(s["n"], 1)
        md = join.render_markdown(res)
        self.assertIn("| pool:light | 1 |", md)

    def test_cache_reused_and_running_job_not_cached(self):
        self.write([start_row(ts(10, 0)), job_row("1"), job_row("2", start=ts(10, 6), end=ts(10, 7))])
        table = {"1": api(ts(9, 59), ts(10, 0), ts(10, 5)),
                 "2": api(ts(9, 59), ts(10, 6), None, None, status="in_progress")}
        join.run(self.data, self.cache, self.fetcher(table))
        self.assertEqual(sorted(j for _, j in self.calls), ["1", "2"])
        res = join.run(self.data, self.cache, self.fetcher(table))
        self.assertEqual(self.calls, [("o/r", "2")])
        self.assertEqual(res.lookups["cache"], 1)

    def test_duplicate_prefers_complete(self):
        self.write([start_row(ts(10, 0)),
                    job_row("1", end=None, status="partial", reasons=["collector_stopped"]),
                    job_row("1", status="complete")])
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.duplicates, 1)
        self.assertEqual(len(res.rows), 1)
        self.assertEqual(res.rows[0]["status"], "complete")

    def test_invalid_ids_are_failures_not_calls(self):
        self.write([start_row(ts(10, 0)), job_row("1; rm"), job_row("2", repo="../x/y")])
        res = join.run(self.data, self.cache, self.fetcher({}))
        self.assertEqual(self.calls, [])
        self.assertEqual(res.lookups["failed"], 2)

    def test_limit_hit_and_csv(self):
        ev = {"/s": {"max": 5, "oom": 0, "oom_kill": 0}}
        self.write([start_row(ts(10, 0)), job_row("1", events=ev)])
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertIs(res.rows[0]["limit_hit"], True)
        path = os.path.join(self.tmp.name, "out", "jobs.csv")
        join.write_csv(res.rows, path)
        with open(path) as f:
            lines = f.read().splitlines()
        self.assertEqual(lines[0].split(","), join.COLUMNS)
        self.assertEqual(len(lines), 2)
        # null mem_limit_bytes is an empty cell, not 0
        cells = dict(zip(join.COLUMNS, lines[1].split(",")))
        self.assertEqual(cells["mem_limit_bytes"], "")
        self.assertEqual(cells["events_max"], "5")

    def test_busy_fraction(self):
        self.write([start_row(ts(10, 0)),
                    job_row("1", start=ts(10, 0), end=ts(10, 5)),
                    stop_row(ts(10, 10))])
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.busy_runner[("H1", "r-org-1")], 300.0)
        self.assertEqual(res.covered["H1"], 600.0)
        self.assertEqual(res.busy_pool["light"], 300.0)

    def pulled(self, at, state, alias="a1"):
        d = os.path.join(self.data, alias)
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "_pulled.json"), "w") as f:
            json.dump({"pulled_at": at, "collector": state}, f)

    def idle_rows(self):
        return [start_row(ts(10, 0)), job_row("1", start=ts(10, 0), end=ts(10, 5))]

    def test_idle_tail_uses_pull_time(self):
        # 12 h window, 5 min busy: 0.7 %, not 100 %
        self.write(self.idle_rows())
        self.pulled(ts(22, 0), "active")
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.covered["H1"], 43200.0)
        self.assertEqual(res.basis["H1"], "pull time")
        self.assertEqual(res.busy_runner[("H1", "r-org-1")], 300.0)
        self.assertIn("| 0.7 | pull time |", join.render_markdown(res))

    def test_no_pull_info_is_labelled(self):
        self.write(self.idle_rows())
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.covered["H1"], 300.0)
        self.assertEqual(res.basis["H1"], "last job end")
        self.assertIn("last job end", join.render_markdown(res))

    def test_collector_inactive_at_pull_ends_at_last_line(self):
        self.write(self.idle_rows())
        self.pulled(ts(22, 0), "inactive")
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.covered["H1"], 300.0)
        self.assertEqual(res.basis["H1"], "last line")

    def test_host_without_segment_has_unknown_busy(self):
        self.write([job_row("1", start=ts(10, 0), end=ts(10, 5))])
        res = join.run(self.data, self.cache,
                       self.fetcher({"1": api(ts(9, 59), ts(10, 0), ts(10, 5))}))
        self.assertEqual(res.unplaced, 1)
        self.assertIsNone(res.busy_runner[("H1", "r-org-1")])
        self.assertNotIn("light", res.busy_pool)
        md = join.render_markdown(res)
        self.assertIn("| runner:r-org-1 | 1 | 1 | 0 | 0/0 | - | - | - | none |", md)

    def test_null_runner_uses_api_name(self):
        self.write([start_row(ts(10, 0)),
                    job_row("1", start=ts(10, 0), end=ts(10, 5)),
                    job_row("2", start=ts(10, 6), end=ts(10, 8), runner_name=None),
                    stop_row(ts(10, 10))])
        res = join.run(self.data, self.cache, self.fetcher({
            "1": api(ts(9, 59), ts(10, 0), ts(10, 5)),
            "2": api(ts(10, 5), ts(10, 6), ts(10, 8))}))
        self.assertNotIn(("H1", join.UNKNOWN), res.busy_runner)
        self.assertEqual(res.busy_runner[("H1", "r-org-1")], 420.0)
        self.assertEqual(res.unattributed, 0)
        # the runner is counted once in the pool window
        self.assertEqual(res.pool_capacity["light"], 600.0)
        self.assertEqual(res.busy_pool["light"], 420.0)

    def test_unknown_runner_is_not_pool_capacity(self):
        rows = [start_row(ts(10, 0)), stop_row(ts(10, 10)),
                job_row("1", runner_name=None)]
        self.write(rows)
        a = api(ts(9, 59), ts(10, 0), ts(10, 5))
        a["runner_name"] = None
        res = join.run(self.data, self.cache, self.fetcher({"1": a}))
        self.assertEqual(res.unattributed, 1)
        self.assertEqual(res.busy_runner[("H1", join.UNKNOWN)], 300.0)
        self.assertNotIn("light", res.busy_pool)


if __name__ == "__main__":
    unittest.main()

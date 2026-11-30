package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The fixture is testdata/host: a fake /proc, cgroup tree and runner dir
// taken from a real host. Each test copies it to a temp dir, then
// adds or removes processes and edits counters between polls.

const (
	svc        = "/user.slice/user-1000.slice/user@1000.service/example.slice/example-org.slice/example-org-runners.slice/example-org-runners-heavy.slice/actions.runner.example-org-org-1.service"
	heavySlice = "/user.slice/user-1000.slice/user@1000.service/example.slice/example-org.slice/example-org-runners.slice/example-org-runners-heavy.slice"
	listener   = 774526

	listenerLog = "Runner_20261130-061356-utc.log"

	// Worker start times in clock ticks after btime 1796001102 (UTC). They
	// match the "Process started" lines in the fixture Listener log.
	tick1046_23 = 3448100 // 10:46:23Z, pid 1721496, job 18fe7bc0
	tick1046_34 = 3449200 // 10:46:34Z, pid 1722246, job b7bc1151 (cancelled)
	tick1047_42 = 3456000 // 10:47:42Z, pid 1728902, job 7089ab65
)

type fakeHost struct {
	t    *testing.T
	root string
	now  time.Time
	rows []map[string]any
	c    *Collector
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	h := &fakeHost{t: t, root: t.TempDir(), now: time.Date(2026, 11, 30, 10, 46, 30, 0, time.UTC)}
	src := filepath.Join("testdata", "host")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		dst := filepath.Join(h.root, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if d.Name() == "cmdline" {
			b = []byte(strings.ReplaceAll(string(b), "@ROOT@", h.root))
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Log mtimes as on the host: last written after the fixture jobs.
	h.setDiagMtime(time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC))
	h.c = NewCollector(h.path("proc"), h.path("cgroup"), "test-host", time.Second,
		func() time.Time { return h.now },
		func(row any) error {
			b, err := json.Marshal(row)
			if err != nil {
				return err
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				return err
			}
			h.rows = append(h.rows, m)
			return nil
		})
	return h
}

func (h *fakeHost) setDiagMtime(t time.Time) {
	h.t.Helper()
	files, _ := filepath.Glob(h.path("runners/org-1/_diag/*.log"))
	for _, f := range files {
		if err := os.Chtimes(f, t, t); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *fakeHost) path(rel string) string { return filepath.Join(h.root, filepath.FromSlash(rel)) }
func (h *fakeHost) cg(cg string) string    { return h.path("cgroup" + cg) }

func (h *fakeHost) write(p, content string) {
	h.t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// addProc writes /proc/<pid>/{stat,cmdline,cgroup} and, for the runner
// service cgroup, adds the pid to cgroup.procs.
func (h *fakeHost) addProc(pid, ppid int, start uint64, comm, cg string, argv ...string) {
	h.t.Helper()
	dir := h.path(fmt.Sprintf("proc/%d", pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.write(filepath.Join(dir, "stat"), fmt.Sprintf(
		"%d (%s) S %d %d %d 0 -1 4194560 100 0 0 0 10 5 0 0 20 0 1 0 %d 1000000 100 18446744073709551615\n",
		pid, comm, ppid, pid, pid, start))
	h.write(filepath.Join(dir, "cgroup"), "0::"+cg+"\n")
	h.write(filepath.Join(dir, "cmdline"), strings.Join(argv, "\x00")+"\x00")
	if cg == svc {
		procs := h.cg(svc + "/cgroup.procs")
		b, _ := os.ReadFile(procs)
		h.write(procs, string(b)+strconv.Itoa(pid)+"\n")
	}
}

func (h *fakeHost) rmProc(pid int) {
	h.t.Helper()
	if err := os.RemoveAll(h.path(fmt.Sprintf("proc/%d", pid))); err != nil {
		h.t.Fatal(err)
	}
	procs := h.cg(svc + "/cgroup.procs")
	b, _ := os.ReadFile(procs)
	var keep []string
	for _, f := range strings.Fields(string(b)) {
		if f != strconv.Itoa(pid) {
			keep = append(keep, f)
		}
	}
	h.write(procs, strings.Join(keep, "\n")+"\n")
}

func (h *fakeHost) addWorker(pid int, start uint64) {
	h.addProc(pid, listener, start, "Runner.Worker", svc,
		h.path("runners/org-1/bin/Runner.Worker"), "spawnclient", "157", "160")
}

func (h *fakeHost) start() {
	h.t.Helper()
	if err := h.c.Start(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) poll() {
	h.t.Helper()
	h.now = h.now.Add(time.Second)
	if err := h.c.Poll(); err != nil {
		h.t.Fatal(err)
	}
}

// setCounters rewrites the service's cumulative counters.
func (h *fakeHost) setCounters(userUsec, sysUsec, memSome, memFull, cpuSome, anon, shmem, swap uint64) {
	d := h.cg(svc)
	h.write(filepath.Join(d, "cpu.stat"), fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\nnice_usec 0\n", userUsec+sysUsec, userUsec, sysUsec))
	h.write(filepath.Join(d, "memory.pressure"), fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", memSome, memFull))
	h.write(filepath.Join(d, "cpu.pressure"), fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n", cpuSome))
	h.write(filepath.Join(d, "memory.stat"), fmt.Sprintf("anon %d\nfile 3221225472\nshmem %d\n", anon, shmem))
	h.write(filepath.Join(d, "memory.swap.current"), fmt.Sprintf("%d\n", swap))
}

func (h *fakeHost) rowsOfType(typ string) []map[string]any {
	var out []map[string]any
	for _, r := range h.rows {
		if r["type"] == typ {
			out = append(out, r)
		}
	}
	return out
}

func (h *fakeHost) onlyJob() map[string]any {
	h.t.Helper()
	jobs := h.rowsOfType("job")
	if len(jobs) != 1 {
		h.t.Fatalf("want 1 job row, got %d: %v", len(jobs), jobs)
	}
	return jobs[0]
}

func reasons(row map[string]any) []string {
	var out []string
	for _, r := range row["reasons"].([]any) {
		out = append(out, r.(string))
	}
	return out
}

func wantField(t *testing.T, row map[string]any, key string, want any) {
	t.Helper()
	got, ok := row[key]
	if !ok {
		t.Fatalf("row has no %q: %v", key, row)
	}
	// JSON numbers decode as float64; an int want means that number.
	if i, isInt := want.(int); isInt {
		want = float64(i)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v (%T), want %#v (%T)", key, got, got, want, want)
	}
}

func wantNull(t *testing.T, row map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		v, ok := row[k]
		if !ok {
			t.Errorf("row has no %q", k)
			continue
		}
		if v != nil {
			t.Errorf("%s = %v, want null", k, v)
		}
	}
}

func wantReason(t *testing.T, row map[string]any, want string) {
	t.Helper()
	if !slices.Contains(reasons(row), want) {
		t.Errorf("reasons %v do not contain %q", reasons(row), want)
	}
}

// --- scenarios -------------------------------------------------------------

func TestNormalJob(t *testing.T) {
	h := newFakeHost(t)
	h.setCounters(1_000_000, 500_000, 100, 50, 2_000, 1_000_000_000, 10_000_000, 0)
	h.start()

	st := h.rowsOfType("collector_start")
	if len(st) != 1 {
		t.Fatalf("want 1 collector_start, got %v", h.rows)
	}
	runners := st[0]["runners"].([]any)
	if len(runners) != 1 {
		t.Fatalf("want 1 runner, got %v", runners)
	}
	r0 := runners[0].(map[string]any)
	wantField(t, r0, "status", "supported")
	wantField(t, r0, "runner_name", "host-a-org-1")
	wantField(t, r0, "cgroup", svc)

	h.addWorker(1721496, tick1046_23)
	h.poll() // start snapshot
	h.setCounters(6_000_000, 1_500_000, 2_100, 1_050, 4_002_000, 3_000_000_000, 20_000_000, 4096)
	h.poll()
	h.setCounters(9_000_000, 2_500_000, 3_100, 1_550, 6_002_000, 1_500_000_000, 20_000_000, 0)
	h.poll() // last snapshot while alive
	h.rmProc(1721496)
	h.setCounters(99_000_000, 99_000_000, 99_000, 99_000, 99_000_000, 9_000_000_000, 0, 9_999)
	h.poll() // Worker gone: these counters must not count

	j := h.onlyJob()
	wantField(t, j, "status", "complete")
	if len(reasons(j)) != 0 {
		t.Errorf("reasons = %v, want []", reasons(j))
	}
	wantField(t, j, "v", 1)
	wantField(t, j, "host", "test-host")
	wantField(t, j, "runner_name", "host-a-org-1")
	wantField(t, j, "repo", "example-org/example-app")
	wantField(t, j, "run_id", "46397299127")
	wantField(t, j, "run_attempt", "1")
	wantField(t, j, "check_run_id", "141774462924")
	wantField(t, j, "job_name", "Example job")
	wantField(t, j, "start", "2026-11-30T10:46:23Z")
	wantField(t, j, "end", "2026-11-30T10:46:34Z")
	wantField(t, j, "left_censored", false)
	wantField(t, j, "escaped", false)
	wantField(t, j, "cpu_user_s", 8)
	wantField(t, j, "cpu_sys_s", 2)
	wantField(t, j, "psi_mem_some_s", 0.003)
	wantField(t, j, "psi_mem_full_s", 0.0015)
	wantField(t, j, "psi_cpu_some_s", 6)
	wantField(t, j, "mem_anon_shmem_peak_bytes", 3.02e+09)
	wantField(t, j, "swap_peak_bytes", 4096)
	wantField(t, j, "mem_limit_bytes", 1.2884901888e+10)
	ev := j["events"].(map[string]any)
	if len(ev) != len(levelPaths(svc)) {
		t.Errorf("events has %d levels, want %d: %v", len(ev), len(levelPaths(svc)), ev)
	}
	svcEv := ev[svc].(map[string]any)
	wantField(t, svcEv, "max", 0)
	wantField(t, svcEv, "oom", 0)
	wantField(t, svcEv, "oom_kill", 0)
}

func TestWorkerSwappedWithinOnePoll(t *testing.T) {
	h := newFakeHost(t)
	h.setCounters(1_000_000, 0, 0, 0, 0, 100, 0, 0)
	h.start()
	h.addWorker(1722246, tick1046_34)
	h.poll()
	h.setCounters(3_000_000, 0, 0, 0, 0, 100, 0, 0)
	h.poll()
	// Between two polls the cancelled job's Worker exits and the next starts.
	h.rmProc(1722246)
	h.addWorker(1728902, tick1047_42)
	h.setCounters(4_000_000, 0, 0, 0, 0, 100, 0, 0)
	h.poll()
	h.setCounters(10_000_000, 0, 0, 0, 0, 100, 0, 0)
	h.poll()
	h.rmProc(1728902)
	h.poll()

	jobs := h.rowsOfType("job")
	if len(jobs) != 2 {
		t.Fatalf("want 2 job rows, got %d: %v", len(jobs), jobs)
	}
	a, b := jobs[0], jobs[1]
	// The cancelled job has no "Worker finished" line; it binds on the
	// start side.
	wantField(t, a, "check_run_id", "141783324670")
	wantField(t, a, "run_id", "46399847343")
	wantField(t, a, "job_name", "gates")
	wantField(t, a, "status", "complete")
	wantField(t, a, "cpu_user_s", 2)
	wantField(t, b, "check_run_id", "141790245089")
	wantField(t, b, "run_id", "46401909229")
	wantField(t, b, "status", "complete")
	wantField(t, b, "cpu_user_s", 6)
}

func TestCgroupRecreatedIsPartial(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	// Recreate the service dir: build the new one first, then swap by
	// rename, so the inode cannot be reused.
	old := h.cg(svc)
	fresh := old + ".new"
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(old)
	for _, e := range ents {
		b, _ := os.ReadFile(filepath.Join(old, e.Name()))
		h.write(filepath.Join(fresh, e.Name()), string(b))
	}
	if err := os.Rename(old, old+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(fresh, old); err != nil {
		t.Fatal(err)
	}
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "partial")
	wantReason(t, j, "cgroup_recreated")
	wantNull(t, j, "cpu_user_s", "cpu_sys_s", "mem_anon_shmem_peak_bytes", "swap_peak_bytes",
		"psi_mem_some_s", "psi_mem_full_s", "psi_cpu_some_s", "events")
	wantField(t, j, "check_run_id", "141774462924")
}

func TestMissingPressureFileIsNull(t *testing.T) {
	h := newFakeHost(t)
	if err := os.Remove(h.cg(svc + "/memory.pressure")); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "partial")
	wantNull(t, j, "psi_mem_some_s", "psi_mem_full_s")
	wantReason(t, j, "psi_mem_some:missing:memory.pressure")
	wantReason(t, j, "psi_mem_full:missing:memory.pressure")
	wantField(t, j, "cpu_user_s", 0)
	wantField(t, j, "psi_cpu_some_s", 0)
}

// A job's disowned process (reparented to systemd --user, still in the
// runner cgroup) that starts during the job is that job's own workload.
func TestOrphanDuringJobIsComplete(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.addProc(5555, 900, tick1046_23+1000, "bash", svc, "bash", h.path("runners/org-1/_work/_temp/mem-sampler.sh"))
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "complete")
	wantField(t, j, "cpu_user_s", 0)
	if len(reasons(j)) != 0 {
		t.Errorf("reasons = %v, want []", reasons(j))
	}
}

// An orphan older than the Worker may carry the previous job's load.
func TestOrphanAtJobStartIsPartial(t *testing.T) {
	h := newFakeHost(t)
	h.addProc(5555, 900, 3400000, "bash", svc, "bash", h.path("runners/org-1/_work/_temp/mem-sampler.sh"))
	h.start()
	r0 := h.rowsOfType("collector_start")[0]["runners"].([]any)[0].(map[string]any)
	wantField(t, r0, "status", "supported")

	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "partial")
	if got := reasons(j); !slices.Equal(got, []string{"preexisting_orphans:1"}) {
		t.Errorf("reasons = %v, want [preexisting_orphans:1]", got)
	}
	wantField(t, j, "cpu_user_s", 0)
	wantField(t, j, "check_run_id", "141774462924")
}

// A runner started by run.sh in a login session is not in its own service.
func TestSessionScopeIsUnsupported(t *testing.T) {
	h := newFakeHost(t)
	const scope = "/user.slice/user-1000.slice/session-c132.scope"
	h.write(h.path("proc/774526/cgroup"), "0::"+scope+"\n")
	h.start()
	r0 := h.rowsOfType("collector_start")[0]["runners"].([]any)[0].(map[string]any)
	wantField(t, r0, "status", "unsupported")
	if got := reasons(r0); !slices.Contains(got, "cgroup_not_service") {
		t.Errorf("runner reasons = %v", got)
	}

	h.addProc(1721496, listener, tick1046_23, "Runner.Worker", scope,
		h.path("runners/org-1/bin/Runner.Worker"), "spawnclient", "157", "160")
	h.poll()
	h.rmProc(1721496)
	h.poll()
	j := h.onlyJob()
	wantField(t, j, "status", "unsupported")
	wantReason(t, j, "cgroup_not_service")
	wantNull(t, j, "cpu_user_s", "mem_anon_shmem_peak_bytes", "events")
}

func TestTwoListenersInOneCgroupAreUnsupported(t *testing.T) {
	h := newFakeHost(t)
	h.addProc(774600, 774519, 3400060, "Runner.Listener", svc,
		h.path("runners/org-1/bin/Runner.Listener"), "run", "--startuptype", "service")
	h.start()
	runners := h.rowsOfType("collector_start")[0]["runners"].([]any)
	if len(runners) != 2 {
		t.Fatalf("want 2 runners, got %v", runners)
	}
	for _, r := range runners {
		m := r.(map[string]any)
		wantField(t, m, "status", "unsupported")
		if got := reasons(m); !slices.Contains(got, "cgroup_shared_by_listeners:2") {
			t.Errorf("runner reasons = %v", got)
		}
	}
}

func TestWorkerRunningAtStartIsLeftCensored(t *testing.T) {
	h := newFakeHost(t)
	h.addWorker(1721496, tick1046_23)
	h.start()
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "left_censored", true)
	wantField(t, j, "status", "partial")
	wantReason(t, j, "left_censored")
	wantNull(t, j, "cpu_user_s", "cpu_sys_s", "mem_anon_shmem_peak_bytes", "swap_peak_bytes", "events")
	wantField(t, j, "check_run_id", "141774462924")
}

func TestDockerDescendantSetsEscaped(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.addProc(1721600, 1721496, tick1046_23+500, "bash", svc, "/usr/bin/bash", "-e", "step.sh")
	h.addProc(1721601, 1721600, tick1046_23+510, "docker", svc, "/usr/bin/docker", "run", "--rm", "postgres:16")
	h.poll()
	h.rmProc(1721601)
	h.rmProc(1721600)
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "escaped", true)
	wantField(t, j, "status", "complete")
}

func TestPIDNotInListenerLogHasNullIdentity(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(4242, tick1046_23)
	h.poll()
	h.poll()
	h.rmProc(4242)
	h.poll()

	j := h.onlyJob()
	wantNull(t, j, "check_run_id", "run_id", "run_attempt", "repo", "job_name")
	wantReason(t, j, "identity:pid_not_in_listener_log")
	wantField(t, j, "status", "partial")
	wantField(t, j, "cpu_user_s", 0)
}

func TestPIDOutsideStartWindowIsNotBound(t *testing.T) {
	h := newFakeHost(t)
	// Same pid as a logged Worker, but started an hour later: pid reuse.
	// The logs were still written after that start.
	h.setDiagMtime(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	h.start()
	h.addWorker(1721496, tick1046_23+3600*clockTicks)
	h.poll()
	h.rmProc(1721496)
	h.poll()
	j := h.onlyJob()
	wantNull(t, j, "check_run_id")
	wantReason(t, j, "identity:pid_not_in_listener_log")
}

func TestOOMEventsOnParentSlice(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.write(h.cg(heavySlice+"/memory.events"), "low 0\nhigh 0\nmax 144100\noom 2\noom_kill 1\noom_group_kill 0\n")
	h.poll()
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "complete")
	ev := j["events"].(map[string]any)
	heavy := ev[heavySlice].(map[string]any)
	wantField(t, heavy, "max", 117)
	wantField(t, heavy, "oom", 2)
	wantField(t, heavy, "oom_kill", 1)
	service := ev[svc].(map[string]any)
	wantField(t, service, "max", 0)
	wantField(t, service, "oom", 0)
	wantField(t, service, "oom_kill", 0)
	wantField(t, j, "mem_limit_bytes", 1.2884901888e+10)
}

func TestStopWritesInFlightJobAndStopRow(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	if err := h.c.Stop("interrupt"); err != nil {
		t.Fatal(err)
	}
	j := h.onlyJob()
	wantField(t, j, "status", "partial")
	wantReason(t, j, "collector_stopped")
	wantNull(t, j, "end", "cpu_user_s")
	last := h.rows[len(h.rows)-1]
	wantField(t, last, "type", "collector_stop")
	wantField(t, last, "reason", "interrupt")
}

// --- parsers ---------------------------------------------------------------

func TestCheckRunIDFloatIsIntegerString(t *testing.T) {
	for in, want := range map[string]string{
		"141790245154.0":     "141790245154",
		"141790245154":       "141790245154",
		"1.41790245154E+11":  "141790245154",
		"9007199254740993.0": "9007199254740993", // above 2^53: float64 would round
	} {
		got, ok := integerString(in)
		if !ok || got != want {
			t.Errorf("integerString(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"1.5", "-3", "abc", ""} {
		if got, ok := integerString(in); ok {
			t.Errorf("integerString(%q) = %q, want failure", in, got)
		}
	}

	// The fixture is a complete (redacted) job message from a real host.
	msg, err := readJobMessage(filepath.Join("testdata", "host", "runners", "org-1", "_diag", "Worker_20261130-104623-utc.log"), guidA)
	if err != nil || msg == nil {
		t.Fatalf("readJobMessage: %v, %v", msg, err)
	}
	if msg.JobID != "18fe7bc0-0113-5d64-92e5-7fe12c65bb7c" {
		t.Errorf("jobId = %q", msg.JobID)
	}
	var rs reasonSet
	id := identityFrom(msg, &rs)
	if len(rs) != 0 {
		t.Fatalf("reasons = %v", rs)
	}
	if *id.checkRunID != "141774462924" || *id.repo != "example-org/example-app" || *id.runID != "46397299127" ||
		*id.runAttempt != "1" || *id.jobName != "Example job" {
		t.Errorf("identity = %q %q %q %q %q", *id.checkRunID, *id.repo, *id.runID, *id.runAttempt, *id.jobName)
	}
}

func TestParseStatCommWithParens(t *testing.T) {
	line := "42 (a) b (c)) S 7 42 42 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345 0 0\n"
	ppid, start, comm, err := parseStat(line)
	if err != nil || ppid != 7 || start != 12345 || comm != "a) b (c)" {
		t.Errorf("parseStat = %d %d %q %v", ppid, start, comm, err)
	}
}

func TestLevelPathsStopBelowRoot(t *testing.T) {
	got := levelPaths("/a.slice/b.slice/c.service")
	want := []string{"/a.slice/b.slice/c.service", "/a.slice/b.slice", "/a.slice"}
	if !slices.Equal(got, want) {
		t.Errorf("levelPaths = %v, want %v", got, want)
	}
}

// --- zero-length window, exit confirmation ----------------------------------

func TestSingleSampleIsVoid(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll() // the only poll that sees the Worker
	h.rmProc(1721496)
	h.poll()

	j := h.onlyJob()
	wantField(t, j, "status", "partial")
	wantReason(t, j, "single_sample")
	wantNull(t, j, "cpu_user_s", "cpu_sys_s", "mem_anon_shmem_peak_bytes", "swap_peak_bytes",
		"mem_limit_bytes", "psi_mem_some_s", "psi_mem_full_s", "psi_cpu_some_s", "events")
	wantField(t, j, "check_run_id", "141774462924")
}

// A Worker that leaves the Listener's children (its Listener died) but is
// still in /proc is not finished until it is really gone.
func TestReparentedWorkerIsNotFinishedEarly(t *testing.T) {
	h := newFakeHost(t)
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.poll()
	h.write(h.path("proc/1721496/stat"), fmt.Sprintf(
		"1721496 (Runner.Worker) S 1 1721496 1721496 0 -1 4194560 100 0 0 0 10 5 0 0 20 0 1 0 %d 1000000 100 18446744073709551615\n", tick1046_23))
	h.poll()
	if jobs := h.rowsOfType("job"); len(jobs) != 0 {
		t.Fatalf("Worker still in /proc was finished: %v", jobs)
	}
	h.rmProc(1721496)
	h.poll()
	j := h.onlyJob()
	wantField(t, j, "status", "complete")
}

// --- identity binding --------------------------------------------------------

const (
	guidA = "18fe7bc0-0113-5d64-92e5-7fe12c65bb7c" // pid 1721496, 10:46:23Z
	guidC = "7089ab65-4040-5e18-ae6f-e2ab4054c47d" // pid 1728902, 10:47:42Z
)

func (h *fakeHost) diag(name string) string { return h.path("runners/org-1/_diag/" + name) }

func (h *fakeHost) editDiag(name, old, repl string) {
	h.t.Helper()
	b, err := os.ReadFile(h.diag(name))
	if err != nil {
		h.t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		h.t.Fatalf("%s has no %q", name, old)
	}
	h.write(h.diag(name), strings.Replace(string(b), old, repl, 1))
}

// runJob1721496 runs the Worker of job guidA through two alive polls.
func (h *fakeHost) runJob1721496() map[string]any {
	h.t.Helper()
	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.poll()
	h.rmProc(1721496)
	h.poll()
	return h.onlyJob()
}

func wantNoIdentity(t *testing.T, j map[string]any, reason string) {
	t.Helper()
	wantNull(t, j, "check_run_id", "run_id", "run_attempt", "repo", "job_name")
	wantReason(t, j, reason)
	wantField(t, j, "status", "partial")
}

func TestWorkerFinishedGUIDMismatchIsConflict(t *testing.T) {
	h := newFakeHost(t)
	h.editDiag(listenerLog, "Worker finished for job "+guidA, "Worker finished for job "+guidC)
	wantNoIdentity(t, h.runJob1721496(), "identity:guid_conflict")
}

func TestPIDReusedInsideWindowIsAmbiguous(t *testing.T) {
	h := newFakeHost(t)
	b, _ := os.ReadFile(h.diag(listenerLog))
	h.write(h.diag(listenerLog), string(b)+
		"[2026-11-30 10:49:00Z INFO ProcessInvokerWrapper] Process started with process id 1721496, waiting for process exit.\n"+
		"[2026-11-30 10:49:00Z INFO JobDispatcher] Send job request message to worker for job "+guidC+".\n")
	wantNoIdentity(t, h.runJob1721496(), "identity:pid_ambiguous_in_listener_log")
}

// The Listener rotates its log; each Worker is bound in whichever file
// holds its start line.
func TestTwoListenerLogs(t *testing.T) {
	h := newFakeHost(t)
	b, _ := os.ReadFile(h.diag(listenerLog))
	lines := strings.SplitAfter(string(b), "\n")
	cut := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "Running job: gates") })
	if cut < 0 {
		t.Fatal("fixture has no second job")
	}
	h.write(h.diag(listenerLog), strings.Join(lines[:cut], ""))
	h.write(h.diag("Runner_20261130-104633-utc.log"), strings.Join(lines[cut:], ""))
	h.setDiagMtime(time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC))

	h.start()
	h.addWorker(1721496, tick1046_23)
	h.poll()
	h.poll()
	h.rmProc(1721496)
	h.addWorker(1722246, tick1046_34)
	h.poll()
	h.poll()
	h.rmProc(1722246)
	h.poll()
	jobs := h.rowsOfType("job")
	if len(jobs) != 2 {
		t.Fatalf("want 2 job rows, got %v", jobs)
	}
	wantField(t, jobs[0], "check_run_id", "141774462924")
	wantField(t, jobs[1], "check_run_id", "141783324670")
	wantField(t, jobs[1], "status", "complete")
}

func TestSameGUIDInTwoWorkerLogsIsAmbiguous(t *testing.T) {
	h := newFakeHost(t)
	b, _ := os.ReadFile(h.diag("Worker_20261130-104623-utc.log"))
	h.write(h.diag("Worker_20261130-104625-utc.log"), string(b))
	wantNoIdentity(t, h.runJob1721496(), "identity:2_worker_logs_for_job")
}

func TestUnreadableWorkerLogIsAmbiguous(t *testing.T) {
	h := newFakeHost(t)
	// A directory with a Worker log name cannot be read as a file.
	if err := os.Mkdir(h.diag("Worker_20261130-104700-utc.log"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantNoIdentity(t, h.runJob1721496(), "identity:worker_log_unreadable")
}

func TestWorkerLogNamedOutsideWindowIsIgnored(t *testing.T) {
	h := newFakeHost(t)
	if err := os.Rename(h.diag("Worker_20261130-104623-utc.log"), h.diag("Worker_20261130-110000-utc.log")); err != nil {
		t.Fatal(err)
	}
	wantNoIdentity(t, h.runJob1721496(), "identity:no_worker_log_for_job")
}

// A workflow_run event nests run_id / run_attempt / repository inside
// github.event; only the top level of the github context counts.
func TestIdentityFromTopLevelOfGithubContext(t *testing.T) {
	h := newFakeHost(t)
	h.write(h.diag("Worker_20261130-104623-utc.log"), `[2026-11-30 10:46:23Z INFO Worker] Job message:
 {
  "jobId": "`+guidA+`",
  "jobDisplayName": "deploy",
  "contextData": {
    "github": {
      "t": 2,
      "d": [
        {
          "k": "event",
          "v": {"t": 2, "d": [{"k": "workflow_run", "v": {"t": 2, "d": [
            {"k": "repository", "v": "other/repo"},
            {"k": "run_id", "v": 1.0},
            {"k": "run_attempt", "v": 9.0}
          ]}}]}
        },
        {"k": "repository", "v": "example-org/example-app"},
        {"k": "run_id", "v": "46397299127"},
        {"k": "run_attempt", "v": "2"}
      ]
    },
    "job": {"t": 2, "d": [{"k": "check_run_id", "v": 141774462924.0}]}
  }
}
[2026-11-30 10:46:23Z INFO JobRunner] Job ID 18fe7bc0-0113-5d64-92e5-7fe12c65bb7c
`)
	j := h.runJob1721496()
	wantField(t, j, "status", "complete")
	wantField(t, j, "repo", "example-org/example-app")
	wantField(t, j, "run_id", "46397299127")
	wantField(t, j, "run_attempt", "2")
	wantField(t, j, "check_run_id", "141774462924")
	wantField(t, j, "job_name", "deploy")
}

// An unreadable _diag costs the identity, not the measurements.
func TestMissingDiagIsIdentityReasonNotUnsupported(t *testing.T) {
	h := newFakeHost(t)
	if err := os.Rename(h.path("runners/org-1/_diag"), h.path("runners/org-1/_diag.gone")); err != nil {
		t.Fatal(err)
	}
	j := h.runJob1721496()
	r0 := h.rowsOfType("collector_start")[0]["runners"].([]any)[0].(map[string]any)
	wantField(t, r0, "status", "supported")
	wantNoIdentity(t, j, "identity:missing:_diag")
	wantField(t, j, "cpu_user_s", 0)
}

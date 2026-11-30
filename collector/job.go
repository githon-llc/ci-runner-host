package main

// The per-poll state machine and the JSONL records.
//
//   poll:
//     scan /proc
//     runners: Listeners (argv[0] = .../Runner.Listener), support check
//              (topology only) and one cgroup snapshot each
//     workers: children of a Listener with argv[0] = .../Runner.Worker
//       new   -> start snapshot (left_censored on the first poll)
//       alive -> last snapshot, peaks, escaped, inode check
//     exited:  gone from /proc (confirmed) -> job row =
//              last alive snapshot - start snapshot

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const schemaVersion = 1

const (
	statusComplete    = "complete"
	statusPartial     = "partial"
	statusUnsupported = "unsupported"
	statusSupported   = "supported"
)

// escapeCommands run work outside the runner's cgroup.
var escapeCommands = []string{"docker", "podman", "systemd-run"}

// procKey identifies a process across pid reuse.
type procKey struct {
	pid   int
	start uint64
}

// reasonSet is an ordered list of distinct reasons.
type reasonSet []string

func (r *reasonSet) add(xs ...string) {
	for _, x := range xs {
		if x != "" && !slices.Contains(*r, x) {
			*r = append(*r, x)
		}
	}
}

func (r reasonSet) list() []string {
	if r == nil {
		return []string{}
	}
	return slices.Clone(r)
}

type runner struct {
	key      procKey
	dir      string // runner root (parent of bin/)
	name     *string
	identErr reasonSet // .runner / _diag problems, found once at discovery
	diagOK   bool
	cgroup   string
	reasons  reasonSet   // why the runner is unsupported at the latest poll
	orphans  []*procInfo // job orphans in the cgroup at the latest poll
	snap     *snapshot
}

func (r *runner) supported() bool { return len(r.reasons) == 0 }

type worker struct {
	key          procKey
	runner       *runner
	start        time.Time
	leftCensored bool
	unsupported  bool
	startSnap    *snapshot
	lastSnap     *snapshot
	// void is the first reason the measured fields cannot be trusted. Once
	// set, lastSnap is frozen and finish writes them all as null.
	void     string
	memPeak  val
	swapPeak val
	escaped  bool
	reasons  reasonSet
}

func (w *worker) setVoid(reason string) {
	if w.void == "" {
		w.void = reason
	}
	w.reasons.add(reason)
}

// Collector holds the state between polls. It has no goroutines and no
// clock of its own, so tests drive it one poll at a time.
type Collector struct {
	proc     procFS
	cg       cgroupFS
	host     string
	interval time.Duration
	now      func() time.Time
	emit     func(any) error

	bootID  string
	btime   int64
	polls   int
	runners map[procKey]*runner
	workers map[procKey]*worker
	done    map[procKey]bool // finished Workers whose pid is still in /proc
}

func NewCollector(procRoot, cgRoot, host string, interval time.Duration, now func() time.Time, emit func(any) error) *Collector {
	return &Collector{
		proc:     procFS{root: procRoot},
		cg:       cgroupFS{root: cgRoot},
		host:     host,
		interval: interval,
		now:      now,
		emit:     emit,
		runners:  map[procKey]*runner{},
		workers:  map[procKey]*worker{},
		done:     map[procKey]bool{},
	}
}

// Start runs the first poll and writes the collector_start row.
func (c *Collector) Start() error {
	id, err := c.proc.bootID()
	if err != nil {
		return fmt.Errorf("boot_id: %w", err)
	}
	bt, err := c.proc.btime()
	if err != nil {
		return fmt.Errorf("btime: %w", err)
	}
	c.bootID, c.btime = id, bt
	if err := c.Poll(); err != nil {
		return err
	}
	rows := []runnerRow{}
	for _, r := range c.sortedRunners() {
		status := statusSupported
		if !r.supported() {
			status = statusUnsupported
		}
		reasons := slices.Clone(r.reasons)
		reasons.add(r.identErr...)
		rows = append(rows, runnerRow{
			RunnerName:  r.name,
			Dir:         r.dir,
			Cgroup:      r.cgroup,
			ListenerPID: r.key.pid,
			Status:      status,
			Reasons:     reasons.list(),
		})
	}
	return c.emit(startRow{
		V: schemaVersion, Type: "collector_start", Host: c.host, Time: stamp(c.now()),
		BootID: c.bootID, IntervalS: c.interval.Seconds(), Runners: rows,
	})
}

// Stop writes a partial row for each Worker still running, then the
// collector_stop row.
func (c *Collector) Stop(reason string) error {
	var first error
	for _, w := range c.sortedWorkers() {
		w.setVoid("collector_stopped")
		if err := c.emit(c.finish(w, nil)); err != nil && first == nil {
			first = err
		}
		delete(c.workers, w.key)
	}
	if err := c.emit(stopRow{V: schemaVersion, Type: "collector_stop", Host: c.host, Time: stamp(c.now()), Reason: reason}); err != nil && first == nil {
		first = err
	}
	return first
}

// Poll runs one poll. When /proc cannot be listed nothing changes: absent
// data must not look like every Worker exiting.
func (c *Collector) Poll() error {
	procs, err := c.proc.scan()
	if err != nil {
		return fmt.Errorf("scan %s: %w", c.proc.root, err)
	}
	c.polls++
	kids := children(procs)
	byPID := c.pollRunners(procs, kids)
	alive := c.pollWorkers(procs, kids, byPID)
	c.finishExited(alive, procs)
	return nil
}

// pollRunners discovers Listeners, checks support and takes the snapshots.
// It returns the current runners by Listener pid.
func (c *Collector) pollRunners(procs map[int]*procInfo, kids map[int][]int) map[int]*runner {
	listenersIn := map[string]int{}
	for _, p := range procs {
		if p.argv0Base() == "Runner.Listener" {
			listenersIn[p.cgroup]++
		}
	}
	byPID := map[int]*runner{}
	seen := map[procKey]bool{}
	for _, p := range procs {
		if p.argv0Base() != "Runner.Listener" {
			continue
		}
		k := procKey{p.pid, p.start}
		r := c.runners[k]
		if r == nil {
			r = c.newRunner(p)
			c.runners[k] = r
		}
		seen[k] = true
		byPID[p.pid] = r
		c.checkRunner(r, p, listenersIn[p.cgroup], procs, kids)
	}
	for k := range c.runners {
		if !seen[k] {
			delete(c.runners, k)
		}
	}
	return byPID
}

// pollWorkers admits new Workers and records an alive poll for the others.
func (c *Collector) pollWorkers(procs map[int]*procInfo, kids map[int][]int, byPID map[int]*runner) map[procKey]bool {
	alive := map[procKey]bool{}
	for _, p := range procs {
		if p.argv0Base() != "Runner.Worker" {
			continue
		}
		r := byPID[p.ppid]
		k := procKey{p.pid, p.start}
		if r == nil || c.done[k] {
			continue
		}
		alive[k] = true
		w := c.workers[k]
		if w == nil {
			c.workers[k] = c.admit(p, r)
		} else {
			c.observe(w, r)
		}
		if escapes(p.pid, procs, kids) {
			c.workers[k].escaped = true
		}
	}
	return alive
}

// finishExited writes a row for each tracked Worker that is gone. A Worker
// missing from the scan but still in /proc with the same start time (its
// Listener died, or a read failed) is kept.
func (c *Collector) finishExited(alive map[procKey]bool, procs map[int]*procInfo) {
	now := c.now()
	for _, w := range c.sortedWorkers() {
		if alive[w.key] {
			continue
		}
		if p, err := c.proc.read(w.key.pid); err == nil && p.start == w.key.start {
			continue
		}
		delete(c.workers, w.key)
		c.done[w.key] = true
		if err := c.emit(c.finish(w, &now)); err != nil {
			fmt.Fprintln(os.Stderr, "ghr-collect: write:", err)
		}
	}
	for k := range c.done {
		if p := procs[k.pid]; p == nil || p.start != k.start {
			delete(c.done, k)
		}
	}
}

func (c *Collector) newRunner(p *procInfo) *runner {
	r := &runner{key: procKey{p.pid, p.start}, cgroup: p.cgroup}
	exe := p.argv[0]
	if !filepath.IsAbs(exe) {
		if cwd, err := c.proc.cwd(p.pid); err == nil {
			exe = filepath.Join(cwd, exe)
		} else {
			exe = ""
		}
	}
	if exe == "" {
		r.identErr.add("runner_name:runner_dir_unknown", "identity:runner_dir_unknown")
		return r
	}
	r.dir = filepath.Dir(filepath.Dir(exe))
	var nameErr string
	r.name, nameErr = readRunnerName(r.dir)
	r.identErr.add(nameErr)
	if _, err := os.ReadDir(filepath.Join(r.dir, "_diag")); err != nil {
		r.identErr.add("identity:" + fileReason("_diag", err))
	} else {
		r.diagOK = true
	}
	return r
}

// checkRunner applies the support rules (topology only) and takes the
// poll's snapshot. Supported: cgroup v2, the cgroup leaf is a systemd
// .service, exactly one Listener in it, cgroup.procs readable. Other
// processes in the cgroup are job orphans (runner workload).
func (c *Collector) checkRunner(r *runner, listener *procInfo, listeners int, procs map[int]*procInfo, kids map[int][]int) {
	r.reasons, r.orphans, r.snap = nil, nil, nil
	switch {
	case r.cgroup == "":
		r.reasons.add("no_cgroup_v2")
		return
	case r.cgroup != listener.cgroup:
		r.reasons.add("cgroup_changed")
		return
	case !strings.HasSuffix(path.Base(r.cgroup), ".service"):
		r.reasons.add("cgroup_not_service")
		return
	case listeners > 1:
		r.reasons.add(fmt.Sprintf("cgroup_shared_by_listeners:%d", listeners))
		return
	}
	members, err := c.cg.procsOf(r.cgroup)
	if err != nil {
		r.reasons.add(fileReason("cgroup.procs", err))
		return
	}
	r.orphans = orphanMembers(listener, members, procs, kids)
	r.snap = c.cg.snapshot(r.cgroup)
	r.snap.poll = c.polls
}

// orphanMembers returns the cgroup members that are neither the Listener,
// an ancestor of it in the same cgroup, nor a descendant of it: processes a
// job disowned (reparented to systemd --user) that still run in the cgroup.
func orphanMembers(listener *procInfo, members []int, procs map[int]*procInfo, kids map[int][]int) []*procInfo {
	allowed := map[int]bool{listener.pid: true}
	for _, d := range descendants(listener.pid, kids) {
		allowed[d] = true
	}
	for p := procs[listener.ppid]; p != nil && p.cgroup == listener.cgroup && !allowed[p.pid]; p = procs[p.ppid] {
		allowed[p.pid] = true
	}
	var out []*procInfo
	for _, m := range members {
		if p, live := procs[m]; live && !allowed[m] {
			out = append(out, p)
		}
	}
	return out
}

func escapes(pid int, procs map[int]*procInfo, kids map[int][]int) bool {
	for _, d := range descendants(pid, kids) {
		p := procs[d]
		if slices.Contains(escapeCommands, p.argv0Base()) || slices.Contains(escapeCommands, p.comm) {
			return true
		}
	}
	return false
}

// admit starts tracking a Worker seen for the first time.
func (c *Collector) admit(p *procInfo, r *runner) *worker {
	w := &worker{
		key:    procKey{p.pid, p.start},
		runner: r,
		start:  time.Unix(c.btime, 0).Add(time.Duration(p.start) * time.Second / clockTicks).UTC(),
	}
	if c.polls == 1 {
		w.leftCensored = true
		w.setVoid("left_censored")
	}
	// Orphans older than the Worker may carry the previous job's load.
	// Orphans started after it are this job's own.
	n := 0
	for _, o := range r.orphans {
		if o.start < p.start {
			n++
		}
	}
	if n > 0 {
		w.reasons.add(fmt.Sprintf("preexisting_orphans:%d", n))
	}
	if !r.supported() {
		c.markUnsupported(w, r)
		return w
	}
	s := r.snap
	if !s.inode.ok {
		w.setVoid("cgroup_gone")
	}
	w.startSnap, w.lastSnap = s, s
	w.memPeak, w.swapPeak = s.anonShmem, s.swap
	return w
}

func (c *Collector) markUnsupported(w *worker, r *runner) {
	w.unsupported = true
	for _, reason := range r.reasons {
		w.setVoid(reason)
	}
}

// observe records one more alive poll of a Worker.
func (c *Collector) observe(w *worker, r *runner) {
	if !r.supported() {
		c.markUnsupported(w, r)
		return
	}
	if w.void != "" {
		return
	}
	s := r.snap
	switch {
	case !s.inode.ok:
		w.setVoid("cgroup_gone")
		return
	case s.inode.v != w.startSnap.inode.v:
		w.setVoid("cgroup_recreated")
		return
	}
	w.lastSnap = s
	w.memPeak = peak(w.memPeak, s.anonShmem)
	w.swapPeak = peak(w.swapPeak, s.swap)
}

// peak keeps the maximum of the samples. One failed sample makes the peak
// unknown for the whole job.
func peak(acc, sample val) val {
	switch {
	case !acc.ok:
		return acc
	case !sample.ok:
		return sample
	case sample.v > acc.v:
		return sample
	}
	return acc
}

// finish builds the job row. end is nil when the Worker is still running.
func (c *Collector) finish(w *worker, end *time.Time) jobRow {
	r := w.runner
	row := jobRow{
		V: schemaVersion, Type: "job", Host: c.host,
		RunnerName:   r.name,
		Start:        stamp(w.start),
		LeftCensored: w.leftCensored,
		Escaped:      w.escaped,
	}
	if end != nil {
		s := stamp(*end)
		row.End = &s
	}
	if w.void == "" && w.lastSnap.poll == w.startSnap.poll {
		// Start and end are the same reading: a zero-length window.
		w.setVoid("single_sample")
	}
	rs := slices.Clone(w.reasons)
	rs.add(r.identErr...)
	if r.diagOK {
		id := resolveIdentity(filepath.Join(r.dir, "_diag"), w.key.pid, w.start, &rs)
		row.Repo, row.RunID, row.RunAttempt, row.CheckRunID, row.JobName = id.repo, id.runID, id.runAttempt, id.checkRunID, id.jobName
	}
	if w.void == "" {
		a, b := w.startSnap, w.lastSnap
		row.CPUUserS = secs(delta(a.cpuUser, b.cpuUser, "cpu_user", &rs))
		row.CPUSysS = secs(delta(a.cpuSys, b.cpuSys, "cpu_sys", &rs))
		row.PSIMemSomeS = secs(delta(a.psiMemSome, b.psiMemSome, "psi_mem_some", &rs))
		row.PSIMemFullS = secs(delta(a.psiMemFull, b.psiMemFull, "psi_mem_full", &rs))
		row.PSICPUSomeS = secs(delta(a.psiCPUSome, b.psiCPUSome, "psi_cpu_some", &rs))
		row.MemAnonShmemPeak = ptr(w.memPeak, "mem_anon_shmem_peak", &rs)
		row.SwapPeak = ptr(w.swapPeak, "swap_peak", &rs)
		row.MemLimit = memLimit(b, &rs)
		row.Events = events(a, b, &rs)
	}
	switch {
	case w.unsupported:
		row.Status = statusUnsupported
	case len(rs) > 0:
		row.Status = statusPartial
	default:
		row.Status = statusComplete
	}
	row.Reasons = rs.list()
	return row
}

// delta returns b-a, or nil with a reason when either side is missing or
// the counter went backwards.
func delta(a, b val, field string, rs *reasonSet) *uint64 {
	switch {
	case !a.ok:
		rs.add(field + ":" + a.reason)
		return nil
	case !b.ok:
		rs.add(field + ":" + b.reason)
		return nil
	case b.v < a.v:
		rs.add(field + ":counter_reset")
		return nil
	}
	d := b.v - a.v
	return &d
}

func ptr(v val, field string, rs *reasonSet) *uint64 {
	if !v.ok {
		rs.add(field + ":" + v.reason)
		return nil
	}
	n := v.v
	return &n
}

func secs(usec *uint64) *float64 {
	if usec == nil {
		return nil
	}
	s := float64(*usec) / 1e6
	return &s
}

// memLimit is the smallest memory.max on the path. nil without a reason
// means no level has a limit.
func memLimit(s *snapshot, rs *reasonSet) *uint64 {
	limit := uint64(math.MaxUint64)
	for _, l := range s.levels {
		if !l.limit.ok {
			rs.add("mem_limit:" + l.path + ":" + l.limit.reason)
			return nil
		}
		limit = min(limit, l.limit.v)
	}
	if limit == math.MaxUint64 {
		return nil
	}
	return &limit
}

// events pairs the levels of two snapshots of the same cgroup (same path
// list, so same order) and returns the memory.events deltas per level.
func events(a, b *snapshot, rs *reasonSet) map[string]*eventRow {
	out := map[string]*eventRow{}
	for i, lb := range b.levels {
		la := a.levels[i]
		field := "events:" + lb.path + ":"
		mx := delta(la.events.max, lb.events.max, field+"max", rs)
		oom := delta(la.events.oom, lb.events.oom, field+"oom", rs)
		kill := delta(la.events.oomKill, lb.events.oomKill, field+"oom_kill", rs)
		if mx == nil || oom == nil || kill == nil {
			out[lb.path] = nil
			continue
		}
		out[lb.path] = &eventRow{Max: *mx, OOM: *oom, OOMKill: *kill}
	}
	return out
}

func (c *Collector) sortedRunners() []*runner {
	out := make([]*runner, 0, len(c.runners))
	for _, r := range c.runners {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *runner) int {
		if n := strings.Compare(a.dir+a.cgroup, b.dir+b.cgroup); n != 0 {
			return n
		}
		return a.key.pid - b.key.pid
	})
	return out
}

func (c *Collector) sortedWorkers() []*worker {
	out := make([]*worker, 0, len(c.workers))
	for _, w := range c.workers {
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b *worker) int { return a.start.Compare(b.start) })
	return out
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// readRunnerName reads agentName from <dir>/.runner (JSON with a BOM).
func readRunnerName(dir string) (*string, string) {
	b, err := os.ReadFile(filepath.Join(dir, ".runner"))
	if err != nil {
		return nil, "runner_name:" + fileReason(".runner", err)
	}
	var cfg struct {
		AgentName string `json:"agentName"`
	}
	b = []byte(strings.TrimPrefix(string(b), "\ufeff"))
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.AgentName == "" {
		return nil, "runner_name:parse:.runner"
	}
	return &cfg.AgentName, ""
}

// Rows. Field order follows the epic's schema.

type eventRow struct {
	Max     uint64 `json:"max"`
	OOM     uint64 `json:"oom"`
	OOMKill uint64 `json:"oom_kill"`
}

type jobRow struct {
	V                int                  `json:"v"`
	Type             string               `json:"type"`
	Host             string               `json:"host"`
	RunnerName       *string              `json:"runner_name"`
	Repo             *string              `json:"repo"`
	RunID            *string              `json:"run_id"`
	RunAttempt       *string              `json:"run_attempt"`
	CheckRunID       *string              `json:"check_run_id"`
	JobName          *string              `json:"job_name"`
	Start            string               `json:"start"`
	End              *string              `json:"end"`
	Status           string               `json:"status"`
	Reasons          []string             `json:"reasons"`
	LeftCensored     bool                 `json:"left_censored"`
	Escaped          bool                 `json:"escaped"`
	CPUUserS         *float64             `json:"cpu_user_s"`
	CPUSysS          *float64             `json:"cpu_sys_s"`
	MemAnonShmemPeak *uint64              `json:"mem_anon_shmem_peak_bytes"`
	SwapPeak         *uint64              `json:"swap_peak_bytes"`
	MemLimit         *uint64              `json:"mem_limit_bytes"`
	PSIMemSomeS      *float64             `json:"psi_mem_some_s"`
	PSIMemFullS      *float64             `json:"psi_mem_full_s"`
	PSICPUSomeS      *float64             `json:"psi_cpu_some_s"`
	Events           map[string]*eventRow `json:"events"`
}

type runnerRow struct {
	RunnerName  *string  `json:"runner_name"`
	Dir         string   `json:"dir"`
	Cgroup      string   `json:"cgroup"`
	ListenerPID int      `json:"listener_pid"`
	Status      string   `json:"status"`
	Reasons     []string `json:"reasons"`
}

type startRow struct {
	V         int         `json:"v"`
	Type      string      `json:"type"`
	Host      string      `json:"host"`
	Time      string      `json:"time"`
	BootID    string      `json:"boot_id"`
	IntervalS float64     `json:"interval_s"`
	Runners   []runnerRow `json:"runners"`
}

type stopRow struct {
	V      int    `json:"v"`
	Type   string `json:"type"`
	Host   string `json:"host"`
	Time   string `json:"time"`
	Reason string `json:"reason"`
}

package main

// Counter reads from a cgroup v2 tree. A value that cannot be read is
// recorded as a reason, never as 0.

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type cgroupFS struct{ root string }

func (c cgroupFS) dir(cg string) string {
	return filepath.Join(c.root, filepath.FromSlash(strings.TrimPrefix(cg, "/")))
}

// val is a counter that was either read (ok) or not (reason says why).
type val struct {
	v      uint64
	ok     bool
	reason string
}

func okVal(v uint64) val { return val{v: v, ok: true} }

// fileReason turns a read error into a stable reason string.
func fileReason(file string, err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return "missing:" + file
	}
	return "unreadable:" + file
}

type eventCounts struct {
	max, oom, oomKill val
}

// level is one cgroup on the path from the runner service up to (not
// including) the cgroup root.
type level struct {
	path   string
	events eventCounts
	limit  val // memory.max; "max" reads as math.MaxUint64
}

// snapshot is one read of a runner service cgroup.
type snapshot struct {
	poll       int // poll number the snapshot was taken in
	inode      val
	cpuUser    val // usec
	cpuSys     val // usec
	psiMemSome val // usec
	psiMemFull val // usec
	psiCPUSome val // usec
	anonShmem  val // bytes
	swap       val // bytes
	levels     []level
}

func (c cgroupFS) inode(cg string) val {
	st, err := os.Stat(c.dir(cg))
	if err != nil {
		return val{reason: fileReason("cgroup_dir", err)}
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return val{reason: "unreadable:cgroup_dir"}
	}
	return okVal(uint64(sys.Ino))
}

// readKV reads a "key value" file (cpu.stat, memory.stat, memory.events).
func (c cgroupFS) readKV(cg, file string) (map[string]uint64, string) {
	b, err := os.ReadFile(filepath.Join(c.dir(cg), file))
	if err != nil {
		return nil, fileReason(file, err)
	}
	out := make(map[string]uint64)
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		out[f[0]] = n
	}
	return out, ""
}

func pick(m map[string]uint64, reason, file, key string) val {
	if reason != "" {
		return val{reason: reason}
	}
	n, ok := m[key]
	if !ok {
		return val{reason: "parse:" + file + ":" + key}
	}
	return okVal(n)
}

// readPSI returns the "total=" value of the "some" and "full" lines.
func (c cgroupFS) readPSI(cg, file string) (some, full val) {
	b, err := os.ReadFile(filepath.Join(c.dir(cg), file))
	if err != nil {
		r := fileReason(file, err)
		return val{reason: r}, val{reason: r}
	}
	some = val{reason: "parse:" + file + ":some"}
	full = val{reason: "parse:" + file + ":full"}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, kv := range f[1:] {
			t, ok := strings.CutPrefix(kv, "total=")
			if !ok {
				continue
			}
			n, err := strconv.ParseUint(t, 10, 64)
			if err != nil {
				continue
			}
			switch f[0] {
			case "some":
				some = okVal(n)
			case "full":
				full = okVal(n)
			}
		}
	}
	return some, full
}

func (c cgroupFS) readSingle(cg, file string) val {
	b, err := os.ReadFile(filepath.Join(c.dir(cg), file))
	if err != nil {
		return val{reason: fileReason(file, err)}
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return val{reason: "parse:" + file}
	}
	return okVal(n)
}

// levelPaths lists cg and its ancestors, stopping below the cgroup root.
func levelPaths(cg string) []string {
	var out []string
	for p := path.Clean("/" + cg); p != "/" && p != "."; p = path.Dir(p) {
		out = append(out, p)
	}
	return out
}

func (c cgroupFS) readLevel(cg string) level {
	l := level{path: cg}
	ev, r := c.readKV(cg, "memory.events")
	l.events = eventCounts{
		max:     pick(ev, r, "memory.events", "max"),
		oom:     pick(ev, r, "memory.events", "oom"),
		oomKill: pick(ev, r, "memory.events", "oom_kill"),
	}
	b, err := os.ReadFile(filepath.Join(c.dir(cg), "memory.max"))
	switch {
	case err != nil:
		l.limit = val{reason: fileReason("memory.max", err)}
	case strings.TrimSpace(string(b)) == "max":
		l.limit = okVal(math.MaxUint64)
	default:
		n, perr := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if perr != nil {
			l.limit = val{reason: "parse:memory.max"}
		} else {
			l.limit = okVal(n)
		}
	}
	return l
}

func (c cgroupFS) snapshot(cg string) *snapshot {
	s := &snapshot{inode: c.inode(cg)}
	cpu, r := c.readKV(cg, "cpu.stat")
	s.cpuUser = pick(cpu, r, "cpu.stat", "user_usec")
	s.cpuSys = pick(cpu, r, "cpu.stat", "system_usec")
	s.psiMemSome, s.psiMemFull = c.readPSI(cg, "memory.pressure")
	s.psiCPUSome, _ = c.readPSI(cg, "cpu.pressure")
	mem, r := c.readKV(cg, "memory.stat")
	anon := pick(mem, r, "memory.stat", "anon")
	shmem := pick(mem, r, "memory.stat", "shmem")
	switch {
	case !anon.ok:
		s.anonShmem = anon
	case !shmem.ok:
		s.anonShmem = shmem
	default:
		s.anonShmem = okVal(anon.v + shmem.v)
	}
	s.swap = c.readSingle(cg, "memory.swap.current")
	for _, p := range levelPaths(cg) {
		s.levels = append(s.levels, c.readLevel(p))
	}
	return s
}

// procsOf reads cgroup.procs of cg.
func (c cgroupFS) procsOf(cg string) ([]int, error) {
	b, err := os.ReadFile(filepath.Join(c.dir(cg), "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	var out []int
	for _, f := range strings.Fields(string(b)) {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

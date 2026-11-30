package main

// Process discovery from a /proc tree. Everything here reads files that any
// user can read (stat, cmdline, cgroup), so the collector does not need to
// share a uid with the runner to find it.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// clockTicks is USER_HZ. Go cannot call sysconf(_SC_CLK_TCK) without cgo;
// it is 100 on every Linux architecture the runner supports.
const clockTicks = 100

type procInfo struct {
	pid    int
	ppid   int
	start  uint64 // field 22 of /proc/<pid>/stat, in clock ticks since boot
	comm   string
	argv   []string
	cgroup string // cgroup v2 path ("0::<path>"), "" when the process has none
}

// argv0Base is the base name of argv[0], or "" when argv is empty.
func (p *procInfo) argv0Base() string {
	if len(p.argv) == 0 {
		return ""
	}
	return filepath.Base(p.argv[0])
}

type procFS struct{ root string }

// scan reads every numeric entry under the proc root. A process that exits
// while it is read is skipped. Only a failure to list the root is an error.
func (p procFS) scan() (map[int]*procInfo, error) {
	ents, err := os.ReadDir(p.root)
	if err != nil {
		return nil, err
	}
	out := make(map[int]*procInfo, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		info, err := p.read(pid)
		if err != nil {
			continue
		}
		out[pid] = info
	}
	return out, nil
}

func (p procFS) read(pid int) (*procInfo, error) {
	dir := filepath.Join(p.root, strconv.Itoa(pid))
	raw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return nil, err
	}
	ppid, start, comm, err := parseStat(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s/stat: %w", dir, err)
	}
	info := &procInfo{pid: pid, ppid: ppid, start: start, comm: comm}
	if cmd, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil {
		cmd = bytes.TrimRight(cmd, "\x00")
		if len(cmd) > 0 {
			info.argv = strings.Split(string(cmd), "\x00")
		}
	}
	if cg, err := os.ReadFile(filepath.Join(dir, "cgroup")); err == nil {
		info.cgroup = parseCgroupV2(string(cg))
	}
	return info, nil
}

// parseStat parses /proc/<pid>/stat. comm may contain spaces and ')', so the
// fields after it are located from the last ')'.
func parseStat(s string) (ppid int, start uint64, comm string, err error) {
	open := strings.IndexByte(s, '(')
	end := strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return 0, 0, "", errors.New("malformed stat")
	}
	comm = s[open+1 : end]
	// After ") " the fields start at field 3 (state).
	f := strings.Fields(s[end+1:])
	// field 4 = ppid -> f[1]; field 22 = starttime -> f[19]
	if len(f) < 20 {
		return 0, 0, "", errors.New("short stat")
	}
	ppid, err = strconv.Atoi(f[1])
	if err != nil {
		return 0, 0, "", fmt.Errorf("ppid: %w", err)
	}
	start, err = strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return 0, 0, "", fmt.Errorf("starttime: %w", err)
	}
	return ppid, start, comm, nil
}

// parseCgroupV2 returns the path of the "0::" line, or "".
func parseCgroupV2(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func (p procFS) bootID() (string, error) {
	b, err := os.ReadFile(filepath.Join(p.root, "sys/kernel/random/boot_id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// btime is the boot time in seconds since the epoch, from /proc/stat.
func (p procFS) btime() (int64, error) {
	b, err := os.ReadFile(filepath.Join(p.root, "stat"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			return strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		}
	}
	return 0, errors.New("no btime in stat")
}

// cwd resolves /proc/<pid>/cwd. It needs the same uid as the process, or root.
func (p procFS) cwd(pid int) (string, error) {
	return os.Readlink(filepath.Join(p.root, strconv.Itoa(pid), "cwd"))
}

// children indexes processes by parent pid.
func children(procs map[int]*procInfo) map[int][]int {
	out := make(map[int][]int)
	for pid, p := range procs {
		out[p.ppid] = append(out[p.ppid], pid)
	}
	return out
}

// descendants returns every process below pid (pid itself excluded).
func descendants(pid int, kids map[int][]int) []int {
	var out []int
	stack := append([]int(nil), kids[pid]...)
	seen := map[int]bool{pid: true}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		stack = append(stack, kids[n]...)
	}
	return out
}

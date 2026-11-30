// Command ghr-collect writes one JSONL row per GitHub Actions job run by
// the self-hosted runners on this Linux host. See README.md.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	procRoot := flag.String("proc", "/proc", "proc filesystem root")
	cgRoot := flag.String("cgroup-root", "/sys/fs/cgroup", "cgroup v2 root")
	out := flag.String("out", "", "output JSONL file (default $XDG_STATE_HOME/ghr-collect/YYYY-MM.jsonl)")
	interval := flag.Duration("interval", time.Second, "poll interval")
	flag.Parse()
	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "ghr-collect: --interval must be > 0")
		os.Exit(2)
	}

	sink, err := newSink(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ghr-collect:", err)
		os.Exit(2)
	}
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	c := NewCollector(*procRoot, *cgRoot, host, *interval, time.Now, sink.write)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)

	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "ghr-collect: start:", err)
		os.Exit(1)
	}
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for {
		select {
		case s := <-sigs:
			if err := c.Stop(s.String()); err != nil {
				fmt.Fprintln(os.Stderr, "ghr-collect: stop:", err)
				os.Exit(1)
			}
			return
		case <-tick.C:
			if err := c.Poll(); err != nil {
				fmt.Fprintln(os.Stderr, "ghr-collect: poll:", err)
			}
		}
	}
}

// sink appends one JSON line per row. A fixed path is used when --out is
// given; otherwise the file name follows the UTC month of each row.
type sink struct {
	fixed string
	dir   string
	now   func() time.Time
}

func newSink(out string) (*sink, error) {
	if out != "" {
		return &sink{fixed: out, now: time.Now}, nil
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("no --out, no XDG_STATE_HOME and no home directory: %w", err)
		}
		state = filepath.Join(home, ".local", "state")
	}
	return &sink{dir: filepath.Join(state, "ghr-collect"), now: time.Now}, nil
}

func (s *sink) path() string {
	if s.fixed != "" {
		return s.fixed
	}
	return filepath.Join(s.dir, s.now().UTC().Format("2006-01")+".jsonl")
}

func (s *sink) write(row any) error {
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p := s.path()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	// One write call per row keeps rows whole under O_APPEND.
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

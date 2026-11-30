package main

// Job identity from the runner's _diag logs. These are internal log formats,
// not a contract, so the parser reads only what it needs and returns a
// reason instead of guessing when something is missing or ambiguous.
//
// Binding, both steps exact:
//   Runner_*.log  "Process started with process id <PID>"  (time = Worker start)
//                 next "Send job request message to worker for job <GUID>"
//                 cross-check: "Worker finished for job <GUID>" after
//                 "Finished process <PID>", when present
//   Worker_<time>.log  "Job message:" then the job message JSON with
//                 "jobId": "<GUID>"; identity from the top level of the
//                 github and job contexts.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type identity struct {
	repo       *string
	runID      *string
	runAttempt *string
	checkRunID *string
	jobName    *string
}

// startWindow is how far a log time may be from the Worker start time
// computed from /proc. It guards against pid reuse and picks candidate
// Worker logs by file name.
const startWindow = 5 * time.Minute

var (
	reLogTime     = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})Z `)
	reStarted     = regexp.MustCompile(`ProcessInvokerWrapper\] Process started with process id (\d+), waiting for process exit\.`)
	reFinished    = regexp.MustCompile(`ProcessInvokerWrapper\] Finished process (\d+) with exit code`)
	reSendJob     = regexp.MustCompile(`JobDispatcher\] Send job request message to worker for job ([0-9a-fA-F-]{36})\.`)
	reWorkerFin   = regexp.MustCompile(`JobDispatcher\] Worker finished for job ([0-9a-fA-F-]{36})\.`)
	reWorkerFile  = regexp.MustCompile(`^Worker_(\d{8}-\d{6})-utc\.log$`)
	jobMessageTag = "Job message:"
)

// readLines calls fn for each line of path; fn returns false to stop.
// Lines of any length are accepted.
func readLines(path string, fn func(line string) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 && !fn(strings.TrimRight(line, "\r\n")) {
			return nil
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func lineTime(line string) (time.Time, bool) {
	m := reLogTime.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02 15:04:05", m[1])
	return t.UTC(), err == nil
}

// listenerLogs lists Runner_*.log files that may cover a Worker started at
// start: files last written before that are skipped.
func listenerLogs(diagDir string, start time.Time) ([]string, error) {
	all, err := filepath.Glob(filepath.Join(diagDir, "Runner_*.log"))
	if err != nil {
		return nil, err
	}
	sort.Strings(all)
	var out []string
	for _, p := range all {
		if st, err := os.Stat(p); err == nil && st.ModTime().Before(start.Add(-startWindow)) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// findJobGUID binds a Worker pid to its job GUID through the Listener logs.
// It returns a reason instead of a GUID when the binding is not exact.
func findJobGUID(diagDir string, pid int, start time.Time) (string, string) {
	files, err := listenerLogs(diagDir, start)
	if err != nil {
		return "", "listener_log_glob"
	}
	if len(files) == 0 {
		return "", "no_listener_log"
	}
	want := fmt.Sprint(pid)
	var guids []string // one entry per matching start line; "" = no GUID line
	conflicts := 0
	for _, file := range files {
		inside := false // after a matching start line
		finished := false
		var send, fin string
		flush := func() {
			if inside {
				switch {
				case send != "" && fin != "" && send != fin:
					conflicts++
				case send != "":
					guids = append(guids, send)
				default:
					guids = append(guids, fin)
				}
			}
			inside, finished, send, fin = false, false, "", ""
		}
		err := readLines(file, func(line string) bool {
			if m := reStarted.FindStringSubmatch(line); m != nil {
				flush()
				if m[1] != want {
					return true
				}
				if t, ok := lineTime(line); ok && t.Sub(start).Abs() <= startWindow {
					inside = true
				}
				return true
			}
			if !inside {
				return true
			}
			if m := reSendJob.FindStringSubmatch(line); m != nil && send == "" && !finished {
				send = strings.ToLower(m[1])
			} else if m := reFinished.FindStringSubmatch(line); m != nil && m[1] == want {
				finished = true
			} else if m := reWorkerFin.FindStringSubmatch(line); m != nil && finished {
				fin = strings.ToLower(m[1])
				flush()
			}
			return true
		})
		flush()
		if err != nil {
			// The unreadable file may hold the pid: never pick around it.
			return "", "listener_log_unreadable"
		}
	}
	switch {
	case conflicts > 0:
		return "", "guid_conflict"
	case len(guids) == 0:
		return "", "pid_not_in_listener_log"
	case len(guids) > 1:
		return "", "pid_ambiguous_in_listener_log"
	case guids[0] == "":
		return "", "no_job_guid_for_pid"
	}
	return guids[0], ""
}

// workerLogs lists Worker_<UTC time>.log files whose name time is within
// startWindow of start.
func workerLogs(diagDir string, start time.Time) ([]string, error) {
	ents, err := os.ReadDir(diagDir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		m := reWorkerFile.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		t, err := time.Parse("20060102-150405", m[1])
		if err != nil || t.Sub(start).Abs() > startWindow {
			continue
		}
		out = append(out, filepath.Join(diagDir, e.Name()))
	}
	sort.Strings(out)
	return out, nil
}

// contextDict is the {"t": 2, "d": [{"k": ..., "v": ...}]} form of a context.
type contextDict struct {
	D []struct {
		K string          `json:"k"`
		V json.RawMessage `json:"v"`
	} `json:"d"`
}

// top returns the scalar value of key at the top level of the dictionary.
func (c contextDict) top(key string) (string, bool) {
	for _, e := range c.D {
		if e.K == key {
			return scalar(e.V)
		}
	}
	return "", false
}

type jobMessage struct {
	JobID          string  `json:"jobId"`
	JobDisplayName *string `json:"jobDisplayName"`
	ContextData    struct {
		GitHub contextDict `json:"github"`
		Job    contextDict `json:"job"`
	} `json:"contextData"`
}

// readJobMessage decodes the JSON that follows the "Job message:" line. A
// log that does not mention guid at all is not a candidate (nil, nil): that
// also keeps a log still being written by the next job out of the way.
func readJobMessage(file, guid string) (*jobMessage, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	text := string(b)
	if !strings.Contains(strings.ToLower(text), strings.ToLower(guid)) {
		return nil, nil
	}
	i := strings.Index(text, jobMessageTag)
	if i < 0 {
		return nil, fmt.Errorf("no %q line", jobMessageTag)
	}
	var msg jobMessage
	if err := json.NewDecoder(strings.NewReader(text[i+len(jobMessageTag):])).Decode(&msg); err != nil {
		return nil, fmt.Errorf("job message: %w", err)
	}
	return &msg, nil
}

// scalar returns the text of a JSON string or number. A number is returned
// verbatim, never through float64.
func scalar(raw json.RawMessage) (string, bool) {
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, `"`) {
		var out string
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", false
		}
		return out, true
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", false
	}
	return n.String(), true
}

// integerString turns "141790245154.0", "141790245154" or "1.41790245154E+11"
// into "141790245154" with exact decimal arithmetic. Non-integers fail.
func integerString(s string) (string, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || !r.IsInt() || r.Sign() < 0 {
		return "", false
	}
	return r.Num().String(), true
}

// identityFrom reads the identity fields of one job message.
func identityFrom(msg *jobMessage, rs *reasonSet) identity {
	var id identity
	id.jobName = msg.JobDisplayName
	if id.jobName == nil {
		rs.add("identity:no_job_name")
	}
	set := func(c contextDict, key string, dst **string) {
		v, ok := c.top(key)
		if !ok {
			rs.add("identity:no_" + key)
			return
		}
		*dst = &v
	}
	set(msg.ContextData.GitHub, "repository", &id.repo)
	set(msg.ContextData.GitHub, "run_id", &id.runID)
	set(msg.ContextData.GitHub, "run_attempt", &id.runAttempt)
	if raw, ok := msg.ContextData.Job.top("check_run_id"); !ok {
		rs.add("identity:no_check_run_id")
	} else if n, ok := integerString(raw); ok {
		id.checkRunID = &n
	} else {
		rs.add("identity:check_run_id_not_integer")
	}
	return id
}

// resolveIdentity binds a Worker (pid, start) to its job. When the binding
// fails every identity field stays nil and the reason goes into rs.
func resolveIdentity(diagDir string, pid int, start time.Time, rs *reasonSet) identity {
	guid, reason := findJobGUID(diagDir, pid, start)
	if reason != "" {
		rs.add("identity:" + reason)
		return identity{}
	}
	files, err := workerLogs(diagDir, start)
	if err != nil {
		rs.add("identity:" + fileReason("_diag", err))
		return identity{}
	}
	var hits []*jobMessage
	for _, f := range files {
		msg, err := readJobMessage(f, guid)
		if err != nil {
			// The log names this job but cannot be read: never pick
			// around it.
			rs.add("identity:worker_log_unreadable")
			return identity{}
		}
		if msg != nil && strings.EqualFold(msg.JobID, guid) {
			hits = append(hits, msg)
		}
	}
	switch len(hits) {
	case 0:
		rs.add("identity:no_worker_log_for_job")
		return identity{}
	case 1:
		return identityFrom(hits[0], rs)
	default:
		rs.add(fmt.Sprintf("identity:%d_worker_logs_for_job", len(hits)))
		return identity{}
	}
}

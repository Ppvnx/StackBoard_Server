package ledger

import (
	"context"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Activity Monitor (lib/process_activity.mjs): every process in a tree StackBoard owns, with its
// CPU and resident memory. The one place that scans ps. CPU is a DELTA of cumulative CPU time since
// the previous read — ps -o pcpu is a lifetime average that reads flat forever — so a process seen
// for the first time has cpu null.

// Host and session process names (lib/process_name.mjs). They contain a space, so they are matched
// before any basename is taken.
const (
	HostProcessName    = "StackBoard Server"
	SessionProcessName = "StackBoard Sessions"
)

// clientRe is the desktop client, which is in nobody's ledger.
var clientRe = regexp.MustCompile(`StackBoard\.app[\\/]Contents[\\/]MacOS[\\/]StackBoard|StackBoard\.exe`)

var kindOrder = []string{"host", "server", "pty_daemon", "session", "client", "child"}

// PsRow is one `ps -eo pid=,ppid=,rss=,time=,command=` line. RSS is bytes.
type PsRow struct {
	PID, PPID int
	RSS       int64
	CPUMs     int64
	Command   string
}

// LocalSession is a PTY the host holds itself (a Terminal chat, a login shell, a Manager): in no
// ledger, so its own manager names it.
type LocalSession struct {
	PID       int    `json:"pid"`
	Label     string `json:"label"`
	TaskID    *int64 `json:"task_id"`
	StartedAt int64  `json:"started_at"`
}

// ActivityRow is one row of GET /api/v2/processes/activity.
type ActivityRow struct {
	PID       int      `json:"pid"`
	PPID      int      `json:"ppid"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Command   string   `json:"command"`
	CPU       *float64 `json:"cpu"`
	RSS       int64    `json:"rss"`
	Depth     int      `json:"depth"`
	TaskID    *int64   `json:"task_id"`
	Label     *string  `json:"label"`
	StartedAt *int64   `json:"started_at"`
	Self      bool     `json:"self"`
}

// Activity is GET /api/v2/processes/activity.
type Activity struct {
	Rows      []ActivityRow `json:"rows"`
	SampledAt int64         `json:"sampled_at"`
	WindowMs  *int64        `json:"window_ms"`
	CPUCores  int           `json:"cpu_cores"`
	TotalMem  int64         `json:"total_mem"`
}

// Sample is one read's cumulative CPU times, the baseline of the next read's percentages.
type Sample struct {
	At  int64
	CPU map[int]int64
}

var cpuTimeRe = regexp.MustCompile(`^(?:(\d+)-)?(?:(\d+):)?(\d+):(\d+(?:\.\d+)?)$`)

// CPUMsOf parses `ps -o time` ([DD-][HH:]MM:SS[.ss], minutes unbounded on BSD) to milliseconds.
func CPUMsOf(t string) (int64, bool) {
	m := cpuTimeRe.FindStringSubmatch(strings.TrimSpace(t))
	if m == nil {
		return 0, false
	}
	f := func(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }
	return int64(math.Round(((f(m[1])*24+f(m[2]))*60+f(m[3]))*60_000 + f(m[4])*1000)), true
}

var psLineRe = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\d+)\s+(\S+)\s+(.+)$`)

// ParsePs reads ps output; lines it cannot parse are dropped, never guessed. RSS arrives in KiB.
func ParsePs(text string) []PsRow {
	var rows []PsRow
	for _, line := range strings.Split(text, "\n") {
		m := psLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		cpu, ok := CPUMsOf(m[4])
		if !ok {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		ppid, _ := strconv.Atoi(m[2])
		rss, _ := strconv.ParseInt(m[3], 10, 64)
		rows = append(rows, PsRow{pid, ppid, rss * 1024, cpu, m[5]})
	}
	return rows
}

// ProcessName is what Activity Monitor calls a process: the executable file's name.
func ProcessName(command string) string {
	for _, n := range []string{HostProcessName, SessionProcessName} {
		if strings.HasPrefix(command, n) || strings.Contains(command, "/"+n) || strings.Contains(command, `\`+n) {
			return n
		}
	}
	argv0, _, _ := strings.Cut(command, " ")
	if i := strings.LastIndexAny(argv0, `/\`); i >= 0 && i < len(argv0)-1 {
		return argv0[i+1:]
	}
	return argv0
}

type tagMeta struct {
	startedAt *int64
	taskID    *int64
	label     *string
	self      bool
}

// BuildActivity turns one ps scan into rows in TREE order (a root, then its descendants by pid, each
// with its depth), keeping only StackBoard's trees: the ledger's hosts and daemons, the PTYs held
// in-process, this process, the desktop client, and every descendant of those. Returns the sample to
// pass back as previous on the next read.
func BuildActivity(ps []PsRow, procs Processes, local []LocalSession, previous *Sample, selfPID int, now int64) ([]ActivityRow, *int64, *Sample) {
	byPid := make(map[int]PsRow, len(ps))
	children := map[int][]int{}
	for _, r := range ps {
		byPid[r.PID] = r
		children[r.PPID] = append(children[r.PPID], r.PID)
	}
	kinds := map[int]string{}
	meta := map[int]tagMeta{}
	var tagged []int // insertion order, like a JS Map's keys
	tag := func(pid int, kind string, m tagMeta) {
		if _, ok := byPid[pid]; ok {
			if _, done := kinds[pid]; !done {
				kinds[pid], meta[pid] = kind, m
				tagged = append(tagged, pid)
			}
		}
	}
	ptr := func(v int64) *int64 { return &v }
	for _, h := range procs.Hosts {
		tag(h.PID, "host", tagMeta{startedAt: ptr(h.StartedAt), self: h.Self})
		tag(h.WorkerPID, "server", tagMeta{startedAt: ptr(h.StartedAt), self: h.Self})
	}
	for _, d := range procs.PtyDaemons {
		tag(d.PID, "pty_daemon", tagMeta{startedAt: ptr(d.StartedAt), self: d.Connected})
		for _, s := range d.Sessions {
			tag(s.PID, "session", tagMeta{startedAt: ptr(s.StartedAt), taskID: s.TaskID})
		}
	}
	for _, s := range local {
		label := s.Label
		tag(s.PID, "session", tagMeta{startedAt: ptr(s.StartedAt), taskID: s.TaskID, label: &label})
	}
	tag(selfPID, "server", tagMeta{self: true})
	for _, r := range ps {
		if clientRe.MatchString(r.Command) {
			tag(r.PID, "client", tagMeta{})
		}
	}

	hasTaggedAncestor := func(pid int) bool {
		p := byPid[pid].PPID
		for steps := 0; steps <= len(ps); steps++ { // bounded: ps never has a cycle, but a loop must not hang a request
			r, ok := byPid[p]
			if !ok {
				return false
			}
			if _, t := kinds[p]; t {
				return true
			}
			p = r.PPID
		}
		return false
	}
	var roots []int
	for _, pid := range tagged {
		if !hasTaggedAncestor(pid) {
			roots = append(roots, pid)
		}
	}
	slices.SortStableFunc(roots, func(a, b int) int {
		if d := slices.Index(kindOrder, kinds[a]) - slices.Index(kindOrder, kinds[b]); d != 0 {
			return d
		}
		return a - b
	})

	rows := []ActivityRow{}
	seen := map[int]bool{}
	var visit func(pid, depth int)
	visit = func(pid, depth int) {
		if seen[pid] {
			return
		}
		seen[pid] = true
		r := byPid[pid]
		m := meta[pid]
		kind := kinds[pid]
		if kind == "" {
			kind = "child"
		}
		rows = append(rows, ActivityRow{
			PID: pid, PPID: r.PPID, Kind: kind, Name: ProcessName(r.Command), Command: r.Command,
			CPU: cpuPercent(previous, pid, r.CPUMs, now), RSS: r.RSS, Depth: depth,
			TaskID: m.taskID, Label: m.label, StartedAt: m.startedAt, Self: m.self,
		})
		kids := slices.Clone(children[pid])
		slices.Sort(kids)
		for _, c := range kids {
			visit(c, depth+1)
		}
	}
	for _, pid := range roots {
		visit(pid, 0)
	}

	var window *int64
	if previous != nil {
		window = ptr(now - previous.At)
	}
	sample := &Sample{At: now, CPU: make(map[int]int64, len(ps))}
	for _, r := range ps {
		sample.CPU[r.PID] = r.CPUMs
	}
	return rows, window, sample
}

func cpuPercent(previous *Sample, pid int, cpuMs, now int64) *float64 {
	if previous == nil {
		return nil
	}
	was, ok := previous.CPU[pid]
	elapsed := now - previous.At
	if !ok || elapsed <= 0 {
		return nil
	}
	v := math.Round(float64(max(0, cpuMs-was))/float64(elapsed)*1000) / 10
	return &v
}

// sampler holds the previous read's sample. Losing it costs one tick of cpu null and nothing else.
var sampler struct {
	sync.Mutex
	last *Sample
}

// ReadActivity runs ONE ps scan and builds the rows against the previous read. No ps (Windows), or
// one slower than 10 s, answers no rows rather than an error.
func ReadActivity(procs Processes, local []LocalSession) Activity {
	text := ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// -ww so a long argv is not cut to the terminal width.
	if out, err := exec.CommandContext(ctx, "ps", "-ww", "-eo", "pid=,ppid=,rss=,time=,command=").Output(); err == nil && len(out) <= 8<<20 {
		text = string(out)
	}
	now := time.Now().UnixMilli()
	sampler.Lock()
	rows, window, sample := BuildActivity(ParsePs(text), procs, local, sampler.last, os.Getpid(), now)
	sampler.last = sample
	sampler.Unlock()
	return Activity{Rows: rows, SampledAt: now, WindowMs: window, CPUCores: runtime.NumCPU(), TotalMem: totalMem()}
}

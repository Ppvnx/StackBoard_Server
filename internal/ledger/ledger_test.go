package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The file is byte-compatible with lib/process_ledger.mjs: JSON.stringify({kind, pid, started_at,
// ...record}) — compact, those three keys first, then the record's keys in the writer's order.
func TestRowBytes(t *testing.T) {
	dir := t.TempDir()
	h := RegisterProcessIn(dir, "host", Host{WorkerPID: 5, Port: 8442, Mode: "prod", Root: "/opt/sb & <co>"})
	file := filepath.Join(dir, fmt.Sprintf("host-%d.json", os.Getpid()))
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(fmt.Sprintf(`^\{"kind":"host","pid":%d,"started_at":\d{13},"worker_pid":5,"port":8442,"mode":"prod","root":"/opt/sb & <co>"\}$`, os.Getpid()))
	if !want.Match(b) {
		t.Errorf("host row: %s", b)
	}

	// Update replaces the body and keeps pid + started_at.
	started := regexp.MustCompile(`"started_at":\d+`).Find(b)
	h.Update(Host{WorkerPID: 6, Port: 8442, Mode: "prod", Root: "/r"})
	b2, _ := os.ReadFile(file)
	if !strings.Contains(string(b2), `"worker_pid":6`) || !strings.Contains(string(b2), string(started)) {
		t.Errorf("updated row: %s", b2)
	}

	// A build row has no worker_pid until one is attached (TS adds the key on update).
	RegisterProcessIn(dir, "build", Build{Root: "/r", Reason: "start"})
	bb, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("build-%d.json", os.Getpid())))
	if !strings.HasSuffix(string(bb), `,"root":"/r","reason":"start"}`) {
		t.Errorf("build row: %s", bb)
	}
	d := RegisterProcessIn(dir, "pty_daemon", PtyDaemon{Sock: "/s", Sessions: []Session{}})
	db, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("pty_daemon-%d.json", os.Getpid())))
	if !strings.HasSuffix(string(db), `,"sock":"/s","sessions":[]}`) {
		t.Errorf("daemon row: %s", db)
	}
	task := int64(42)
	d.Update(PtyDaemon{Sock: "/s", Sessions: []Session{{Key: 7, PID: 201, TaskID: &task, StartedAt: 30}}})
	db, _ = os.ReadFile(filepath.Join(dir, fmt.Sprintf("pty_daemon-%d.json", os.Getpid())))
	if !strings.HasSuffix(string(db), `"sessions":[{"key":7,"pid":201,"task_id":42,"cwd":null,"started_at":30}]}`) {
		t.Errorf("daemon sessions: %s", db)
	}

	h.Unregister()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("unregister leaves the file")
	}
}

// The bounce row is a contract with the desktop client (test/bounce-ledger.test.mjs): bounce-<pid>.json,
// verb + numeric started_at, rewritten by the heartbeat, gone when the bounce ends.
func TestBounceRow(t *testing.T) {
	dir := t.TempDir()
	row := RegisterProcessIn(dir, "bounce", Bounce{Verb: "rebuild"})
	file := filepath.Join(dir, fmt.Sprintf("bounce-%d.json", os.Getpid()))
	var rec map[string]any
	b, _ := os.ReadFile(file)
	if err := json.Unmarshal(b, &rec); err != nil || rec["verb"] != "rebuild" {
		t.Fatalf("bounce row: %s", b)
	}
	if _, ok := rec["started_at"].(float64); !ok {
		t.Errorf("started_at must be a number: %s", b)
	}
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(file, old, old)
	row.Update(Bounce{Verb: "rebuild"})
	if st, _ := os.Stat(file); !st.ModTime().After(old) {
		t.Error("the heartbeat must rewrite the row")
	}
	row.Unregister()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("a finished bounce leaves nothing behind")
	}
}

// Checked against the TypeScript host's own buildActivity, recorded before that host was retired.
func TestActivityGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/activity_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name      string         `json:"name"`
		Ps        string         `json:"ps"`
		Processes Processes      `json:"processes"`
		Local     []LocalSession `json:"local"`
		SelfPid   int            `json:"selfPid"`
		Now       int64          `json:"now"`
		Previous  *struct {
			Ps  string `json:"ps"`
			Now int64  `json:"now"`
		} `json:"previous"`
		Out json.RawMessage `json:"out"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var prev *Sample
		if c.Previous != nil {
			_, _, prev = BuildActivity(ParsePs(c.Previous.Ps), c.Processes, nil, nil, 0, c.Previous.Now)
		}
		rows, window, _ := BuildActivity(ParsePs(c.Ps), c.Processes, c.Local, prev, c.SelfPid, c.Now)
		got, _ := json.Marshal(map[string]any{"rows": rows, "window_ms": window})
		var g, w any
		_ = json.Unmarshal(got, &g)
		_ = json.Unmarshal(c.Out, &w)
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %s\nwant %s", c.Name, got, c.Out)
		}
	}
}

func TestCPUMsOfAndName(t *testing.T) {
	for in, want := range map[string]int64{"  1:08.66": 68_660, "123:45.00": 7_425_000, "2:00:00": 7_200_000, "1-00:00:00": 86_400_000} {
		if got, ok := CPUMsOf(in); !ok || got != want {
			t.Errorf("CPUMsOf(%q) = %d %v", in, got, ok)
		}
	}
	for _, in := range []string{"-", "TIME", ""} {
		if _, ok := CPUMsOf(in); ok {
			t.Errorf("CPUMsOf(%q) must fail", in)
		}
	}
	for in, want := range map[string]string{
		"/opt/sb/bin/StackBoard Server /x/next start": "StackBoard Server",
		"StackBoard Sessions --x":                     "StackBoard Sessions",
		"/usr/libexec/logd":                           "logd",
		"node /x.mjs":                                 "node",
		`C:\tools\helper.exe --flag`:                  "helper.exe",
		"/trailing/":                                  "/trailing/",
	} {
		if got := ProcessName(in); got != want {
			t.Errorf("ProcessName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnnounceBounce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_PROCESSES", dir)
	done := AnnounceBounce("restart")
	file := filepath.Join(dir, fmt.Sprintf("bounce-%d.json", os.Getpid()))
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	old := st.ModTime().Add(-time.Minute)
	_ = os.Chtimes(file, old, old)
	time.Sleep(BounceHeartbeat + 500*time.Millisecond)
	if st, _ := os.Stat(file); !st.ModTime().After(old) {
		t.Error("the row is heartbeaten")
	}
	done()
	done()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("done removes the row")
	}
}

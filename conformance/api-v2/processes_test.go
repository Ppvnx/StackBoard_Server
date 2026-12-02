//go:build conformance

package apiv2

// The v2 processes group: the hosts and PTY daemons StackBoard started, off the process ledger, and
// the one manual way to stop a stray. The harness host's supervisor and daemon register in the ledger
// beside its temp STACKBOARD_DB, so "this host lists itself as self and its daemon as connected" is
// asserted against a REAL supervisor and daemon. Strays are throwaway processes with hand-written rows.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// procIdle is a process that lives until signalled; done yields the signal that ended it.
func procIdle(t *testing.T) (pid int, done <-chan syscall.Signal) {
	t.Helper()
	c := exec.Command("sleep", "100000")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill() })
	ch := make(chan syscall.Signal, 1)
	go func() {
		_ = c.Wait()
		ws, _ := c.ProcessState.Sys().(syscall.WaitStatus)
		ch <- ws.Signal()
	}()
	return c.Process.Pid, ch
}

// procDead is the pid of a process that has already exited.
func procDead(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

func procWriteRow(t *testing.T, kind string, rec J) {
	t.Helper()
	rec["kind"], rec["started_at"] = kind, time.Now().UnixMilli()
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(H.ProcessesDir, fmt.Sprintf("%s-%v.json", kind, rec["pid"])), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func procSignalled(t *testing.T, done <-chan syscall.Signal) syscall.Signal {
	t.Helper()
	select {
	case s := <-done:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("the process was never signalled")
		return 0
	}
}

func TestProcesses(t *testing.T) {
	t.Run("GET /api/v2/processes", func(t *testing.T) {
		t.Run("lists this host as self and its daemon as connected", func(t *testing.T) {
			r := Get(t, "/api/v2/processes")
			me := r.Get("hosts").Filter(func(h V) bool { return h.Get("self").Bool() })
			Eq(t, len(me), 1, r.Get("hosts").String())
			Eq(t, me[0].Get("mode"), "dev")
			Eq(t, me[0].Get("port"), H.Port)
			Eq(t, me[0].Get("pid"), H.HostPid, "the supervisor the harness spawned")
			mine := r.Get("pty_daemons").Filter(func(d V) bool { return d.Get("connected").Bool() })
			Eq(t, len(mine), 1, r.Get("pty_daemons").String())
			Eq(t, mine[0].Get("pid"), H.DaemonPid)
			Eq(t, mine[0].Get("sock"), H.PtySock)
		})

		t.Run("prunes a row whose process is gone", func(t *testing.T) {
			dead := procDead(t)
			procWriteRow(t, "pty_daemon", J{"pid": dead, "sock": "/nowhere.sock", "sessions": A{}})
			daemons := Get(t, "/api/v2/processes").Get("pty_daemons")
			True(t, !daemons.Some(func(d V) bool { return d.Get("pid").Is(dead) }), "dead row not listed")
			_, err := os.Stat(filepath.Join(H.ProcessesDir, fmt.Sprintf("pty_daemon-%d.json", dead)))
			True(t, os.IsNotExist(err), "and its file is gone")
		})
	})

	t.Run("DELETE /api/v2/processes/{kind}/{pid}", func(t *testing.T) {
		t.Run("stops a stray host through its supervisor and the row goes once it is dead", func(t *testing.T) {
			sup, done := procIdle(t)
			procWriteRow(t, "host", J{"pid": sup, "worker_pid": sup, "port": 1, "mode": "prod", "root": "/nowhere"})
			listed := Get(t, "/api/v2/processes").Get("hosts").Find(func(h V) bool { return h.Get("pid").Is(sup) })
			True(t, !listed.Null(), "stray listed")
			Eq(t, listed.Get("self"), false)

			stopped := API(t, "DELETE", fmt.Sprintf("/api/v2/processes/host/%d", sup), nil)
			Eq(t, stopped, J{"kind": "host", "pid": sup, "signalled": A{sup}})
			Eq(t, procSignalled(t, done), syscall.SIGTERM)
			Until(t, "row pruned", 8*time.Second, func() bool {
				return !Get(t, "/api/v2/processes").Get("hosts").Some(func(h V) bool { return h.Get("pid").Is(sup) })
			})
		})

		t.Run("signals an orphaned worker directly when its supervisor is already gone", func(t *testing.T) {
			worker, done := procIdle(t)
			deadSup := procDead(t)
			procWriteRow(t, "host", J{"pid": deadSup, "worker_pid": worker, "port": 2, "mode": "dev", "root": "/nowhere"})
			stopped := API(t, "DELETE", fmt.Sprintf("/api/v2/processes/host/%d", deadSup), nil)
			Eq(t, stopped.Get("signalled"), A{worker})
			Eq(t, procSignalled(t, done), syscall.SIGTERM)
		})

		t.Run("stops a stray daemon", func(t *testing.T) {
			d, done := procIdle(t)
			procWriteRow(t, "pty_daemon", J{"pid": d, "sock": "/stray.sock", "sessions": A{}})
			stopped := API(t, "DELETE", fmt.Sprintf("/api/v2/processes/pty_daemon/%d", d), nil)
			Eq(t, stopped.Get("signalled"), A{d})
			Eq(t, procSignalled(t, done), syscall.SIGTERM)
		})

		t.Run("409s this host and the connected daemon — those are `stackboard stop`'s", func(t *testing.T) {
			mine := Get(t, "/api/v2/processes")
			me := mine.Get("hosts").Find(func(h V) bool { return h.Get("self").Bool() })
			daemon := mine.Get("pty_daemons").Find(func(d V) bool { return d.Get("connected").Bool() })
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/processes/host/%d", me.Get("pid").Int()), nil).Status, 409)
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/processes/pty_daemon/%d", daemon.Get("pid").Int()), nil).Status, 409)
			True(t, Get(t, "/api/v2/version").Has("comparable"), "host still answering")
		})

		t.Run("404s a pid the ledger does not hold, and an unknown kind", func(t *testing.T) {
			// An alive pid that is NOT in the ledger must never be signalled.
			bystander, done := procIdle(t)
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/processes/host/%d", bystander), nil).Status, 404)
			select {
			case <-done:
				t.Fatal("bystander signalled")
			default:
			}
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/processes/cron/%d", bystander), nil).Status, 404)
			Eq(t, Do(t, "DELETE", "/api/v2/processes/host/abc", nil).Status, 400)
		})
	})

	t.Run("GET /api/v2/processes/activity", func(t *testing.T) {
		t.Run("lists this host's own tree with CPU and memory", func(t *testing.T) {
			first := Get(t, "/api/v2/processes/activity")
			True(t, first.Get("window_ms").Null(), "the first read of the process has nothing to be a delta against")
			True(t, first.Get("cpu_cores").Num() > 0)
			True(t, first.Get("total_mem").Num() > 0, "what an rss is a share of")

			// The harness host IS a supervisor + a worker in the ledger, so both are rows here — the
			// supervisor a root with the worker under it.
			rows := first.Get("rows")
			me := rows.Find(func(r V) bool { return r.Get("kind").Str() == "host" && r.Get("self").Bool() })
			True(t, !me.Null(), fmt.Sprintf("no self host row among %d rows", rows.Len()))
			Eq(t, me.Get("depth"), 0)
			worker := rows.Find(func(r V) bool { return r.Get("kind").Str() == "server" && r.Get("ppid").Is(me.Get("pid")) })
			True(t, !worker.Null(), "the worker is not under its supervisor")
			True(t, worker.Get("depth").Num() > me.Get("depth").Num())
			True(t, worker.Get("rss").Num() > 0, "a live worker has resident memory")

			// A second read covers the span since the first, so the percentages exist.
			second := Get(t, "/api/v2/processes/activity")
			True(t, second.Get("window_ms").Num() > 0)
			True(t, second.Get("sampled_at").Num() >= first.Get("sampled_at").Num())
			again := second.Get("rows").Find(func(r V) bool { return r.Get("pid").Is(worker.Get("pid")) })
			Eq(t, again.Get("cpu").Type(), "number")
			True(t, again.Get("cpu").Num() >= 0)
		})

		t.Run("answers a closed tree — every row is a root or hangs off one listed above it", func(t *testing.T) {
			rows := Get(t, "/api/v2/processes/activity").Get("rows")
			seen := map[int64]bool{}
			for _, r := range rows.Arr() {
				if r.Get("depth").Num() > 0 {
					True(t, seen[r.Get("ppid").Int()], fmt.Sprintf("pid %d (%s) has no parent above it", r.Get("pid").Int(), r.Get("name").Str()))
				}
				seen[r.Get("pid").Int()] = true
			}
			True(t, rows.Some(func(r V) bool { return r.Get("depth").Num() == 0 }), "no roots at all")
		})
	})
}

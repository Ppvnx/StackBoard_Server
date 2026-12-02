package cron

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func p(n int64) *int64 { return &n }

func due(t *testing.T, expr string, last *int64, now int64) bool {
	t.Helper()
	ok, err := Due(expr, last, now)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// cron-expr.test.mjs, pinned.
func TestDue(t *testing.T) {
	m0 := time.Now().Truncate(time.Minute)
	minute0 := time.Date(m0.Year(), m0.Month(), m0.Day(), m0.Hour(), m0.Minute(), 0, 0, time.Local).Unix()

	if !due(t, "* * * * *", p(minute0-30), minute0+5) || due(t, "* * * * *", p(minute0), minute0+5) ||
		due(t, "* * * * *", p(minute0+1), minute0+59) || !due(t, "* * * * *", nil, minute0+59) {
		t.Fatal("5-field: due once per minute, deduped on last start")
	}
	if due(t, "*/30 * * * * *", p(minute0+1), minute0+29) || !due(t, "*/30 * * * * *", p(minute0+1), minute0+30) ||
		due(t, "*/30 * * * * *", p(minute0+30), minute0+59) {
		t.Fatal("6-field */30 fires at :00 and :30 only")
	}
	if sub, _ := FiresSubMinute("*/30 * * * * *"); !sub {
		t.Fatal("sub-minute")
	}
	if sub, _ := FiresSubMinute("* * * * *"); sub {
		t.Fatal("not sub-minute")
	}
	d := time.Unix(minute0, 0)
	expr := fmt.Sprintf("%d * * * *", (d.Minute()+30)%60)
	if due(t, expr, p(minute0-60), minute0+59) {
		t.Fatal("an hourly job is not due mid-hour")
	}
	next, _ := NextRuns(expr, 1, d)
	if !due(t, expr, p(minute0), next[0].Unix()+1) {
		t.Fatal("nextRuns agrees with Due")
	}
}

func TestValidateAndDays(t *testing.T) {
	for expr, want := range map[string]string{
		"0 0 1 1 *":   "",
		"not a cron":  "cron must have 5 or 6 fields: [second] minute hour day month weekday",
		"60 * * * *":  `out of range (0-59) in "60"`,
		"* * * * 8":   `out of range (0-7) in "8"`,
		"*/0 * * * *": `invalid step in "*/0"`,
		"a * * * *":   `invalid field "a"`,
	} {
		if got := Validate(expr); got != want {
			t.Errorf("%q: %q", expr, got)
		}
	}
	// dow 7 = Sunday; both day fields restricted ⇒ OR.
	sun := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local) // a Sunday
	if !due(t, "0 9 * * 7", p(sun.Unix()-60), sun.Unix()) {
		t.Fatal("dow 7 is Sunday")
	}
	if !due(t, "0 9 15 * 0", p(sun.Unix()-60), sun.Unix()) {
		t.Fatal("dom OR dow when both are restricted")
	}
	if due(t, "0 9 15 * *", p(sun.Unix()-60), sun.Unix()) {
		t.Fatal("dow * ⇒ dom governs")
	}
}

func TestEngineSeedRunPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	e := &Engine{DB: d, Settings: st.Get}

	// A retired builtin and an extension's row: the first is pruned, the second spared until loaded.
	_, _ = d.Exec(`INSERT INTO cron_job (key, kind, name, schedule, enabled) VALUES ('builtin:morning-warm', 'builtin', 'x', '* * * * *', 1), ('ext:x:y', 'builtin', 'y', '* * * * *', 1)`)
	jobs, err := e.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, j := range jobs {
		keys[j.Key] = true
	}
	if keys["builtin:morning-warm"] || !keys["ext:x:y"] || !keys["builtin:groom"] || len(jobs) != len(known)+1 {
		t.Fatalf("seeded %v", keys)
	}

	ran := make(chan struct{}, 1)
	Register("builtin:groom", "*/5 * * * *", func(_ context.Context, log func(string)) error {
		log("ranked")
		ran <- struct{}{}
		return nil
	})
	defer Unregister("builtin:groom")
	var groom *Job
	for _, j := range jobs {
		if j.Key == "builtin:groom" {
			groom = j
		}
	}
	res := e.RunBuiltinsNow(ctx, []string{"builtin:groom", "builtin:nope"})
	<-ran
	if *res[0].Status != "success" || res[0].Log != "ranked\n" || res[1].Status != nil {
		t.Fatalf("%+v", res)
	}

	cmd, _ := e.CreateCommand(ctx, "echo", "0 0 1 1 *", "echo hi; exit 3")
	e.runJob(ctx, cmd)
	cmd, _ = e.Get(ctx, cmd.ID)
	runs, _ := e.Runs(ctx, cmd.ID, 5)
	if *cmd.LastStatus != "failed" || *cmd.LastExitCode != 3 || *runs[0].Log != "hi\n" {
		t.Fatalf("%+v %+v", cmd, runs)
	}
	if ok, _ := e.Delete(ctx, groom.ID); ok {
		t.Fatal("a builtin cannot be deleted")
	}
}

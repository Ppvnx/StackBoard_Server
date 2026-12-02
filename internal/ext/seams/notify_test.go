package seams

import (
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// host.notify's fix.key, end to end through the seam: one extension's keyed faults share ONE item, and
// the key is that extension's — another extension's "okta" files its own.
func TestNotifyFixKeyIsPerExtension(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st, err := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	prev := notify.Default()
	notify.Use(&notify.Service{DB: d, Bus: bus.New(), Settings: st.Get})
	t.Cleanup(func() { notify.Use(prev) })

	fix := func() *ext.Fix { return &ext.Fix{Title: "Sign in to StackAdapt Portal", Key: "okta"} }
	Notify(ext.Notification{Ext: "stackadapt", Type: "extension_setup", Once: "Okta down", Title: "Okta down", Fix: fix()})
	Notify(ext.Notification{Ext: "stackadapt", Type: "session_crashed", Once: "AWS down", Title: "AWS down", Fix: fix()})
	Notify(ext.Notification{Ext: "elsewhere", Type: "session_crashed", Once: "Other down", Title: "Other down", Fix: fix()})

	var items, sharers int
	_ = d.QueryRow(`SELECT COUNT(*) FROM action_item WHERE status = 'pending'`).Scan(&items)
	_ = d.QueryRow(`SELECT COUNT(*) FROM notification n JOIN action_item i ON i.id = n.action_item_id
                     WHERE i.source_ref = 'key:stackadapt:okta'`).Scan(&sharers)
	if items != 2 || sharers != 2 {
		t.Fatalf("pending items %d (want stackadapt's one + elsewhere's one), on stackadapt's item %d", items, sharers)
	}
}

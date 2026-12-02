package terminal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

// A login shell end to end over the WebSocket: seed, typed input streamed back with contiguous
// offsets, a dead id still upgrades with running:false, and a stop ends the socket with an exit frame.
func TestShellOverWebSocket(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	dir := t.TempDir()
	sqlDB, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`INSERT INTO repo (name, path) VALUES ('r', ?)`, dir); err != nil {
		t.Fatal(err)
	}
	m := New(sqlDB)
	mux := http.NewServeMux()
	m.Register(mux)
	RegisterWS(mux, map[string]Source{"terminals": m})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s, err := m.Start(1, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http", "ws", 1)+"/api/terminals/"+strconv.FormatInt(s.id, 10)+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	type frame struct {
		T       string `json:"t"`
		Key     int64  `json:"key"`
		Data    string `json:"data"`
		Offset  int64  `json:"offset"`
		Running bool   `json:"running"`
		Status  string `json:"status"`
	}
	read := func() frame {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f frame
		_ = json.Unmarshal(b, &f)
		return f
	}
	seed := read()
	if seed.T != "buffer" || seed.Key != s.id || !seed.Running {
		t.Fatalf("seed %+v", seed)
	}
	end := seed.Offset
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"input","data":"printf 'WS_%s\\n' OK\n"}`))
	var seen strings.Builder
	for !strings.Contains(seen.String(), "WS_OK") {
		f := read()
		if f.T != "data" {
			continue
		}
		if f.Offset != end {
			t.Fatalf("data at %d, want contiguous %d", f.Offset, end)
		}
		end += int64(len([]rune(f.Data)))
		seen.WriteString(f.Data)
	}

	dead, _, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http", "ws", 1)+"/api/terminals/999/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, b, _ := dead.Read(ctx)
	if !strings.Contains(string(b), `"running":false`) {
		t.Fatalf("dead seed %s", b)
	}
	dead.CloseNow()

	if !m.Stop(s.id) {
		t.Fatal("stop")
	}
	for {
		f := read()
		if f.T == "exit" {
			if f.Status != "stopped" {
				t.Fatalf("exit %+v", f)
			}
			break
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(m.List()) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(m.List()) != 0 {
		t.Fatal("a stopped shell leaves the list")
	}
}

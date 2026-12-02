package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

// TestQueryMatchesZod replays zod_query.json (gen_query.mjs: the TS host's own zod) through Query.
func TestQueryMatchesZod(t *testing.T) {
	b, err := os.ReadFile("testdata/zod_query.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Schema, Query string
		Data          map[string]any
		Issues        json.RawMessage
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/x?"+c.Query, nil)
		q := NewQuery(r)
		data := map[string]any{}
		switch c.Schema {
		case "page":
			p, _ := q.PageParams()
			if len(q.Issues()) == 0 {
				data["limit"] = float64(p.Limit)
				if p.Cursor != nil {
					data["cursor"] = *p.Cursor
				}
			}
		case "filter":
			if n, ok := q.Int("task_id", IntRule{Positive: true}); ok {
				data["task_id"] = float64(n)
			}
			if s, ok := q.String("role", 1); ok {
				data["role"] = s
			}
		}
		if c.Issues != nil {
			got := marshal(t, q.Issues())
			if !bytes.Equal(got, compact(t, c.Issues)) {
				t.Errorf("%s %q:\n got %s\nwant %s", c.Schema, c.Query, got, compact(t, c.Issues))
			}
			continue
		}
		if len(q.Issues()) > 0 {
			t.Errorf("%s %q: unexpected issues %v", c.Schema, c.Query, q.Issues())
			continue
		}
		gotData, _ := json.Marshal(data)
		wantData, _ := json.Marshal(c.Data)
		if !bytes.Equal(gotData, wantData) {
			t.Errorf("%s %q: got %s want %s", c.Schema, c.Query, gotData, wantData)
		}
	}
}

func marshal(t *testing.T, v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSpace(buf.Bytes())
}

func compact(t *testing.T, raw json.RawMessage) []byte {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestQueryErr(t *testing.T) {
	q := NewQuery(httptest.NewRequest("GET", "/x?limit=0", nil))
	_, err := q.PageParams()
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeInvalid || e.Message != "bad query parameters" {
		t.Fatalf("err = %v", err)
	}
	if _, err := ParsePageParams(httptest.NewRequest("GET", "/x", nil)); err != nil {
		t.Fatal(err)
	}
}

func TestPage(t *testing.T) {
	id := func(n int) string { return strconv.Itoa(n) }
	p := Page([]int{5, 4, 3}, 2, id)
	if len(p.Items) != 2 || p.NextCursor == nil || *p.NextCursor != "4" {
		t.Fatalf("over-fetched page = %+v", p)
	}
	p = Page([]int{5, 4}, 2, id)
	if len(p.Items) != 2 || p.NextCursor != nil {
		t.Fatalf("last page = %+v", p)
	}
	b, _ := json.Marshal(Page[int](nil, 10, id))
	if string(b) != `{"items":[],"next_cursor":null}` {
		t.Fatalf("empty page = %s", b)
	}
	b, _ = json.Marshal(Items[string](nil))
	if string(b) != `{"items":[]}` {
		t.Fatalf("empty collection = %s", b)
	}
}

func TestBool01(t *testing.T) {
	var v struct{ A, B, C, D Bool01 }
	if err := json.Unmarshal([]byte(`{"A":1,"B":0,"C":true,"D":false}`), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	if string(b) != `{"A":true,"B":false,"C":true,"D":false}` {
		t.Fatalf("got %s", b)
	}
	if err := json.Unmarshal([]byte(`{"A":2}`), &v); err == nil {
		t.Fatal("2 is not a bool")
	}
	var s Bool01
	if err := s.Scan(int64(1)); err != nil || !s {
		t.Fatalf("scan 1 = %v %v", s, err)
	}
	if err := s.Scan(int64(7)); err == nil {
		t.Fatal("7 is not 0/1")
	}
}

func TestMs(t *testing.T) {
	if Ms(1700000000) != 1700000000000 || MsOrNull(nil) != nil || *MsOrNull(I(2)) != 2000 {
		t.Fatal("Ms")
	}
	for in, want := range map[string]int64{
		"2024-01-02T03:04:05Z":          1704164645000,
		"2024-01-02T03:04:05.123+01:00": 1704161045123,
		"2024-01-02T03:04:05.000+0000":  1704164645000, // Jira
		"2024-01-02":                    1704153600000,
	} {
		if got := IsoMs(in); got == nil || *got != want {
			t.Errorf("IsoMs(%q) = %v, want %d", in, got, want)
		}
	}
	if IsoMs("") != nil || IsoMs("yesterday") != nil {
		t.Error("unparseable must be nil")
	}
}

func TestPathParams(t *testing.T) {
	r := httptest.NewRequest("GET", "/x", nil)
	for raw, ok := range map[string]bool{"7": true, "0": false, "-1": false, "1.5": false, "abc": false, "": false} {
		r.SetPathValue("id", raw)
		_, err := PathID(r, "id", "task")
		if (err == nil) != ok {
			t.Errorf("PathID(%q) err = %v", raw, err)
		}
	}
	r.SetPathValue("id", "abc")
	if _, err := PathID(r, "id", "task"); err.Error() != `invalid task id: "abc"` {
		t.Errorf("message = %v", err)
	}
	r.SetPathValue("name", "  ")
	if _, err := PathSlug(r, "name", "launcher name"); err == nil || err.Error() != "missing launcher name" {
		t.Errorf("blank slug = %v", err)
	}
	r.SetPathValue("name", " opus ")
	if s, _ := PathSlug(r, "name", "x"); s != "opus" {
		t.Errorf("slug = %q", s)
	}
}

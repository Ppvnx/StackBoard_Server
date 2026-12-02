package settings

import (
	"fmt"
	"testing"
)

func TestPython3Candidates(t *testing.T) {
	if got := fmt.Sprint(python3Candidates("darwin")); got != "[[python3] [/usr/bin/python3]]" {
		t.Errorf("posix: %s", got)
	}
	if got := fmt.Sprint(python3Candidates("windows")); got != "[[python] [py -3]]" {
		t.Errorf("windows: %s", got)
	}
}

func TestDefaultsMachineLeaves(t *testing.T) {
	d := Defaults(Env{Home: "/h", User: "Jane.Doe", Root: "/r", Python3: func() string { return "py" }, FCM: "/f.json"})
	got := fmt.Sprintln(d.Get("parent_dir"), d.Get("branch_prefix"), getPath(d, "asset_gen", "image_command"),
		getPath(d, "asset_gen", "split_command"), getPath(d, "notifications", "fcm_service_account"))
	if want := "/h/dev janedoe /r/scripts/imagen.sh py /r/scripts/split_icons.py /f.json\n"; got != want {
		t.Errorf("got %s", got)
	}
	if Defaults(Env{User: "..."}).Get("branch_prefix") != "stackboard" {
		t.Error("branch prefix fallback")
	}
}

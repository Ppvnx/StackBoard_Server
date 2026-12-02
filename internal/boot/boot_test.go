package boot

import (
	"context"
	"reflect"
	"testing"
)

func TestOrderOnceAndStop(t *testing.T) {
	defer StopAll()
	var got []string
	add := func(name string) {
		Add(name, func(context.Context) func() {
			got = append(got, "+"+name)
			return func() { got = append(got, "-"+name) }
		})
	}
	add("a")
	add("b")
	add("a") // duplicate name before RunAll: ignored once a is installed
	Add("boom", func(context.Context) func() { panic("x") })
	RunAll(context.Background())
	RunAll(context.Background())
	add("c") // after RunAll: installs at once
	StopAll()
	want := []string{"+a", "+b", "+c", "-c", "-b", "-a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

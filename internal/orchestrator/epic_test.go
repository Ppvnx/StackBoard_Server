package orchestrator

import (
	"reflect"
	"testing"
)

func TestParseSynthesis(t *testing.T) {
	trends, disc, acts := ParseSynthesis("x\r\n===TRENDS===\n a\n b \n===DISCUSSION===\n- one\n* two\n\n===ACTIONS===\n- do it\n")
	if trends != "a b" || !reflect.DeepEqual(disc, []string{"one", "two"}) || !reflect.DeepEqual(acts, []string{"do it"}) {
		t.Errorf("got %q %v %v", trends, disc, acts)
	}
}

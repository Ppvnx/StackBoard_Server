package connectslack

import (
	"regexp"
	"testing"
	"time"
)

// test/slack-oauth-nonce.test.mjs, re-expressed.

func TestNonceOnceOnly(t *testing.T) {
	var n Nonce
	v := n.Mint()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(v) {
		t.Fatal(v)
	}
	if !n.Consume(v) || n.Consume(v) {
		t.Fatal("accepted exactly once")
	}
}

func TestNonceRefusals(t *testing.T) {
	var n Nonce
	if n.Consume("deadbeef") {
		t.Fatal("nothing pending refuses everything")
	}
	v := n.Mint()
	if n.Consume("deadbeef") || n.Consume("") {
		t.Fatal("a foreign or empty state is refused")
	}
	if !n.Consume(v) {
		t.Fatal("a wrong guess does not kill the attempt in flight")
	}
	first := n.Mint()
	second := n.Mint()
	if first == second || n.Consume(first) || !n.Consume(second) {
		t.Fatal("only the newest attempt stands")
	}
}

func TestNonceExpires(t *testing.T) {
	at := time.Unix(1_000_000, 0)
	n := Nonce{now: func() time.Time { return at }}
	v := n.Mint()
	at = at.Add(ttl + time.Second)
	if n.Consume(v) {
		t.Fatal("expired")
	}
	at = at.Add(-ttl) // even back inside the window, the expired attempt was cleared
	if n.Consume(v) {
		t.Fatal("cleared on expiry")
	}
}

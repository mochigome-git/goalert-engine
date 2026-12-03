package realtime

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

func newTestClient() *Client {
	return CreateRealtimeClient("ref", "key", zap.NewNop())
}

func TestJoinReplyOkAndRefused(t *testing.T) {
	c := newTestClient()
	ok := make(chan error, 1)
	bad := make(chan error, 1)
	c.pendingJoins["b1"] = ok
	c.pendingJoins["b2"] = bad

	if !c.handleBroadcastFrame(map[string]any{
		"event": REPLY_EVENT, "topic": "realtime:service:alert-rules", "ref": "b1",
		"payload": map[string]any{"status": "ok", "response": map[string]any{}},
	}) {
		t.Fatal("ok reply not consumed")
	}
	if err := <-ok; err != nil {
		t.Fatalf("ok reply gave error %v", err)
	}

	c.handleBroadcastFrame(map[string]any{
		"event": REPLY_EVENT, "topic": "realtime:service:alert-rules", "ref": "b2",
		"payload": map[string]any{"status": "error", "response": map[string]any{"reason": "Unauthorized"}},
	})
	if err := <-bad; err == nil {
		t.Fatal("refused join gave no error")
	}
}

func TestReplyForPostgresJoinIsNotConsumed(t *testing.T) {
	c := newTestClient()
	if c.handleBroadcastFrame(map[string]any{"event": REPLY_EVENT, "ref": "1", "payload": map[string]any{"status": "ok"}}) {
		t.Fatal("reply with unknown ref must be left to the postgres_changes path")
	}
}

func TestBroadcastDispatch(t *testing.T) {
	c := newTestClient()
	got := make(chan string, 1)
	c.broadcastHandlers["realtime:service:alert-rules"] = func(event string, payload map[string]any) {
		got <- event + ":" + payload["table"].(string)
	}

	consumed := c.handleBroadcastFrame(map[string]any{
		"event": BROADCAST_EVENT, "topic": "realtime:service:alert-rules",
		"payload": map[string]any{
			"type": "broadcast", "event": "UPDATE",
			"payload": map[string]any{"table": "model_group", "operation": "UPDATE"},
		},
	})
	if !consumed {
		t.Fatal("broadcast not consumed")
	}
	select {
	case v := <-got:
		if v != "UPDATE:model_group" {
			t.Fatalf("got %q", v)
		}
	case <-time.After(time.Second):
		t.Fatal("handler not called")
	}
}

func TestLooksLikeJWT(t *testing.T) {
	if !looksLikeJWT("eyJhbGciOi.eyJpc3Mi.sig") {
		t.Fatal("JWT not recognised")
	}
	if looksLikeJWT("sb_secret_abc") {
		t.Fatal("non-JWT key treated as JWT")
	}
}

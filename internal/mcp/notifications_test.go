package mcp

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

type notificationsFakeBackend struct {
	fakeBackend
	enabled bool
}

func (b *notificationsFakeBackend) NotificationsEnabled() bool { return b.enabled }

// get_notifications is listed and callable only while the MCP notification
// channel is on.
func TestGetNotificationsExposedOnlyWhenEnabled(t *testing.T) {
	backend := &notificationsFakeBackend{}
	s := New(backend, "test")
	s.key = "test-key"
	defer s.Close()
	server := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	defer server.Close()
	call := func(body string) (int, []byte) {
		return post(t, server.Client(), server.URL+"/mcp", "POST", body, "test-key", "", "2025-06-18")
	}
	_, raw := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if bytes.Contains(raw, []byte("get_notifications")) {
		t.Fatalf("listed while off: %s", raw)
	}
	_, raw = call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_notifications","arguments":{}}}`)
	if !bytes.Contains(raw, []byte(`"error"`)) || len(backend.calls) != 0 {
		t.Fatalf("callable while off: %s calls %v", raw, backend.calls)
	}
	backend.enabled = true
	_, raw = call(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if !bytes.Contains(raw, []byte("get_notifications")) || !bytes.Contains(raw, []byte(`"after"`)) {
		t.Fatalf("not listed while on: %s", raw)
	}
	_, raw = call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_notifications","arguments":{"after":"latest","limit":5}}}`)
	if bytes.Contains(raw, []byte(`"error"`)) || len(backend.calls) != 1 {
		t.Fatalf("call while on: %s calls %v", raw, backend.calls)
	}
	_, raw = call(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_notifications","arguments":{"bogus":"x"}}}`)
	if !bytes.Contains(raw, []byte("Unknown argument")) {
		t.Fatalf("unknown argument accepted: %s", raw)
	}
}

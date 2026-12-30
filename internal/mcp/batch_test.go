package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// When the time of a batch is up, the call in progress is canceled, the
// calls after it are not run, and every request still gets its answer.
func TestBatchTimeoutAnswersEveryRequest(t *testing.T) {
	var calls atomic.Int32
	s := New(backendFunc(func(ctx context.Context, _ string, _ map[string]string) (any, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}), "test")
	s.key = "key"
	s.batchTimeout = 100 * time.Millisecond
	defer s.Close()
	batch := "[" + toolMessage(1, "list_quotas") + "," + toolMessage(2, "get_quota_events") + "," + toolMessage(3, "list_quotas") + "]"
	w := recordMCP(s, batch)
	var results []struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil || len(results) != 3 {
		t.Fatalf("batch: %s", w.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("backend called %d times, want 1", calls.Load())
	}
	for i, result := range results {
		if result.ID != i+1 || !result.Result.IsError || len(result.Result.Content) != 1 {
			t.Fatalf("batch item %+v", result)
		}
	}
	for _, result := range results[1:] {
		if !strings.Contains(result.Result.Content[0].Text, errBatchTimeout.Error()) {
			t.Fatalf("batch item not answered with the batch timeout: %+v", result)
		}
	}
}

// slowBody delays the first read of the body.
type slowBody struct {
	io.Reader
	delay time.Duration
	done  bool
}

func (b *slowBody) Read(p []byte) (int, error) {
	if !b.done {
		b.done = true
		time.Sleep(b.delay)
	}
	return b.Reader.Read(p)
}

func (b *slowBody) Close() error { return nil }

// The time of a batch includes reading the request, as the write timeout
// of the listener does. A single call is bounded by its own timeout only.
func TestBatchTimeoutCountsReadingTheRequest(t *testing.T) {
	var calls atomic.Int32
	s := New(backendFunc(func(context.Context, string, map[string]string) (any, error) {
		calls.Add(1)
		return map[string]bool{"ok": true}, nil
	}), "test")
	s.key = "key"
	s.batchTimeout = 50 * time.Millisecond
	defer s.Close()
	record := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Body = &slowBody{Reader: strings.NewReader(body), delay: 150 * time.Millisecond}
		req.Header.Set("Authorization", "Bearer key")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.serveHTTP(w, req)
		return w
	}
	w := record("[" + toolMessage(1, "list_quotas") + "]")
	if calls.Load() != 0 || !bytes.Contains(w.Body.Bytes(), []byte(errBatchTimeout.Error())) {
		t.Fatalf("slow batch: calls %d, body %s", calls.Load(), w.Body)
	}
	w = record(toolMessage(1, "list_quotas"))
	if calls.Load() != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"content"`)) || bytes.Contains(w.Body.Bytes(), []byte(`"isError"`)) {
		t.Fatalf("slow single call: calls %d, body %s", calls.Load(), w.Body)
	}
}

// A refresh in a batch has its full time, and the batch ends in time for
// its answer to be written.
func TestBatchTimeoutFitsTheListener(t *testing.T) {
	s := New(&fakeBackend{}, "test")
	defer s.Close()
	if s.batchTimeout != writeTimeout-batchWriteTime || s.refreshTimeout > s.batchTimeout {
		t.Fatalf("batch %v, refresh %v, write %v", s.batchTimeout, s.refreshTimeout, writeTimeout)
	}
}

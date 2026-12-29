package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// FetchResetRecords reads through a local server so the fetch and parse
// path is covered end to end instead of only the record processing.
func TestFetchResetRecords(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("kind") != "all" || r.URL.Query().Get("page") != "1" || r.URL.Query().Get("pageSize") != "10" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("request = %s accept = %q", r.URL, r.Header.Get("Accept"))
		}
		if got := r.Header.Get("User-Agent"); got != "Phoenix/test" {
			t.Errorf("user agent = %q", got)
		}
		fmt.Fprint(w, `{"ok":true,"data":{"items":[
			{"id":"1","kind":"reset_completed","resetType":"global"},
			{"kind":"reset_completed"},
			null,
			{"id":"2","kind":"reset_scheduled","resetType":"banked"}
		]}}`)
	}))
	defer server.Close()

	src := DidCodexReset
	src.RecordsURL = server.URL + "/openapi/v1/records?kind=all&page=1&pageSize=10"

	records, err := FetchResetRecords(context.Background(), src, nil, "Phoenix/test")
	if err != nil {
		t.Fatalf("FetchResetRecords: %v", err)
	}
	if len(records) != 2 || records[0].str("id") != "1" || records[1].str("resetType") != "banked" {
		t.Fatalf("records = %+v", records)
	}
}

func TestFetchResetRecordsErrors(t *testing.T) {
	src := DidCodexReset

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-status":
			w.WriteHeader(http.StatusBadGateway)
		case "/bad-payload":
			fmt.Fprint(w, `{"ok":false}`)
		case "/bad-json":
			fmt.Fprint(w, `{not json`)
		default:
			fmt.Fprint(w, `{"ok":true,"data":{"items":[]}}`)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name string
		path string
	}{
		{"non-200", "/bad-status"},
		{"not-ok payload", "/bad-payload"},
		{"malformed JSON", "/bad-json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src.RecordsURL = server.URL + tc.path
			if _, err := FetchResetRecords(ctx, src, nil, "Phoenix/test"); err == nil {
				t.Fatalf("FetchResetRecords(%s) unexpectedly succeeded", tc.path)
			}
		})
	}
}

// A transport failure (here: connection refused) must surface as an
// error instead of an empty record list.
func TestFetchResetRecordsTransportError(t *testing.T) {
	src := DidCodexReset
	src.RecordsURL = "http://127.0.0.1:1/openapi/v1/records?kind=all&page=1&pageSize=10"
	if _, err := FetchResetRecords(context.Background(), src, nil, "Phoenix/test"); err == nil {
		t.Fatal("FetchResetRecords unexpectedly succeeded")
	}
}

type cutBody struct{ io.Reader }

func (b *cutBody) Read(p []byte) (int, error) {
	if n, err := b.Reader.Read(p); err != io.EOF {
		return n, err
	}
	return 0, errors.New("connection reset")
}

func (b *cutBody) Close() error { return nil }

type cutTransport string

func (t cutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: &cutBody{strings.NewReader(string(t))}, Request: req}, nil
}

// A body cut off midway is reported as a read error, not as an answer
// that is wrong.
func TestFetchResetRecordsReportsReadError(t *testing.T) {
	client := &http.Client{Transport: cutTransport(`{"ok":true,"data":{"ite`)}
	_, err := FetchResetRecords(context.Background(), DidCodexReset, client, "Phoenix/test")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("err = %v", err)
	}
}

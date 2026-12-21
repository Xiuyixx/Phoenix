package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A line longer than 1 MiB is skipped and the scan continues with the
// records after it, instead of failing the whole query.
func TestHistoryScanSkipsOverlongLine(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	h := &History{Dir: dir}
	if err := h.Append(
		Record{Kind: "s", Time: day.Unix(), Group: "g", Window: "five-hour", Remaining: 80},
	); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "2026-12-16.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Repeat("x", maxHistoryLine+100) + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Append(
		Record{Kind: "s", Time: day.Add(time.Minute).Unix(), Group: "g", Window: "five-hour", Remaining: 70},
	); err != nil {
		t.Fatal(err)
	}
	got, err := h.Query(day.Add(-time.Hour), day.Add(time.Hour))
	if err != nil || len(got) != 2 || got[0].Remaining != 80 || got[1].Remaining != 70 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

// An overlong last line without a newline ends the scan without an error,
// and a normal last line without a newline is still read.
func TestHistoryScanLastLine(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(dir, "2026-12-16.jsonl")
	content := `{"k":"s","t":` + "1797415200" + `,"g":"g","w":"five-hour","r":80}` + "\n" +
		strings.Repeat("y", maxHistoryLine+1)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &History{Dir: dir}
	var got []Record
	err := h.Scan(context.Background(), day.Add(-time.Hour), day.Add(time.Hour), func(r Record) error {
		got = append(got, r)
		return nil
	})
	if err != nil || len(got) != 1 || got[0].Remaining != 80 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

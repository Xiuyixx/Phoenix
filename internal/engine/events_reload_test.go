package engine

import (
	"fmt"
	"testing"
	"time"
)

// The loop restarted after a panic opens the stores again: the events read
// back from the history replace the ones it already holds, once each and at
// most maxEvents of them.
func TestReopeningStoresKeepsEventsOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	e.addEvent("info", "test", "", "one")
	e.addEvent("info", "test", "", "two")
	if err := e.openStores(e.config()); err != nil {
		t.Fatal(err)
	}
	if got := testEventMessages(e); fmt.Sprint(got) != "[one two]" {
		t.Fatalf("events after reopening: %v", got)
	}

	for i := 0; i < maxEvents; i++ {
		c.add(time.Second)
		e.addEvent("info", "test", "", fmt.Sprintf("n%d", i))
	}
	if err := e.openStores(e.config()); err != nil {
		t.Fatal(err)
	}
	got := testEventMessages(e)
	if len(got) != maxEvents || got[0] != "n0" || got[len(got)-1] != fmt.Sprintf("n%d", maxEvents-1) {
		t.Fatalf("%d events after reopening, first %q last %q", len(got), got[0], got[len(got)-1])
	}
}

// An event recorded before the history was opened is not in it and is kept
// with the events read back, in time order.
func TestEventBeforeHistoryIsKeptInOrder(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	history := e.history
	e.history = nil
	e.addEvent("info", "test", "", "memory only")
	e.history = history
	c.add(time.Second)
	e.addEvent("info", "test", "", "stored")
	if err := e.openStores(e.config()); err != nil {
		t.Fatal(err)
	}
	if got := testEventMessages(e); fmt.Sprint(got) != "[memory only stored]" {
		t.Fatalf("events after opening: %v", got)
	}

	// The oldest event beyond maxEvents is the memory-only one.
	for i := 0; i < maxEvents; i++ {
		c.add(time.Second)
		e.addEvent("info", "test", "", fmt.Sprintf("n%d", i))
	}
	if err := e.openStores(e.config()); err != nil {
		t.Fatal(err)
	}
	got := testEventMessages(e)
	if len(got) != maxEvents || got[0] != "n0" || got[len(got)-1] != fmt.Sprintf("n%d", maxEvents-1) {
		t.Fatalf("%d events after reopening, first %q last %q", len(got), got[0], got[len(got)-1])
	}
}

func testEventMessages(e *Engine) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, ev := range e.events {
		out = append(out, ev.Message)
	}
	return out
}

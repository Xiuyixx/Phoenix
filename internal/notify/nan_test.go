package notify

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// A NaN or infinite reading is no reading: it does not enter the baseline,
// which JSON could not store, and the next real reading is the baseline.
func TestNonFiniteReadingIsSkipped(t *testing.T) {
	st := store.NewState()
	sender := &fakeSender{}
	a := alerts(config.Default(), sender)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	a.ProcessGroup(context.Background(), st, fiveHour(math.NaN(), reset), now)
	a.ProcessGroup(context.Background(), st, fiveHour(math.Inf(1), reset), now)
	if _, err := json.Marshal(st); err != nil {
		t.Fatal(err)
	}
	if ws := st.Groups["g"].Windows[quota.WindowFiveHour]; ws != nil {
		t.Fatalf("non-finite reading stored: %+v", ws)
	}
	a.ProcessGroup(context.Background(), st, fiveHour(70, reset), now.Add(time.Minute))
	ws := st.Groups["g"].Windows[quota.WindowFiveHour]
	if ws == nil || ws.Remaining != 70 || len(sender.sent) != 0 {
		t.Fatalf("ws=%+v sent=%+v", ws, sender.sent)
	}
}

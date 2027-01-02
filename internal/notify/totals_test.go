package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// totalOf builds a two-account 7-day total; weights are w1 and 1.
func totalOf(left1, left2, w1 float64, reset time.Time) Total {
	member := func(key string, left, weight float64) TotalMember {
		return TotalMember{Key: key, Weight: weight, Plan: "Plus", Window: quota.Window{
			ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: left, Reset: reset}}
	}
	return Total{Key: "codex|GPT|seven-day", Provider: "codex", Group: "GPT", WindowID: quota.WindowSevenDay,
		Members: []TotalMember{member("codex:1:codex:main", left1, w1), member("codex:2:codex:main", left2, 1)}}
}

func totalAlerts(sender Sender) *Alerts {
	cfg := config.Default()
	return alerts(cfg, sender)
}

func TestTotalBaselineThenWeightedDrop(t *testing.T) {
	bark := &fakeSender{}
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "notice low critical exhausted recovery reminder")}}})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	// First sight only records the baseline, even below a threshold.
	a.ProcessTotal(context.Background(), st, totalOf(10, 10, 1, reset), now)
	if len(bark.sent) != 0 {
		t.Fatalf("baseline sent %+v", bark.sent)
	}
	// Rise back, then a weighted drop: (0*3 + 40)/4 = 10% is low.
	a.ProcessTotal(context.Background(), st, totalOf(80, 80, 1, reset), now)
	bark.sent = nil // recovery of the rise, checked elsewhere
	a.ProcessTotal(context.Background(), st, totalOf(0, 40, 3, reset), now)
	// Weight change alone rebases without a notification.
	if len(bark.sent) != 0 {
		t.Fatalf("weight change sent %+v", bark.sent)
	}
	a.ProcessTotal(context.Background(), st, totalOf(0, 20, 3, reset), now) // (0+20)/4=5 critical
	if len(bark.sent) != 1 || !strings.Contains(bark.sent[0].Title, "GPT 合计") || !strings.Contains(bark.sent[0].Body, "合计剩余：5%（2 个账号加权平均）") {
		t.Fatalf("sent %+v", bark.sent)
	}
	if item := bark.sent[0].Items[0]; item.Scope != "total" || item.Type != "critical" || item.Account != "" || *item.RemainingPercent != 5 {
		t.Fatalf("item %+v", item)
	}
}

func TestTotalExhaustedOnlyWhenAllUsedUp(t *testing.T) {
	bark := &fakeSender{}
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "notice low critical exhausted")}}})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	a.ProcessTotal(context.Background(), st, totalOf(80, 80, 1, reset), now)
	a.ProcessTotal(context.Background(), st, totalOf(0, 80, 1, reset), now) // 40%: no alert
	if len(bark.sent) != 0 {
		t.Fatalf("0+80 sent %+v", bark.sent)
	}
	a.ProcessTotal(context.Background(), st, totalOf(0, 8, 1, reset), now) // 4%: critical, not exhausted
	if len(bark.sent) != 1 || bark.sent[0].Items[0].Type != "critical" {
		t.Fatalf("sent %+v", bark.sent)
	}
	a.ProcessTotal(context.Background(), st, totalOf(0, 0, 1, reset), now)
	if len(bark.sent) != 2 || bark.sent[1].Items[0].Type != "exhausted" || !strings.Contains(bark.sent[1].Body, "合计剩余：0%") {
		t.Fatalf("sent %+v", bark.sent)
	}
}

func TestTotalRecoveryModes(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{
		{config.RecoveryAll, 1},
		{config.RecoveryAfterExhausted, 1}, // seven-day default is all; set below
		{config.RecoveryOff, 0},
	} {
		bark := &fakeSender{}
		cfg := config.Default()
		cfg.RecoveryNotify.SevenDay = tc.mode
		a := alerts(cfg, &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "recovery")}}})
		st, now := store.NewState(), batchStart
		reset := now.Add(6 * 24 * time.Hour)
		a.ProcessTotal(context.Background(), st, totalOf(0, 0, 1, reset), now)
		a.ProcessTotal(context.Background(), st, totalOf(50, 50, 1, reset), now)
		if len(bark.sent) != tc.want {
			t.Errorf("%s after exhausted: %d sent", tc.mode, len(bark.sent))
		}
	}
	// after_exhausted stays quiet for a rise that was never exhausted.
	bark := &fakeSender{}
	cfg := config.Default()
	cfg.RecoveryNotify.SevenDay = config.RecoveryAfterExhausted
	a := alerts(cfg, &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "recovery")}}})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	a.ProcessTotal(context.Background(), st, totalOf(10, 10, 1, reset), now)
	a.ProcessTotal(context.Background(), st, totalOf(60, 60, 1, reset), now)
	if len(bark.sent) != 0 {
		t.Fatalf("after_exhausted without exhaustion sent %+v", bark.sent)
	}
	// A rise under RecoveryJump is no recovery.
	bark2 := &fakeSender{}
	a2 := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark2, Filter: filter("total", "recovery")}}})
	st2 := store.NewState()
	a2.ProcessTotal(context.Background(), st2, totalOf(50, 50, 1, reset), now)
	a2.ProcessTotal(context.Background(), st2, totalOf(53, 53, 1, reset), now)
	if len(bark2.sent) != 0 {
		t.Fatalf("small rise sent %+v", bark2.sent)
	}
}

func TestTotalReminderPerMemberReset(t *testing.T) {
	bark := &fakeSender{}
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "reminder")}}})
	st, now := store.NewState(), batchStart
	// Seven-day reminder default: has_remaining, 24h lead.
	soon, later := now.Add(20*time.Hour), now.Add(6*24*time.Hour)
	tot := totalOf(50, 50, 1, later)
	tot.Members[0].Window.Reset = soon
	a.ProcessTotal(context.Background(), st, tot, now) // baseline records due reminder
	if len(bark.sent) != 0 {
		t.Fatalf("baseline sent %+v", bark.sent)
	}
	// The second account's reset comes into the lead: one reminder for it.
	tot.Members[1].Window.Reset = now.Add(23 * time.Hour)
	a.ProcessTotal(context.Background(), st, tot, now)
	if len(bark.sent) != 1 || bark.sent[0].Items[0].Type != "reminder" || !strings.Contains(bark.sent[0].Title, "部分账号即将重置") {
		t.Fatalf("sent %+v", bark.sent)
	}
	a.ProcessTotal(context.Background(), st, tot, now)
	if len(bark.sent) != 1 {
		t.Fatalf("reminder repeated %+v", bark.sent)
	}
}

func TestTotalMemberChangeRebases(t *testing.T) {
	bark := &fakeSender{}
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("total", "notice low critical exhausted recovery")}}})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	a.ProcessTotal(context.Background(), st, totalOf(80, 80, 1, reset), now)
	// One account gone: the remaining total is a new baseline, no drop alert.
	one := totalOf(4, 80, 1, reset)
	one.Members = one.Members[:1]
	a.ProcessTotal(context.Background(), st, one, now)
	if len(bark.sent) != 0 {
		t.Fatalf("member change sent %+v", bark.sent)
	}
	if got := st.Totals[one.Key]; got == nil || len(got.Members) != 1 || got.NotifiedSeverity != SeverityCritical {
		t.Fatalf("baseline %+v", got)
	}
}

func TestTotalRetriesOnlyFailedHalf(t *testing.T) {
	bark, in := &fakeSender{fail: true}, &inbox{}
	f := filter("total", "critical")
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: f}}, Inbox: in.with(f)})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	a.ProcessTotal(context.Background(), st, totalOf(80, 80, 1, reset), now)
	a.ProcessTotal(context.Background(), st, totalOf(4, 4, 1, reset), now)
	if len(in.items) != 1 {
		t.Fatalf("inbox %s", in.types())
	}
	// Inside the retry gap nothing is tried again.
	a.ProcessTotal(context.Background(), st, totalOf(4, 4, 1, reset), now.Add(time.Minute))
	if in.tries != 1 {
		t.Fatalf("tries %d", in.tries)
	}
	bark.fail = false
	st = reload(t, st)
	a.ProcessTotal(context.Background(), st, totalOf(4, 4, 1, reset), now.Add(6*time.Minute))
	a.ProcessTotal(context.Background(), st, totalOf(4, 4, 1, reset), now.Add(12*time.Minute))
	if len(bark.sent) != 1 || len(in.items) != 1 {
		t.Fatalf("bark %d inbox %s", len(bark.sent), in.types())
	}
	// The other way: inbox fails, push is not repeated.
	bark2, in2 := &fakeSender{}, &inbox{err: errors.New("disk full")}
	a2 := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark2, Filter: f}}, Inbox: in2.with(f)})
	st2 := store.NewState()
	a2.ProcessTotal(context.Background(), st2, totalOf(80, 80, 1, reset), now)
	a2.ProcessTotal(context.Background(), st2, totalOf(4, 4, 1, reset), now)
	in2.err = nil
	a2.ProcessTotal(context.Background(), st2, totalOf(4, 4, 1, reset), now.Add(6*time.Minute))
	if len(bark2.sent) != 1 || len(in2.items) != 1 {
		t.Fatalf("bark %d inbox %s", len(bark2.sent), in2.types())
	}
}

// With no channel selecting the total, totals are recorded but never sent:
// the default configuration sends no total notification.
func TestTotalUnselectedIsRecordedNotSent(t *testing.T) {
	bark := &fakeSender{}
	channels := config.DefaultNotificationChannels()
	a := totalAlerts(&Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: &channels.Bark}}})
	st, now := store.NewState(), batchStart
	reset := now.Add(6 * 24 * time.Hour)
	a.ProcessTotal(context.Background(), st, totalOf(80, 80, 1, reset), now)
	a.ProcessTotal(context.Background(), st, totalOf(0, 0, 1, reset), now)
	a.ProcessTotal(context.Background(), st, totalOf(90, 90, 1, reset), now)
	if len(bark.sent) != 0 {
		t.Fatalf("default sent totals %+v", bark.sent)
	}
	if st.Totals["codex|GPT|seven-day"] == nil {
		t.Fatal("baseline must be recorded")
	}
}

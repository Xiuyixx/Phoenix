package notify

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

var forecastNow = time.Date(2027, 1, 2, 14, 0, 0, 0, time.UTC)

// forecastWindow is a window with remaining left that resets after d, or
// without a reset when d is zero.
func forecastWindow(id, label string, remaining float64, d time.Duration) quota.Window {
	w := quota.Window{ID: id, Label: label, Remaining: remaining}
	if d != 0 {
		w.Reset = forecastNow.Add(d)
	}
	return w
}

func forecastFive(remaining float64, d time.Duration) quota.Window {
	return forecastWindow(quota.WindowFiveHour, quota.LabelFiveHour, remaining, d)
}

func forecastWeek(remaining float64, d time.Duration) quota.Window {
	return forecastWindow(quota.WindowSevenDay, quota.LabelSevenDay, remaining, d)
}

func forecastMember(weight float64, w quota.Window, limits ...quota.Window) TotalMember {
	return TotalMember{Weight: weight, Window: w, Limits: limits}
}

func forecastAlerts(lang string) *Alerts {
	cfg := config.Default()
	cfg.Timezone = "UTC"
	return &Alerts{Cfg: cfg, Lang: lang}
}

func TestRecoverySteps(t *testing.T) {
	const h = time.Hour
	for _, tc := range []struct {
		name       string
		members    []TotalMember
		want       string
		incomplete bool
	}{
		{"one account", []TotalMember{forecastMember(1, forecastFive(0, 3*h), forecastWeek(42, 50*h))},
			"17:00 100", false},
		{"equal weights, apart", []TotalMember{forecastMember(1, forecastFive(0, 11*h)), forecastMember(1, forecastFive(0, h))},
			"15:00 50, 01:00 100", false},
		{"1:3, the light one first", []TotalMember{forecastMember(1, forecastFive(0, h)), forecastMember(3, forecastFive(0, 2*h))},
			"15:00 25, 16:00 100", false},
		{"1:3, the heavy one first", []TotalMember{forecastMember(1, forecastFive(0, 2*h)), forecastMember(3, forecastFive(0, h))},
			"15:00 75, 16:00 100", false},
		{"the same second is one step", []TotalMember{forecastMember(1, forecastFive(0, h)), forecastMember(1, forecastFive(0, h+300*time.Millisecond)), forecastMember(2, forecastFive(0, 2*h))},
			"15:00 50, 16:00 100", false},
		// The week is used up as well: that account recovers at the later
		// reset, so the other account's step comes first.
		{"the week is used up as well", []TotalMember{
			forecastMember(1, forecastFive(0, h), forecastWeek(0, 30*h)),
			forecastMember(1, forecastFive(0, 2*h), forecastWeek(5, 90*h))},
			"16:00 50, 20:00 100", false},
		{"the week resets before the 5 hours", []TotalMember{forecastMember(1, forecastWeek(0, h), forecastFive(0, 4*h))},
			"18:00 100", false},
		{"one time is not known", []TotalMember{forecastMember(1, forecastFive(0, h)), forecastMember(3, forecastFive(0, 0))},
			"15:00 25", true},
		{"no reset", []TotalMember{forecastMember(1, forecastFive(0, 0))}, "", true},
		{"a reset that passed unread", []TotalMember{forecastMember(1, forecastFive(0, -time.Minute))}, "", true},
		{"another window used up without a reset", []TotalMember{forecastMember(1, forecastFive(0, h), forecastWeek(0, 0))},
			"", true},
		{"hardly any weight is missing", []TotalMember{forecastMember(1e6, forecastFive(0, h)), forecastMember(1, forecastFive(0, 0))},
			"15:00 99.99", true},
	} {
		steps, incomplete := recoverySteps(tc.members, forecastNow)
		var parts []string
		for _, s := range steps {
			parts = append(parts, fmt.Sprintf("%s %g", s.at.Format("15:04"), s.percent))
		}
		if got := strings.Join(parts, ", "); got != tc.want || incomplete != tc.incomplete {
			t.Errorf("%s: got %q incomplete=%v, want %q incomplete=%v", tc.name, got, incomplete, tc.want, tc.incomplete)
		}
	}
}

func TestWaitText(t *testing.T) {
	for d, want := range map[time.Duration][2]string{
		time.Second:                   {"1 分钟后", "in 1m"},
		59*time.Minute + time.Second:  {"1 小时后", "in 1h"},
		3*time.Hour + 20*time.Minute:  {"3 小时 20 分钟后", "in 3h 20m"},
		51*time.Hour + 10*time.Minute: {"2 天 4 小时后", "in 2d 4h"},
	} {
		if zh, en := waitText(d, LangZH), waitText(d, LangEN); zh != want[0] || en != want[1] {
			t.Errorf("%v: %q, %q", d, zh, en)
		}
	}
}

// exhaustedTotal sends a total that falls from full to the members given
// and returns the exhausted message.
func exhaustedTotal(t *testing.T, lang string, members []TotalMember) Message {
	t.Helper()
	bark := &fakeSender{}
	a := forecastAlerts(lang)
	a.Sender = &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark,
		Filter: filter("total", "notice low critical exhausted")}}}
	st := store.NewState()
	total := Total{Key: "codex|GPT|five-hour", Provider: "codex", Group: "GPT", WindowID: quota.WindowFiveHour}
	full := total
	for i := range members {
		members[i].Key = fmt.Sprintf("codex:%d:codex:main", i+1)
		m := members[i]
		m.Window.Remaining = 80
		m.Limits = nil
		full.Members = append(full.Members, m)
	}
	a.ProcessTotal(context.Background(), st, full, forecastNow)
	total.Members = members
	a.ProcessTotal(context.Background(), st, total, forecastNow)
	if len(bark.sent) != 1 || bark.sent[0].Items[0].Type != SeverityExhausted {
		t.Fatalf("sent %+v", bark.sent)
	}
	return bark.sent[0]
}

func TestTotalExhaustedForecast(t *testing.T) {
	const h = time.Hour
	// Two equal accounts reset apart: 50% first, then 100%. The next-reset
	// line gives way to the steps.
	msg := exhaustedTotal(t, LangZH, []TotalMember{
		forecastMember(1, forecastFive(0, 3*h)),
		forecastMember(1, forecastFive(0, 11*h)),
	})
	want := "合计剩余：0%（2 个账号加权平均）\n" +
		"预计恢复（期间没有新用量时）：\n" +
		"01/02 周六 17:00（3 小时后）到 50%\n" +
		"01/03 周日 01:00（11 小时后）到 100%"
	if msg.Body != want {
		t.Fatalf("body %q\nwant %q", msg.Body, want)
	}
	if strings.Contains(msg.Body, "下一个账号重置") {
		t.Fatalf("next-reset line kept: %q", msg.Body)
	}

	msg = exhaustedTotal(t, LangEN, []TotalMember{
		forecastMember(1, forecastFive(0, 3*h)),
		forecastMember(3, forecastFive(0, 11*h)),
	})
	want = "Total remaining: 0% (weighted average of 2 accounts)\n" +
		"Expected recovery, without new use:\n" +
		"01/02 Sat 17:00 (in 3h) to 25%\n" +
		"01/03 Sun 01:00 (in 11h) to 100%"
	if msg.Body != want {
		t.Fatalf("body %q\nwant %q", msg.Body, want)
	}

	// One account's time is not known: only the known part is listed, and
	// the missing account still counts in the percentage.
	msg = exhaustedTotal(t, LangZH, []TotalMember{
		forecastMember(1, forecastFive(0, 3*h)),
		forecastMember(1, forecastFive(0, 0)),
	})
	if !strings.Contains(msg.Body, "到 50%") || strings.Contains(msg.Body, "到 100%") ||
		!strings.HasSuffix(msg.Body, "部分账号的恢复时间未知，未计入") {
		t.Fatalf("body %q", msg.Body)
	}

	// No step is known: the unknown is stated.
	msg = exhaustedTotal(t, LangEN, []TotalMember{
		forecastMember(1, forecastFive(0, 0)),
		forecastMember(1, forecastFive(0, 0)),
	})
	if !strings.HasSuffix(msg.Body, "Expected recovery: unknown") {
		t.Fatalf("body %q", msg.Body)
	}

	// 5H and 7D both used up on one account: its step waits for the week,
	// so the other account recovers first despite the later 5H reset.
	msg = exhaustedTotal(t, LangZH, []TotalMember{
		forecastMember(1, forecastFive(0, h), forecastWeek(0, 50*h)),
		forecastMember(1, forecastFive(0, 2*h)),
	})
	if !strings.Contains(msg.Body, "01/02 周六 16:00（2 小时后）到 50%") ||
		!strings.Contains(msg.Body, "01/04 周一 16:00（2 天 2 小时后）到 100%") {
		t.Fatalf("body %q", msg.Body)
	}
}

// exhaustGroup feeds g after a reading with quota in all its windows and
// returns the messages sent.
func exhaustGroup(lang string, g Group) []Message {
	sender := &fakeSender{}
	a := forecastAlerts(lang)
	a.Sender = sender
	before := g
	before.Windows = nil
	for _, w := range g.Windows {
		w.Remaining = 90
		before.Windows = append(before.Windows, w)
	}
	st := store.NewState()
	a.ProcessGroup(context.Background(), st, before, forecastNow.Add(-time.Minute))
	a.ProcessGroup(context.Background(), st, g, forecastNow)
	return sender.sent
}

func forecastGroup(w5, w7 quota.Window) Group {
	return Group{Key: "codex:1:codex:main", Label: "GPT", Provider: "codex", SourceLabel: "GPT",
		Account: "user@example.com", Windows: []quota.Window{w5, w7}}
}

func TestSingleExhaustedForecast(t *testing.T) {
	const h = time.Hour
	// One window used up with a known reset: the Phoenix body is unchanged,
	// its own line already shows the recovery.
	sent := exhaustGroup(LangZH, forecastGroup(forecastFive(0, 3*h), forecastWeek(65, 50*h)))
	if len(sent) != 1 {
		t.Fatalf("sent %+v", sent)
	}
	want := "账号： user@example.com\n" +
		"模型： Codex / GPT\n" +
		"５Ｈ： 0% ｜ 17:00 恢复（剩余 03h00m）\n" +
		"７Ｄ： 65% ｜ 01/04 16:00 恢复（剩余 2d02h）\n" +
		"状态： Exhausted（5H 额度已耗尽）\n" +
		"时间： 2027-01-02 14:00:00"
	if sent[0].Body != want {
		t.Fatalf("body %q\nwant %q", sent[0].Body, want)
	}

	// Both windows used up: one line names the later reset as the recovery.
	sent = exhaustGroup(LangZH, forecastGroup(forecastFive(0, 3*h), forecastWeek(0, 50*h)))
	if len(sent) != 1 || !strings.Contains(sent[0].Body,
		"5H 预计恢复：01/04 周一 16:00（2 天 2 小时后）到 100%\n状态：") {
		t.Fatalf("sent %+v", sent)
	}
	sent = exhaustGroup(LangEN, forecastGroup(forecastFive(0, 3*h), forecastWeek(0, 50*h)))
	if len(sent) != 1 || !strings.HasSuffix(sent[0].Body,
		"\n5h expected recovery: 01/04 Mon 16:00 (in 2d 2h) to 100%") {
		t.Fatalf("sent %+v", sent)
	}

	// The recovery time is not known: that is stated instead of silence.
	sent = exhaustGroup(LangZH, forecastGroup(forecastFive(0, 0), forecastWeek(65, 50*h)))
	if len(sent) != 1 || !strings.Contains(sent[0].Body, "5H 预计恢复时间未知\n状态：") {
		t.Fatalf("sent %+v", sent)
	}
	sent = exhaustGroup(LangEN, forecastGroup(forecastFive(0, 0), forecastWeek(65, 50*h)))
	if len(sent) != 1 || !strings.HasSuffix(sent[0].Body, "\n5h expected recovery: unknown") {
		t.Fatalf("sent %+v", sent)
	}
}

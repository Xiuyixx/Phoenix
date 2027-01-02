package notify

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

func filter(scopes, types string) *config.NotificationChannel {
	return &config.NotificationChannel{Scopes: strings.Fields(scopes), Types: strings.Fields(types)}
}

// inbox records what reaches the MCP inbox.
type inbox struct {
	items []Item
	err   error
	tries int
}

func (b *inbox) with(f *config.NotificationChannel) *Inbox {
	return &Inbox{Filter: f, Put: func(items []Item) error {
		b.tries++
		if b.err == nil {
			b.items = append(b.items, items...)
		}
		return b.err
	}}
}

func (b *inbox) types() string {
	var out []string
	for _, item := range b.items {
		out = append(out, item.Scope+":"+item.Window+":"+item.Type)
	}
	return strings.Join(out, " ")
}

func namedGroup(five, seven float64, now time.Time) Group {
	g := group(five, seven, now)
	g.Provider, g.SourceLabel, g.AccountLabel = "codex", "GPT", "***eg"
	return g
}

var batchStart = time.Date(2026, 10, 4, 1, 0, 0, 0, time.UTC)

// reload is st as read back after a restart.
func reload(t *testing.T, st *store.State) *store.State {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	out := store.NewState()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Two windows cross different thresholds in one reading. Each channel gets
// the ones it selected and no trace of the other, whichever is worse.
// Phoenix thresholds are 20/10/5: 4% is critical, 8% is low.
func TestBatchIsSplitByChannel(t *testing.T) {
	bark, hook, none, in := &fakeSender{}, &fakeSender{}, &fakeSender{}, &inbox{}
	f := &Fanout{Channels: []Channel{
		{Name: "Bark", Sender: bark, Filter: filter("account", "critical")},
		{Name: "Webhook", Sender: hook, Filter: filter("account", "low")},
		{Name: "None", Sender: none, Filter: filter("total", "low critical")},
	}, Inbox: in.with(filter("account", "low critical"))}
	var logged []string
	a := &Alerts{Cfg: config.Default(), Sender: f, Lang: LangEN, OnSent: func(m Message) { logged = append(logged, m.Title) }}
	st, now := store.NewState(), batchStart
	a.ProcessGroup(context.Background(), st, namedGroup(80, 80, now), now)
	a.ProcessGroup(context.Background(), st, namedGroup(4, 8, now), now)
	if len(bark.sent) != 1 || len(hook.sent) != 1 || len(none.sent) != 0 || len(logged) != 1 {
		t.Fatalf("bark %d hook %d none %d logged %v", len(bark.sent), len(hook.sent), len(none.sent), logged)
	}
	if m := bark.sent[0]; !strings.HasPrefix(m.Title, "🔴 GPT#eg · 5h 4%") || strings.Contains(m.Title+m.Body, "7d") || m.Level != LevelTimeSensitive || len(m.Items) != 1 {
		t.Fatalf("bark %+v", m)
	}
	if m := hook.sent[0]; !strings.HasPrefix(m.Title, "🔴 GPT#eg · 7d 8%") || strings.Contains(m.Title+m.Body, "5h") || m.Level != LevelActive {
		t.Fatalf("webhook %+v", m)
	}
	if got := in.types(); got != "account:five-hour:critical account:seven-day:low" {
		t.Fatalf("inbox %s", got)
	}
	if i := in.items[0]; i.Account != "***eg" || i.Group != "GPT" || i.Provider != "codex" || *i.RemainingPercent != 4 || i.ResetAt != "2026-10-04T06:00:00Z" {
		t.Fatalf("item %+v", i)
	}
}

// A drop over several levels in one reading counts as the last level only.
func TestDropOverLevelsCountsLastOnly(t *testing.T) {
	bark, in := &fakeSender{}, &inbox{}
	f := filter("account", "notice low")
	a := alerts(config.Default(), &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: f}}, Inbox: in.with(f)})
	st := store.NewState()
	a.ProcessGroup(context.Background(), st, namedGroup(80, 80, batchStart), batchStart)
	a.ProcessGroup(context.Background(), st, namedGroup(0, 80, batchStart), batchStart)
	if len(bark.sent) != 0 || len(in.items) != 0 {
		t.Fatalf("exhausted must not count as notice/low: %d %s", len(bark.sent), in.types())
	}
	if got := st.Group("codex:1:codex:main").Windows[quota.WindowFiveHour].NotifiedSeverity; got != SeverityExhausted {
		t.Fatalf("notified %s", got)
	}
}

// A type nobody selected is done with: no retry, no failure, and nothing
// is sent when it is selected later.
func TestUnselectedTypeIsDropped(t *testing.T) {
	bark := &fakeSender{}
	f := &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("account", "critical")}}}
	a := &Alerts{Cfg: config.Default(), Sender: f, OnSent: func(m Message) { t.Errorf("logged %q", m.Title) }, OnError: func(_ Message, err error) { t.Error(err) }}
	st, now := store.NewState(), batchStart
	a.ProcessGroup(context.Background(), st, namedGroup(80, 80, now), now)
	a.ProcessGroup(context.Background(), st, namedGroup(8, 80, now), now)
	if got := st.Group("codex:1:codex:main").Windows[quota.WindowFiveHour]; got.NotifiedSeverity != SeverityLow || len(got.Undelivered) != 0 {
		t.Fatalf("state %+v", got)
	}
	f.Channels[0].Filter = filter("account", "low critical")
	a.ProcessGroup(context.Background(), st, namedGroup(8, 80, now), now)
	if len(bark.sent) != 0 {
		t.Fatalf("sent %+v", bark.sent)
	}
}

// While the push fails the inbox holds the item once, also after a restart,
// and a later drop below the next threshold is a new item.
func TestPushRetriesDoNotRepeatInbox(t *testing.T) {
	bark, in := &fakeSender{fail: true}, &inbox{}
	all := filter("account", "notice low critical exhausted recovery reminder")
	a := alerts(config.Default(), &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: all}}, Inbox: in.with(all)})
	failures := 0
	a.OnError = func(Message, error) { failures++ }
	st, now := store.NewState(), batchStart
	step := func(five float64) {
		t.Helper()
		st = reload(t, st)
		g := namedGroup(five, 100, batchStart)
		now = now.Add(5 * time.Minute)
		a.ProcessGroup(context.Background(), st, g, now)
	}
	step(80)
	for _, five := range []float64{19, 18, 21, 18, 9, 11, 9} {
		step(five)
	}
	if got := in.types(); got != "account:five-hour:notice account:five-hour:low" || failures != 6 {
		t.Fatalf("inbox %s, failures %d", got, failures)
	}
	// Quota that came back within the cycle and drops again is news.
	step(60)
	step(19)
	if got := in.types(); !strings.HasSuffix(got, "low account:five-hour:notice") {
		t.Fatalf("inbox %s", got)
	}
	bark.fail = false
	step(19)
	step(19)
	if len(bark.sent) != 1 || len(in.items) != 3 {
		t.Fatalf("bark %d, inbox %s", len(bark.sent), in.types())
	}
}

// The other way round a failing inbox does not repeat the push.
func TestInboxRetriesDoNotRepeatPush(t *testing.T) {
	bark, in := &fakeSender{}, &inbox{err: errors.New("disk full")}
	all := filter("account", "recovery reminder")
	cfg := config.Default()
	cfg.RecoveryNotify.FiveHour, cfg.ResetReminder.FiveHour = config.RecoveryAll, config.ReminderAll
	var logged, failed []string
	a := alerts(cfg, &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: all}}, Inbox: in.with(all)})
	a.OnSent = func(m Message) { logged = append(logged, m.Kind) }
	a.OnError = func(_ Message, err error) { failed = append(failed, err.Error()) }
	st := store.NewState()
	reset := batchStart.Add(2 * time.Hour)
	step := func(left float64, reset, now time.Time) {
		st = reload(t, st)
		a.ProcessGroup(context.Background(), st, fiveHour(left, reset), now)
	}
	step(60, reset, batchStart)
	step(60, reset, reset.Add(-50*time.Minute))
	step(60, reset, reset.Add(-45*time.Minute))
	in.err = nil
	step(60, reset, reset.Add(-40*time.Minute))
	step(60, reset, reset.Add(-35*time.Minute))
	in.err = errors.New("disk full")
	next := reset.Add(5 * time.Hour)
	step(100, next, reset.Add(time.Minute))
	in.err = nil
	step(100, next, reset.Add(2*time.Minute))
	step(100, next, reset.Add(3*time.Minute))
	if got := in.types(); got != "account:five-hour:reminder account:five-hour:recovery" || in.tries != 5 {
		t.Fatalf("inbox %s after %d tries", got, in.tries)
	}
	if !reflect.DeepEqual(logged, []string{KindReminder, KindRecovery}) || len(failed) != 3 || !strings.HasPrefix(failed[0], "MCP") {
		t.Fatalf("logged %v, failed %v", logged, failed)
	}
}

// A window only one account has serves channels for the account and for the
// total, once each, and the inbox never sees the internal scope.
func TestSingleAccountServesBothScopes(t *testing.T) {
	for _, tc := range []struct {
		scopes, want, account string
	}{{"account", "account", "***eg"}, {"total", "total", ""}, {"total account", "account", "***eg"}, {"", "", ""}} {
		bark, in := &fakeSender{}, &inbox{}
		f := filter(tc.scopes, "critical")
		a := alerts(config.Default(), &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: f}}, Inbox: in.with(f)})
		st := store.NewState()
		for _, left := range []float64{80, 4} {
			g := namedGroup(left, 80, batchStart)
			g.Single = map[string]bool{quota.WindowFiveHour: true}
			a.ProcessGroup(context.Background(), st, g, batchStart)
		}
		if tc.want == "" {
			if len(bark.sent)+len(in.items) != 0 {
				t.Errorf("no scope: %d, %s", len(bark.sent), in.types())
			}
			continue
		}
		if len(bark.sent) != 1 || len(in.items) != 1 || in.items[0].Scope != tc.want || in.items[0].Account != tc.account {
			t.Errorf("%q: bark %d, items %+v", tc.scopes, len(bark.sent), in.items)
		}
	}
}

// Other notifications go to the push channels whatever they select, and
// never to the inbox.
func TestOtherNotificationsIgnoreTheSelection(t *testing.T) {
	bark, in := &fakeSender{}, &inbox{}
	f := &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("", "")}}, Inbox: in.with(filter("account total", "low"))}
	for _, msg := range []Message{
		PlanMessage(LangZH, "GPT", "Plus", "Free"),
		CredentialMessage(LangZH, Group{Label: "GPT"}, Problem{Kind: KindCredential}, time.UTC, batchStart),
		CircuitMessage(LangZH, Group{Label: "GPT"}, batchStart, "boom", time.UTC, batchStart),
		CooldownMessage(LangZH, Group{Label: "GPT"}, batchStart, time.UTC, batchStart),
		StaleQuotaMessage(LangZH, Group{Label: "GPT"}, batchStart, time.UTC, batchStart),
	} {
		if err := f.Send(context.Background(), msg); err != nil {
			t.Fatalf("%s: %v", msg.Kind, err)
		}
	}
	if len(bark.sent) != 5 || in.tries != 0 {
		t.Fatalf("bark %d, inbox %d", len(bark.sent), in.tries)
	}
	f.Channels = nil
	if err := f.Send(context.Background(), PlanMessage(LangZH, "GPT", "Plus", "Free")); err != ErrNotConfigured || in.tries != 0 {
		t.Fatalf("MCP alone: %v", err)
	}
}

func TestInvalidChannelFailsOnlyWhatItSelected(t *testing.T) {
	f := &Fanout{Invalid: errors.New("Webhook 设置无效"), InvalidFilter: filter("total", "low")}
	low, critical := totalMessage("low"), totalMessage("critical")
	if err := f.Send(context.Background(), low); err == nil || errors.Is(err, ErrNotConfigured) {
		t.Fatalf("selected: %v", err)
	}
	if err := f.Send(context.Background(), critical); err != ErrFiltered {
		t.Fatalf("not selected: %v", err)
	}
}

func totalMessage(kind string) Message {
	return Message{Kind: KindQuota, Title: kind, Items: []Item{{Type: kind, Scope: config.ScopeTotal, Provider: "codex", Group: "GPT", Window: "seven-day"}}}
}

func TestResetItems(t *testing.T) {
	record := func(raw string) ResetRecord {
		var r ResetRecord
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	confidence := 29.0
	for name, tc := range map[string]struct {
		raw  string
		want []Item
	}{
		"each window": {`{"id":"1","kind":"reset_completed","completedAt":"2026-12-24T22:00:00Z","confidence":0.29,"text":"<b>x</b>",
			"scope":{"windows":["five_hour","weekly"],"modelScope":"named","modelIds":["gemini-3-pro","bad model!","user@example.com"]}}`,
			[]Item{
				{Type: "reset_completed", Scope: "global", Provider: "antigravity", Window: "five-hour", ResetAt: "2026-12-24T22:00:00Z", Source: "agy_reset", Models: []string{"gemini-3-pro"}, Confidence: &confidence},
				{Type: "reset_completed", Scope: "global", Provider: "antigravity", Window: "seven-day", ResetAt: "2026-12-24T22:00:00Z", Source: "agy_reset", Models: []string{"gemini-3-pro"}, Confidence: &confidence},
			}},
		"scheduled exact": {`{"id":"2","kind":"reset_scheduled","scheduleState":"pending","effectiveAt":"2026-12-25T03:00:00Z",
			"scheduleWindow":{"startAt":"2026-12-25T03:00:00Z","endAt":"2026-12-25T03:00:00Z"},"scope":{"windows":[]}}`,
			[]Item{{Type: "reset_scheduled", Scope: "global", Provider: "antigravity", ResetAt: "2026-12-25T03:00:00Z", Source: "agy_reset"}}},
		"scheduled range": {`{"id":"3","kind":"reset_scheduled","scheduleState":"pending","scheduleConstraint":"deadline",
			"scheduleWindow":{"startAt":"2026-12-25T03:00:00Z","endAt":"2026-12-26T03:00:00Z"},"scope":{}}`,
			[]Item{{Type: "reset_scheduled", Scope: "global", Provider: "antigravity", Source: "agy_reset"}}},
	} {
		msg := ResetMessage(AgyReset, record(tc.raw), time.UTC, LangZH)
		if !reflect.DeepEqual(msg.Items, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, msg.Items, tc.want)
		}
	}
}

// A reset signal reaches the channels that selected its type, whatever
// scopes they chose, and a failed half is retried without the other.
func TestResetRecordsByChannel(t *testing.T) {
	bark, hook, in := &fakeSender{fail: true}, &fakeSender{}, &inbox{}
	f := &Fanout{Channels: []Channel{
		{Name: "Bark", Sender: bark, Filter: filter("total", "reset_completed")},
		{Name: "Webhook", Sender: hook, Filter: filter("", "reset_scheduled")},
	}, Inbox: in.with(filter("total", "reset_completed"))}
	st := &store.ResetFeedState{Initialized: true}
	records := []ResetRecord{{"id": "1", "kind": "reset_completed", "completedAt": "2026-12-24T22:00:00Z",
		"announcedAt": "2026-12-24T22:01:00Z", "scope": map[string]any{"windows": []any{"weekly"}}}}
	now := time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC)
	if sent := ProcessResetRecords(context.Background(), DidCodexReset, st, records, false, f, time.UTC, LangZH, now); sent != 0 {
		t.Fatalf("sent %d while Bark fails", sent)
	}
	if len(hook.sent) != 0 || len(in.items) != 1 || len(st.SeenKeys) != 0 || len(st.Undelivered) != 1 {
		t.Fatalf("hook %d inbox %s seen %v undelivered %v", len(hook.sent), in.types(), st.SeenKeys, st.Undelivered)
	}
	bark.fail = false
	if sent := ProcessResetRecords(context.Background(), DidCodexReset, st, records, false, f, time.UTC, LangZH, now); sent != 1 {
		t.Fatalf("sent %d on retry", sent)
	}
	if len(bark.sent) != 1 || len(in.items) != 1 || len(st.SeenKeys) != 1 || len(st.Undelivered) != 0 {
		t.Fatalf("bark %d inbox %s seen %v undelivered %v", len(bark.sent), in.types(), st.SeenKeys, st.Undelivered)
	}
	if sent := ProcessResetRecords(context.Background(), DidCodexReset, st, records, false, f, time.UTC, LangZH, now); sent != 0 || len(bark.sent) != 1 {
		t.Fatalf("again sent %d bark %d", sent, len(bark.sent))
	}
}

// With the default selection every push channel receives exactly the
// messages the unfiltered fanout of 0.1.25 sent, and the MCP inbox, off by
// default, receives nothing.
func TestDefaultChannelsMatchUnfilteredFanout(t *testing.T) {
	run := func(withFilters bool) (map[string][]string, *inbox) {
		senders := map[string]*fakeSender{"Telegram": {}, "Bark": {}, "Webhook": {}}
		channels := config.DefaultNotificationChannels()
		filters := map[string]*config.NotificationChannel{
			"Telegram": &channels.Telegram, "Bark": &channels.Bark, "Webhook": &channels.Webhook,
		}
		f := &Fanout{}
		for _, name := range []string{"Telegram", "Bark", "Webhook"} {
			ch := Channel{Name: name, Sender: senders[name]}
			if withFilters {
				ch.Filter = filters[name]
			}
			f.Channels = append(f.Channels, ch)
		}
		in := &inbox{}
		if withFilters && channels.MCP.Enabled {
			f.Inbox = in.with(&channels.MCP.NotificationChannel)
		}
		cfg := config.Default()
		cfg.RecoveryNotify.FiveHour = config.RecoveryAll
		cfg.ResetReminder.FiveHour = config.ReminderAll
		a := alerts(cfg, f)
		st := store.NewState()
		now := batchStart
		steps := []struct {
			five, seven float64
			at          time.Time
		}{
			{80, 80, now},
			{15, 8, now},                   // notice + low in one message
			{4, 0, now},                    // critical + exhausted
			{4, 0, now.Add(4 * time.Hour)}, // 5h reminder (1h lead)
			{100, 100, now.Add(5*time.Hour + time.Minute)}, // recovery, new reset times below
		}
		for i, step := range steps {
			g := namedGroup(step.five, step.seven, now)
			if i == len(steps)-1 {
				g.Windows[0].Reset = step.at.Add(5 * time.Hour)
				g.Windows[1].Reset = step.at.Add(7 * 24 * time.Hour)
			}
			a.ProcessGroup(context.Background(), st, g, step.at)
		}
		// A site signal and a credential problem go through the same fanout.
		feed := &store.ResetFeedState{Initialized: true}
		records := []ResetRecord{{"id": "1", "kind": "reset_completed", "completedAt": "2026-10-04T00:00:00Z",
			"announcedAt": "2026-10-04T00:01:00Z", "scope": map[string]any{"windows": []any{"weekly"}}}}
		ProcessResetRecords(context.Background(), DidCodexReset, feed, records, false, f, time.UTC, LangZH, now)
		_ = f.Send(context.Background(), PlanMessage(LangZH, "GPT", "Plus", "Free"))
		out := map[string][]string{}
		for name, sender := range senders {
			for _, msg := range sender.sent {
				out[name] = append(out[name], msg.Kind+"|"+msg.Title+"|"+msg.Body+"|"+msg.Level)
			}
		}
		return out, in
	}
	want, _ := run(false)
	got, in := run(true)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default selection differs from unfiltered:\ngot  %v\nwant %v", got, want)
	}
	for name, msgs := range want {
		if len(msgs) < 5 {
			t.Fatalf("%s got only %d messages: %v", name, len(msgs), msgs)
		}
	}
	if len(in.items) != 0 || in.tries != 0 {
		t.Fatalf("MCP off by default must not queue: %s", in.types())
	}
}

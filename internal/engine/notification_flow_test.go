package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/Xiuyixx/Phoenix/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type flowSender struct {
	sent []notify.Message
	fail bool
}

func (f *flowSender) Send(_ context.Context, msg notify.Message) error {
	if f.fail {
		return errors.New("offline")
	}
	f.sent = append(f.sent, msg)
	return nil
}

func (f *flowSender) kinds() string {
	var out []string
	for _, msg := range f.sent {
		if len(msg.Items) == 0 {
			out = append(out, msg.Kind+"/")
		}
		for _, item := range msg.Items {
			out = append(out, msg.Kind+"/"+item.Scope+":"+item.Type)
		}
	}
	return strings.Join(out, " ")
}

// flowEngine is an engine with two Codex accounts whose remaining quota the
// test sets in used (percent used of both windows, by auth index; a
// negative value fails the query). Its sender is a fanout with one push
// channel and, when cfg enables it, the MCP inbox.
func flowEngine(t *testing.T, c *clock, dir string, cfg config.Config, used map[string]float64) (*Engine, *flowSender) {
	t.Helper()
	h := &fakeHost{
		auths: []pluginapi.HostAuthFileEntry{
			{ID: "codex-a.json", AuthIndex: "1", Name: "codex-a.json", Provider: "codex", Email: "alice.work@example.com"},
			{ID: "codex-b.json", AuthIndex: "2", Name: "codex-b.json", Provider: "codex", Email: "bob.team@example.net"},
		},
		files: map[string]string{"1": `{"access_token":"t1"}`, "2": `{"access_token":"t2"}`},
		http: func(req pluginapi.HTTPRequest) pluginapi.HTTPResponse {
			if req.URL != providers.CodexUsageURL {
				return pluginapi.HTTPResponse{StatusCode: 404}
			}
			auth := "1"
			if strings.Contains(req.Headers.Get("Authorization"), "t2") {
				auth = "2"
			}
			if used[auth] < 0 {
				return pluginapi.HTTPResponse{StatusCode: 500, Body: []byte(`{"error":"boom"}`)}
			}
			reset := c.t.Add(3 * time.Hour).Unix()
			body := `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":` +
				strconv.FormatFloat(used[auth], 'f', -1, 64) + `,"limit_window_seconds":18000,"reset_at":` +
				strconv.FormatInt(reset, 10) + `},"secondary_window":{"used_percent":` +
				strconv.FormatFloat(used[auth], 'f', -1, 64) + `,"limit_window_seconds":604800,"reset_after_seconds":518400}}}`
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(body)}
		},
	}
	cfg.DataDir = dir
	cfg.Timezone = "Asia/Shanghai"
	e := New(Options{Host: h, Version: "test", Now: c.now})
	e.Configure(cfg, nil)
	if err := e.openStores(cfg); err != nil {
		t.Fatal(err)
	}
	e.applyRuntimeConfig(cfg)
	sender := &flowSender{}
	channels := cfg.NotificationChannels
	fanout := &notify.Fanout{Channels: []notify.Channel{{Name: "Bark", Sender: sender, Filter: &channels.Bark}}}
	if cfg.MCPNotificationsEnabled() {
		fanout.Inbox = &notify.Inbox{Filter: &channels.MCP.NotificationChannel, Put: e.enqueueNotifications}
	}
	e.alerts.Sender = fanout
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	return e, sender
}

func flowPoll(e *Engine, c *clock) {
	cfg := e.config()
	e.poll(context.Background(), cfg, c.t, "", true)
	e.processTotals(context.Background(), cfg, c.t)
	e.saveState()
}

func TestFlowOfTwoAccountsTotalAndMCP(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
	cfg.NotificationChannels.MCP.Enabled = true
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, dir, cfg, used)
	flowPoll(e, c)
	if len(sender.sent) != 0 {
		t.Fatalf("baseline sent %s", sender.kinds())
	}
	used["1"], used["2"] = 96, 96 // 4% left: critical for each account and the total
	c.add(5 * time.Minute)
	flowPoll(e, c)
	// Two windows per account and per total: 4 account + 2 total messages.
	if got := sender.kinds(); strings.Count(got, "account:critical") != 4 || strings.Count(got, "total:critical") != 2 {
		t.Fatalf("sent %s", got)
	}
	backend := NewMCPBackend(e)
	page, err := backend.notifications(map[string]string{"after": "latest"})
	if err != nil {
		t.Fatal(err)
	}
	latest := page.(store.InboxPage)
	if !latest.Enabled || len(latest.Notifications) != 0 || latest.Cursor == "" {
		t.Fatalf("latest %+v", latest)
	}
	page, err = backend.notifications(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	got := page.(store.InboxPage)
	// The MCP default takes total critical: one item per window, no account.
	if len(got.Notifications) != 2 {
		t.Fatalf("inbox %+v", got)
	}
	for _, item := range got.Notifications {
		if item.Scope != "total" || item.Type != "critical" || item.Account != "" || item.Group != "GPT" || *item.RemainingPercent != 4 {
			t.Fatalf("item %+v", item)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "notifications.json")); err != nil {
		t.Fatalf("inbox file: %v", err)
	}
	// Reading again returns the same items; the cursor reads nothing new.
	page, _ = backend.notifications(map[string]string{"after": got.Cursor})
	if again := page.(store.InboxPage); len(again.Notifications) != 0 || again.Gap {
		t.Fatalf("after cursor %+v", again)
	}
	// Turning the MCP channel off clears the inbox.
	cfg.NotificationChannels.MCP.Enabled = false
	e.Configure(cfg, nil)
	page, _ = backend.notifications(map[string]string{})
	if off := page.(store.InboxPage); off.Enabled || len(off.Notifications) != 0 {
		t.Fatalf("off %+v", off)
	}
}

// With the default configuration the same drop sends only the single
// account notifications of 0.1.25: no total, and no inbox file.
func TestFlowDefaultSendsNoTotalAndWritesNoInbox(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, dir, config.Default(), used)
	flowPoll(e, c)
	used["1"], used["2"] = 100, 100
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Contains(got, "total:") || strings.Count(got, "account:exhausted") != 4 {
		t.Fatalf("sent %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "notifications.json")); !os.IsNotExist(err) {
		t.Fatalf("inbox file must not exist, stat err %v", err)
	}
	if len(e.state.Totals) == 0 {
		t.Fatal("total baselines are still recorded")
	}
	if NewMCPBackend(e).NotificationsEnabled() {
		t.Fatal("MCP notifications must be off by default")
	}
}

// A total pauses while an account cannot be read, and while a removed
// account is inside its grace period; afterwards it rebases.
func TestFlowTotalPausesWhenAccountUnreadableOrAbsent(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.NotificationChannels.Bark.Scopes = []string{"total"}
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, t.TempDir(), cfg, used)
	flowPoll(e, c)
	used["1"], used["2"] = 96, 96
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Count(got, "total:critical") != 2 {
		t.Fatalf("sent %s", got)
	}
	sender.sent = nil
	// Account 2 fails and account 1 is used up: the total must not report
	// exhausted from one reading and a stale other.
	used["1"], used["2"] = 100, -1
	c.add(10 * time.Minute)
	flowPoll(e, c)
	if len(sender.sent) != 0 {
		t.Fatalf("stale total sent %s", sender.kinds())
	}
	used["2"] = 100
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Count(got, "total:exhausted") != 2 {
		t.Fatalf("recovered reading sent %s", got)
	}
	sender.sent = nil
	// Account 2 disappears from CPA: inside the grace period the total
	// pauses, after it the baseline is dropped for the single account.
	h := e.host.(*fakeHost)
	h.auths = h.auths[:1]
	used["1"] = 40
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if len(e.state.Totals) == 0 {
		t.Fatal("baseline dropped inside the grace period")
	}
	c.add(31 * time.Minute)
	flowPoll(e, c)
	if len(e.state.Totals) != 0 {
		t.Fatalf("baseline kept after the grace period: %v", e.state.Totals)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("absence sent %s", sender.kinds())
	}
}

// One account serves both scopes once per channel.
func TestFlowOfOneAccount(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
	cfg.NotificationChannels.MCP.Enabled = true
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, t.TempDir(), cfg, used)
	h := e.host.(*fakeHost)
	h.auths = h.auths[:1]
	flowPoll(e, c)
	used["1"] = 96
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Count(got, "both:critical") != 2 || len(sender.sent) != 1 {
		t.Fatalf("sent %s", got)
	}
	page, err := NewMCPBackend(e).notifications(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	items := page.(store.InboxPage).Notifications
	if len(items) != 2 || items[0].Scope != "total" {
		t.Fatalf("inbox %+v", items)
	}
}

func TestInboxItemIsRestricted(t *testing.T) {
	long := strings.Repeat("x", 200)
	item, ok := inboxItem(notify.Item{Type: "critical", Scope: "account", Provider: "codex",
		Group: "GPT user@example.com\n" + long, Account: "user@example.com", Window: "five-hour"})
	if !ok || strings.Contains(item.Group+item.Account, "user@example.com") || strings.Contains(item.Group, "\n") ||
		len([]rune(item.Group)) > inboxMaxText || item.Account != "***er" {
		t.Fatalf("item %+v ok %v", item, ok)
	}
	if _, ok := inboxItem(notify.Item{Type: "credential", Scope: "account", Provider: "codex"}); ok {
		t.Fatal("credential problems must not enter the inbox")
	}
	if _, ok := inboxItem(notify.Item{Type: "critical", Scope: "both", Provider: "codex"}); ok {
		t.Fatal("the internal both scope must not enter the inbox")
	}
	reset, ok := inboxItem(notify.Item{Type: "reset_completed", Scope: "global", Provider: "codex", Source: "codex_reset",
		Models: []string{"gpt-6", "bad model", "user@example.com"}})
	if !ok || len(reset.Models) != 1 || reset.Models[0] != "gpt-6" {
		t.Fatalf("reset %+v ok %v", reset, ok)
	}
}

func TestGetNotificationsArgumentsAndStartup(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.NotificationChannels.MCP.Enabled = true
	e, _ := flowEngine(t, c, t.TempDir(), cfg, map[string]float64{"1": 40, "2": 40})
	backend := NewMCPBackend(e)
	for _, args := range []map[string]string{
		{"after": "latest", "since": "2026-10-04T00:00:00Z"},
		{"after": "not-a-cursor!!"},
		{"since": "yesterday"},
		{"limit": "0"},
		{"limit": "101"},
	} {
		if _, err := backend.notifications(args); err == nil {
			t.Errorf("args %v must fail", args)
		}
	}
	e.mu.Lock()
	e.running = false
	e.mu.Unlock()
	page, err := backend.notifications(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if result, ok := page.(map[string]any); !ok || result["ready"] != false || result["state"] != "starting" {
		t.Fatalf("starting %+v", page)
	}
}

// The runtime fanout carries each channel's selection and the inbox only
// while the MCP channel is on.
func TestRuntimeFanoutCarriesSelection(t *testing.T) {
	e := channelEngine(t, "bark_url: https://example.com/key\nnotification_channels:\n  bark:\n    scopes: [total]\n    types: [critical]\n  mcp:\n    enabled: true\n")
	fanout, ok := e.alerts.Sender.(*notify.Fanout)
	if !ok || len(fanout.Channels) != 1 || fanout.Inbox == nil {
		t.Fatalf("fanout %+v", e.alerts.Sender)
	}
	if got := fanout.Channels[0].Filter; got == nil || len(got.Scopes) != 1 || got.Scopes[0] != "total" || len(got.Types) != 1 {
		t.Fatalf("bark filter %+v", got)
	}
	if got := fanout.Inbox.Filter; got == nil || len(got.Scopes) != 1 || got.Scopes[0] != "total" {
		t.Fatalf("inbox filter %+v", got)
	}
	e2 := channelEngine(t, "bark_url: https://example.com/key\n")
	fanout2 := e2.alerts.Sender.(*notify.Fanout)
	if fanout2.Inbox != nil {
		t.Fatal("inbox must be absent while the MCP channel is off")
	}
	if got := fanout2.Channels[0].Filter; got == nil || len(got.Scopes) != 1 || got.Scopes[0] != "account" || len(got.Types) != 8 {
		t.Fatalf("default bark filter %+v", got)
	}
}

// hidden_groups only hides the page: account and total notifications of a
// hidden group still go out.
func TestFlowHiddenGroupStillNotifies(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.HiddenGroups = []string{"codex|GPT"}
	cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, t.TempDir(), cfg, used)
	flowPoll(e, c)
	used["1"], used["2"] = 96, 96
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Count(got, "account:critical") != 4 || strings.Count(got, "total:critical") != 2 {
		t.Fatalf("sent %s", got)
	}
}

// account_weights decide the total, as in list_quotas.
func TestFlowTotalUsesAccountWeights(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.AccountWeights = map[string]float64{"codex-a.json": 3}
	cfg.NotificationChannels.Bark.Scopes = []string{"total"}
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, t.TempDir(), cfg, used)
	flowPoll(e, c)
	used["1"] = 100 // total (0*3+60)/4 = 15% notice; unweighted it is 30%
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if got := sender.kinds(); strings.Count(got, "total:notice") != 2 {
		t.Fatalf("sent %s", got)
	}
}

// Both windows of both accounts used up: the total's expected recovery
// waits for the 7-day reset (6 days out in flowEngine), not the 5-hour
// one (3 hours), and the single-account messages say the same.
func TestFlowExhaustedForecastWaitsForLaterWindow(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	cfg := config.Default()
	cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, t.TempDir(), cfg, used)
	flowPoll(e, c)
	used["1"], used["2"] = 100, 100
	c.add(5 * time.Minute)
	flowPoll(e, c)
	var totals, accounts int
	for _, msg := range sender.sent {
		if len(msg.Items) == 0 || msg.Items[0].Type != notify.SeverityExhausted {
			continue
		}
		switch msg.Items[0].Scope {
		case "total":
			totals++
			if !strings.Contains(msg.Body, "预计恢复（期间没有新用量时）：") ||
				!strings.Contains(msg.Body, "（6 天后）到 100%") ||
				strings.Contains(msg.Body, "到 50%") {
				t.Errorf("total body %q", msg.Body)
			}
		case "account":
			accounts++
			if !strings.Contains(msg.Body, "预计恢复：") || !strings.Contains(msg.Body, "（6 天后）到 100%") {
				t.Errorf("account body %q", msg.Body)
			}
		}
	}
	if totals != 2 || accounts != 2 {
		t.Fatalf("totals %d accounts %d sent %s", totals, accounts, sender.kinds())
	}
}

// A restart retries only the push that failed; the inbox items recorded
// before it are not queued again.
func TestFlowRestartDoesNotRepeatInbox(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 10, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NotificationChannels.Bark.Scopes = []string{"total"}
	cfg.NotificationChannels.MCP.Enabled = true
	used := map[string]float64{"1": 40, "2": 40}
	e, sender := flowEngine(t, c, dir, cfg, used)
	flowPoll(e, c)
	sender.fail = true
	used["1"], used["2"] = 96, 96
	c.add(5 * time.Minute)
	flowPoll(e, c)
	if len(sender.sent) != 0 {
		t.Fatalf("sent %s", sender.kinds())
	}
	e2, sender2 := flowEngine(t, c, dir, cfg, used)
	c.add(6 * time.Minute) // past the total retry gap
	flowPoll(e2, c)
	flowPoll(e2, c)
	if got := sender2.kinds(); strings.Count(got, "total:critical") != 2 || len(sender2.sent) != 2 {
		t.Fatalf("after restart sent %s", got)
	}
	page, err := NewMCPBackend(e2).notifications(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if items := page.(store.InboxPage).Notifications; len(items) != 2 {
		t.Fatalf("inbox after restart %+v", items)
	}
}

// Channels that could not be built fail only the items they selected,
// together.
func TestRuntimeInvalidFiltersUnion(t *testing.T) {
	e := channelEngine(t, `
telegram:
  bot_token: token
  enabled: true
webhook:
  url: "://bad"
notification_channels:
  telegram:
    scopes: [account]
    types: [low]
  webhook:
    scopes: [total]
    types: [critical]
`)
	fanout := e.alerts.Sender.(*notify.Fanout)
	if fanout.Invalid == nil || fanout.InvalidFilter == nil {
		t.Fatalf("fanout %+v", fanout)
	}
	if got := strings.Join(fanout.InvalidFilter.Scopes, " "); got != "account total" {
		t.Fatalf("scopes %s", got)
	}
	if got := strings.Join(fanout.InvalidFilter.Types, " "); got != "low critical" {
		t.Fatalf("types %s", got)
	}
}

package config

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestNotificationChannelsDefaults(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultNotificationChannels()
	if !reflect.DeepEqual(cfg.NotificationChannels, want) {
		t.Fatalf("defaults = %+v, want %+v", cfg.NotificationChannels, want)
	}
	for _, ch := range []NotificationChannel{want.Telegram, want.Bark, want.Webhook} {
		if !reflect.DeepEqual(ch.Scopes, []string{"account"}) || len(ch.Types) != 8 {
			t.Fatalf("push default = %+v", ch)
		}
	}
	if want.MCP.Enabled || !reflect.DeepEqual(want.MCP.Scopes, []string{"total"}) ||
		!reflect.DeepEqual(want.MCP.Types, []string{"critical", "exhausted", "recovery", "reset_completed"}) {
		t.Fatalf("mcp default = %+v", want.MCP)
	}
	if cfg.NoticeThreshold != 20 || cfg.LowThreshold != 10 || cfg.CriticalThreshold != 5 {
		t.Fatalf("thresholds changed: %v/%v/%v", cfg.NoticeThreshold, cfg.LowThreshold, cfg.CriticalThreshold)
	}
}

func TestNotificationChannelsPartialAndEmpty(t *testing.T) {
	cfg, err := Parse([]byte(`
notification_channels:
  bark:
    scopes: []
  mcp:
    enabled: true
`))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.NotificationChannels
	if len(got.Bark.Scopes) != 0 || len(got.Bark.Types) != 8 {
		t.Fatalf("bark = %+v, empty scopes must stay empty, types default", got.Bark)
	}
	if !got.MCP.Enabled || !reflect.DeepEqual(got.MCP.Scopes, []string{"total"}) {
		t.Fatalf("mcp = %+v", got.MCP)
	}
	if !reflect.DeepEqual(got.Telegram, DefaultNotificationChannels().Telegram) {
		t.Fatalf("telegram = %+v, want default", got.Telegram)
	}
	// An explicit null is a missing list and takes the default, as a
	// deleted v8 path leaves it absent.
	cfg, err = Parse([]byte("notification_channels:\n  webhook:\n    types: null\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.NotificationChannels.Webhook.Types) != 8 {
		t.Fatalf("webhook types = %v, want default", cfg.NotificationChannels.Webhook.Types)
	}
	// Empty types take nothing.
	cfg, err = Parse([]byte("notification_channels:\n  telegram:\n    types: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.NotificationChannels.Telegram.Types) != 0 {
		t.Fatalf("telegram types = %v, want empty", cfg.NotificationChannels.Telegram.Types)
	}
}

func TestNotificationChannelsUnknownRejected(t *testing.T) {
	for _, raw := range []string{
		"notification_channels:\n  bark:\n    scopes: [everyone]\n",
		"notification_channels:\n  telegram:\n    types: [notice, bogus]\n",
		"notification_channels:\n  mcp:\n    enabled: true\n    types: [reset]\n",
	} {
		if _, err := Parse([]byte(raw)); !errors.Is(err, ErrNotificationChannels) {
			t.Fatalf("Parse(%q) err = %v, want ErrNotificationChannels", raw, err)
		}
	}
}

func TestNotificationChannelsJSONShape(t *testing.T) {
	raw, err := json.Marshal(Default().NotificationChannels)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"telegram", "bark", "webhook", "mcp"} {
		ch, ok := got[name]
		if !ok {
			t.Fatalf("missing channel %s in %s", name, raw)
		}
		if _, ok := ch["scopes"].([]any); !ok {
			t.Fatalf("%s.scopes not a list in %s", name, raw)
		}
		if _, ok := ch["types"].([]any); !ok {
			t.Fatalf("%s.types not a list in %s", name, raw)
		}
	}
	if got["mcp"]["enabled"] != false {
		t.Fatalf("mcp.enabled = %v in %s", got["mcp"]["enabled"], raw)
	}
	if _, ok := got["telegram"]["enabled"]; ok {
		t.Fatalf("telegram must not carry enabled: %s", raw)
	}
}

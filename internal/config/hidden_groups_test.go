package config

import (
	"slices"
	"testing"
)

func TestHiddenGroupsParse(t *testing.T) {
	cfg, err := Parse([]byte("hidden_groups:\n  - kimi|Kimi\n  - ' x-ai | Grok '\n  - kimi|Kimi\n  - ''\n  - nope\n  - '|Kimi'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"kimi|Kimi", "xai|Grok"}; !slices.Equal(cfg.HiddenGroups, want) {
		t.Fatalf("hidden_groups = %v, want %v", cfg.HiddenGroups, want)
	}
	if !cfg.GroupHidden("kimi", "Kimi") || !cfg.GroupHidden("xai", "Grok") {
		t.Fatal("listed groups must be hidden")
	}
	if cfg.GroupHidden("kimi", "Grok") || cfg.GroupHidden("codex", "") {
		t.Fatal("unlisted groups must show")
	}
}

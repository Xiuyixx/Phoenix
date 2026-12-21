package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBarkIconByState(t *testing.T) {
	var icons []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		icons = append(icons, r.URL.Query().Get("icon"))
		w.Write([]byte(`{"code":200}`))
	}))
	defer server.Close()
	bark := &Bark{
		URL:          server.URL + "/key",
		Icon:         "https://example.com/default.png",
		IconOK:       "https://example.com/ok.png",
		IconCritical: "https://example.com/critical.png",
	}
	for _, title := range []string{"🟢 GPT 额度状态通知", "🟡 GPT 额度不足预警", "🔴 GPT 额度耗尽警报", "测试推送"} {
		if err := bark.Send(context.Background(), Message{Title: title, Body: "b"}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"https://example.com/ok.png",
		"https://example.com/default.png", // no warning icon: falls back
		"https://example.com/critical.png",
		"https://example.com/default.png",
	}
	for i := range want {
		if icons[i] != want[i] {
			t.Errorf("icon[%d] = %q, want %q", i, icons[i], want[i])
		}
	}
}

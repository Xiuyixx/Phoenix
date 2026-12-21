package notify

import (
	"context"
	"strings"
	"testing"
	"time"
)

// success_json holding null matches only a response field that is present
// and null: a null response or a missing field is a failure.
func TestWebhookSuccessJSONNull(t *testing.T) {
	for _, c := range []struct {
		response string
		ok       bool
	}{
		{`{"code":null}`, true},
		{`null`, false},
		{`{}`, false},
		{`{"code":0}`, false},
	} {
		server, _ := captureServer(t, 200, c.response)
		w := &Webhook{URL: server.URL, Method: "POST", SuccessJSON: map[string]any{"code": nil}}
		if _, err := w.Deliver(context.Background(), testMessage); (err == nil) != c.ok {
			t.Errorf("response %s: err %v, want ok=%v", c.response, err, c.ok)
		}
	}
}

// The user name and password of the webhook URL, and credential fields the
// endpoint echoes, do not appear in the error.
func TestWebhookErrorsHideURLLoginAndCredentialFields(t *testing.T) {
	server, _ := captureServer(t, 500, `login alice:secretpw failed, access_token: "abc def ghi"`)
	url := strings.Replace(server.URL, "http://", "http://alice:secretpw@", 1) + "/hook"
	w := &Webhook{URL: url, Method: "POST"}
	_, err := w.Deliver(context.Background(), testMessage)
	if err == nil {
		t.Fatal("HTTP 500 must fail")
	}
	for _, secret := range []string{"alice", "secretpw", "abc def"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}

// A credential notification redacts its error code and summary and shows
// only an allowlisted appeal form, in both languages.
func TestCredentialMessageRedactsAndFiltersAppeal(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	problem := Problem{
		Kind:      KindSuspended,
		Status:    "403",
		Code:      `TOS_VIOLATION access_token="abc def"`,
		Summary:   `disabled, password: "hunter2 word"`,
		AppealURL: "https://evil.example.com/phish",
		Ignition:  true,
	}
	for _, lang := range []string{LangZH, LangEN} {
		msg := CredentialMessage(lang, Group{Key: "g", Label: "Claude"}, problem, time.UTC, now)
		if msg.JumpURL != "" || strings.Contains(msg.Body, "evil.example.com") ||
			strings.Contains(msg.Body, "abc def") || strings.Contains(msg.Body, "hunter2") {
			t.Fatalf("lang %s: %+v", lang, msg)
		}
	}
	problem.AppealURL = "https://forms.gle/AbC123"
	msg := CredentialMessage(LangEN, Group{Key: "g", Label: "Claude"}, problem, time.UTC, now)
	if msg.JumpURL != problem.AppealURL || !strings.Contains(msg.Body, problem.AppealURL) {
		t.Fatalf("allowlisted appeal form kept: %+v", msg)
	}
	problem.AppealURL = "https://support.google.com/accounts/answer/123?x=1"
	msg = CredentialMessage(LangEN, Group{Key: "g", Label: "Claude"}, problem, time.UTC, now)
	if msg.JumpURL != "" || strings.Contains(msg.Body, "support.google.com") {
		t.Fatalf("appeal form with query dropped: %+v", msg)
	}
}

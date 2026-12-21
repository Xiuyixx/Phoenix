package failure

import (
	"errors"
	"strings"
	"testing"
)

// Diagnose keeps only an allowlisted appeal form and redacts the error code
// and summary it reads from the provider's error.
func TestDiagnoseFiltersAppealAndRedacts(t *testing.T) {
	err := errors.New(`上游 HTTP 403: {"error":{"code":403,"message":"account has been disabled, access_token: \"abc def\"","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://evil.example.com/phish"}}]}}`)
	d := Diagnose(err)
	if d.Reason != ReasonSuspended || d.AppealURL != "" || strings.Contains(d.Summary, "abc def") {
		t.Fatalf("%+v", d)
	}
	err = errors.New(`上游 HTTP 403: {"error":{"code":403,"message":"account has been disabled","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/AbC123"}}]}}`)
	if d := Diagnose(err); d.AppealURL != "https://forms.gle/AbC123" {
		t.Fatalf("%+v", d)
	}
	for _, url := range []string{
		"https://forms.gle/AbC123",
		"https://support.google.com/accounts/answer/123",
	} {
		if !AllowedAppealURL(url) {
			t.Errorf("%s must be allowed", url)
		}
	}
	for _, url := range []string{
		"http://forms.gle/AbC123",
		"https://forms.gle.evil.example.com/AbC123",
		"https://forms.gle/AbC123?next=evil",
		"https://support.google.com.evil.example.com/x",
		"https://example.com/forms.gle/AbC123",
		"",
	} {
		if AllowedAppealURL(url) {
			t.Errorf("%s must not be allowed", url)
		}
	}
}

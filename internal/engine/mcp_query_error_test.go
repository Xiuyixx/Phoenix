package engine

import "testing"

// safeQueryError decides by the HTTP status and error code in the query
// error, not by the digits 401 or 429 appearing anywhere in it.
func TestSafeQueryErrorByStatusAndCode(t *testing.T) {
	for _, c := range []struct {
		err  string
		want string
	}{
		{"", ""},
		{"上游 HTTP 401: unauthorized", "credential authentication failed"},
		{"status 401", "credential authentication failed"},
		{`{"error":"invalid_grant","error_description":"expired"}`, "credential authentication failed"},
		{"上游 HTTP 429: too many requests", "quota query rate limited"},
		{`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, "quota query rate limited"},
		{"dial tcp 127.0.0.1:40101: connect: connection refused", "quota query failed"},
		{"request 4290 timed out after 401 seconds", "quota query failed"},
		{"上游 HTTP 500: request id 401429 failed", "quota query failed"},
	} {
		if got := safeQueryError(AccountStatus{Error: c.err}); got != c.want {
			t.Errorf("safeQueryError(%q) = %q, want %q", c.err, got, c.want)
		}
	}
}

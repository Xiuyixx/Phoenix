package redact

import "testing"

func TestText(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// A quoted credential value is left out whole, spaces included.
		{`{"access_token": "abc def ghi"}`, `{"access_token": "…"}`},
		{`'password': 'p@ss word'`, `'password': '…'`},
		{`{"api_key":"a\"b c"}`, `{"api_key":"…"}`},
		// A JSON body quoted in a string: the inner value goes whole.
		{`"{\"access_token\":\"secret value\"}"`, `"{\"access_token\":\"…\"}"`},
		{`"{\"access_token\":\"a\\\\\\/b c\"}"`, `"{\"access_token\":\"…\"}"`},
		// An object value is left to its own fields.
		{`{"token": {"access_token": "x y"}}`, `{"token": {"access_token": "…"}}`},
		{`{"token": ["abc"]}`, `{"token": ["abc"]}`},
		// Bare values and literals.
		{`access_token=abc123&x=1`, `access_token=…&x=1`},
		{`{"token": null}`, `{"token": null}`},
		{`{"token": 12345}`, `{"token": "…"}`},
		// A name ending a string is no field.
		{`{"message": "invalid token:", "code": "x"}`, `{"message": "invalid token:", "code": "x"}`},
		// Schemes, JWTs and URL user info.
		{`Authorization: Bearer abc.def-123`, `Authorization: Bearer …`},
		{`Basic dXNlcjpwYXNz`, `Basic …`},
		{`jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.signature`, `jwt …`},
		{`https://user:pass@example.com/hook?k=1`, `https://…@example.com/hook?k=1`},
		{`https://example.com/hook`, `https://example.com/hook`},
		// Ordinary text and codes stay.
		{`TOS_VIOLATION`, `TOS_VIOLATION`},
		{`the token expired`, `the token expired`},
	} {
		if got := Text(c.in); got != c.want {
			t.Errorf("Text(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

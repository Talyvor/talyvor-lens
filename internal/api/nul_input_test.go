package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// B50.66 — a NUL character is refused 400 before the handler runs wherever text arrives: the path, the query, a JSON
// body, a form body or a raw byte in any text body. Text that only looks like one, uploads and the model-call routes
// reach the handler with their body unchanged.
func TestRefuseNULMiddleware(t *testing.T) {
	cases := []struct {
		name, method, target, contentType, body string
		refused                                 bool
	}{
		{"json escape", "POST", "/v1/money/payees", "application/json", `{"name":"Acme\u0000"}`, true},
		{"json escape, no content type", "POST", "/v1/money/payees", "", `{"memo":"a\u0000"}`, true},
		{"json in text/plain", "POST", "/v1/money/payees", "text/plain;charset=UTF-8", `{"reason":"\u0000"}`, true},
		{"raw byte", "POST", "/v1/money/payees", "application/json", "{\"name\":\"a\x00\"}", true},
		{"form", "POST", "/v1/members", "application/x-www-form-urlencoded", "name=Ada%00", true},
		{"query", "GET", "/v1/money/payees?q=Ada%00", "", "", true},
		{"path", "GET", "/v1/agents/a%00b", "", "", true},
		{"written backslash", "POST", "/v1/money/payees", "application/json", `{"name":"C:\\u0000"}`, false},
		{"accents, emoji, scripts", "POST", "/v1/money/payees", "application/json", `{"name":"Zoë 🚀 研究 Агент \u00e9"}`, false},
		{"upload", "POST", "/v1/uploads", "multipart/form-data; boundary=x", "--x\r\n\x00--x--", false},
		{"past the first MiB, whole", "POST", "/v1/money/payouts", "text/csv", strings.Repeat("a,b\n", 1<<19), false},
		{"model call", "POST", "/v1/proxy/openai/v1/chat/completions", "application/json", `{"messages":[{"content":"\u0000"}]}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var reached string
			h := RefuseNULMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				reached = string(b)
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			if c.contentType != "" {
				req.Header.Set("Content-Type", c.contentType)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if c.refused {
				if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "can't contain a NUL character") || reached != "" {
					t.Fatalf("= %d %s (handler read %q), want 400 before the handler", w.Code, w.Body.String(), reached)
				}
				return
			}
			if w.Code != http.StatusNoContent || reached != c.body {
				t.Fatalf("= %d, handler read %q, want 204 with the body unchanged", w.Code, reached)
			}
		})
	}
}

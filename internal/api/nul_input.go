package api

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// NULInputRefusal is the sentence a request holding a NUL character is refused with (B50.66).
const NULInputRefusal = "names, notes and other text can't contain a NUL character (\\u0000): remove it and send again"

// nulSkipPrefixes are the model-call routes: their bodies go to the model provider, never into a name or a note.
var nulSkipPrefixes = []string{"/v1/proxy/", "/oai/", "/anthropic/"}

// RefuseNULMiddleware (B50.66) refuses with a 400, before any handler runs, a request whose path, query or body holds
// a NUL character. Postgres cannot store one in text, so a name, memo, payee, reason or any other free text holding
// one reached the database and came back as a 500; this is the one check every route shares instead of one per
// handler. JSON bodies are read for the \u0000 escape (an escaped backslash before it is plain text and passes),
// form bodies for %00, and any text body for a raw NUL byte. Uploads (multipart and binary types) are not read.
func RefuseNULMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range nulSkipPrefixes {
			if strings.HasPrefix(r.URL.Path, p) {
				next.ServeHTTP(w, r)
				return
			}
		}
		if strings.ContainsRune(r.URL.Path, 0) || queryHoldsNUL(r.URL.RawQuery) {
			refuseNUL(w)
			return
		}
		if r.Body != nil && r.Body != http.NoBody && textBody(r.Header.Get("Content-Type")) {
			body, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				// Too large or cut off: hand the handler what arrived and the error with it, as it would have seen.
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), errReader{err}))
				next.ServeHTTP(w, r)
				return
			}
			if bodyHoldsNUL(body, r.Header.Get("Content-Type")) {
				refuseNUL(w)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

func refuseNUL(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"error":"` + strings.ReplaceAll(NULInputRefusal, `\`, `\\`) + `"}`))
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// textBody is false for uploads: multipart forms and binary media are not names or notes.
func textBody(contentType string) bool {
	mt, _, _ := mime.ParseMediaType(contentType)
	switch {
	case strings.HasPrefix(mt, "multipart/"), strings.HasPrefix(mt, "image/"), strings.HasPrefix(mt, "audio/"),
		strings.HasPrefix(mt, "video/"), mt == "application/octet-stream", mt == "application/pdf", mt == "application/zip",
		mt == "application/gzip", mt == "application/cbor":
		return false
	}
	return true
}

func queryHoldsNUL(raw string) bool {
	if raw == "" || !strings.Contains(raw, "%00") && !strings.ContainsRune(raw, 0) {
		return false
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return strings.ContainsRune(raw, 0)
	}
	for k, vs := range vals {
		if strings.ContainsRune(k, 0) {
			return true
		}
		for _, v := range vs {
			if strings.ContainsRune(v, 0) {
				return true
			}
		}
	}
	return false
}

func bodyHoldsNUL(body []byte, contentType string) bool {
	if bytes.IndexByte(body, 0) >= 0 {
		return true
	}
	if mt, _, _ := mime.ParseMediaType(contentType); mt == "application/x-www-form-urlencoded" {
		return queryHoldsNUL(string(body))
	}
	return jsonHoldsNULEscape(body)
}

// jsonHoldsNULEscape reports whether body holds the JSON escape \u0000 (any case of the hex digits is still zero).
// Each backslash escapes the character after it, so in \\u0000 the second backslash is the escaped one and the
// u0000 after it is plain text.
func jsonHoldsNULEscape(body []byte) bool {
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		if i+5 < len(body) && body[i+1] == 'u' && string(body[i+2:i+6]) == "0000" {
			return true
		}
		i++ // skip the escaped character
	}
	return false
}

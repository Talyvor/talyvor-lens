package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// moneyBodyMax is the most a money route's body may be (B50.65): every one of them takes a few fields and a short
// note, so 64 KiB is room to spare, and nothing larger reaches a handler that writes to the ledger.
const moneyBodyMax = 64 << 10

// moneyBody refuses a body over moneyBodyMax with 413 — at once when Content-Length says so, and after reading
// moneyBodyMax bytes when it does not (chunked) — and hands h the body it read. Mounted as r = r.With(moneyBody) at
// the top of each money route group.
func moneyBody(h http.Handler) http.Handler {
	tooLarge := fmt.Sprintf("a money request's body can be at most %d KB", moneyBodyMax>>10)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Body == nil || req.Body == http.NoBody {
			h.ServeHTTP(w, req)
			return
		}
		if req.ContentLength > moneyBodyMax {
			writeJSONErr(w, http.StatusRequestEntityTooLarge, tooLarge)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, moneyBodyMax))
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			writeJSONErr(w, http.StatusRequestEntityTooLarge, tooLarge)
			return
		}
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "the body could not be read")
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(w, req)
	})
}

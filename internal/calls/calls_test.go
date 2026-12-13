package calls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCallsAreOnOnlyWithTheSwitchOnAndTheServerAnswering(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) }))
	defer up.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close() // a server that no longer answers

	on := Server{Enabled: true, URL: "wss://calls.talyvor.com", InternalURL: up.URL, APIKey: "k", APISecret: "s"}
	off := on
	off.Enabled = false
	unreachable := on
	unreachable.InternalURL = down.URL
	noSecret := on
	noSecret.APISecret = ""

	if got := on.Status(context.Background()); !got.On || got.URL != "wss://calls.talyvor.com" || got.Message != "" {
		t.Fatalf("switch on and the server answering: got %+v, want on with its URL", got)
	}
	for name, s := range map[string]Server{"switch off": off, "server unreachable": unreachable, "no secret": noSecret} {
		if got := s.Status(context.Background()); got.On || got.URL != "" || got.Message != "Calls aren't on yet." {
			t.Fatalf("%s: got %+v, want off with \"Calls aren't on yet.\"", name, got)
		}
	}
}

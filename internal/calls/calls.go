// Package calls says whether calls in Talyvor Chat are on: the switch is on and the LiveKit media server beside lens
// answers (B68.48, docker-compose.yaml service `livekit`). Off, or with the server unreachable, a call answers
// NotOn and nothing else changes.
package calls

import (
	"context"
	"net/http"
	"time"
)

// NotOn is what a call answers while calls are off or the media server cannot be reached.
const NotOn = "Calls aren't on yet."

// Server is the media server as lens's config names it.
type Server struct {
	Enabled     bool   // LENS_CALLS_ENABLED
	URL         string // LENS_LIVEKIT_URL, where a phone joins
	InternalURL string // LENS_LIVEKIT_INTERNAL_URL, where lens checks it answers
	APIKey      string // LENS_LIVEKIT_API_KEY
	APISecret   string // LENS_LIVEKIT_API_SECRET
	Client      *http.Client
}

// Status is what the phone is told: on, with where to join, or off, with NotOn.
type Status struct {
	On      bool   `json:"on"`
	URL     string `json:"url,omitempty"`
	Message string `json:"message,omitempty"`
}

// Status asks the media server, within two seconds, whether it answers. Calls are on only when the switch is on,
// every name is set and the server answers 200.
func (s Server) Status(ctx context.Context) Status {
	off := Status{Message: NotOn}
	if !s.Enabled || s.URL == "" || s.InternalURL == "" || s.APIKey == "" || s.APISecret == "" {
		return off
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.InternalURL, nil)
	if err != nil {
		return off
	}
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return off
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return off
	}
	return Status{On: true, URL: s.URL}
}

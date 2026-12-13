// Package calls says whether calls in Talyvor Chat are on: the switch is on and the LiveKit media server beside lens
// answers (B68.48, docker-compose.yaml service `livekit`). Off, or with the server unreachable, a call answers
// NotOn and nothing else changes.
package calls

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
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

// B68.49 — A CALL'S ACCESS TOKEN. Lens signs a LiveKit access token (a JWT, HS256, with the server's API key as its
// issuer and secret as its key) for one member device of a chat, for the call's one room: it lets that device join
// within JoinWindow and publish and subscribe audio, video and data, and nothing else — no screen share, no recording,
// no admin, no room list, no room made by asking. Once in, the server keeps the device in the call; the token itself
// is never good for a second join after the window.

// JoinWindow is how long a call token lets its device join, and how long a call rings.
const JoinWindow = 60 * time.Second

// Grant is the token's "video" claim in LiveKit's own names. Every field is set, so nothing falls to a default.
type Grant struct {
	Room                 string   `json:"room"`
	RoomJoin             bool     `json:"roomJoin"`
	RoomCreate           bool     `json:"roomCreate"`
	RoomList             bool     `json:"roomList"`
	RoomRecord           bool     `json:"roomRecord"`
	RoomAdmin            bool     `json:"roomAdmin"`
	CanPublish           bool     `json:"canPublish"`
	CanSubscribe         bool     `json:"canSubscribe"`
	CanPublishData       bool     `json:"canPublishData"`
	CanPublishSources    []string `json:"canPublishSources"`
	CanUpdateOwnMetadata bool     `json:"canUpdateOwnMetadata"`
	IngressAdmin         bool     `json:"ingressAdmin"`
	Hidden               bool     `json:"hidden"`
	Recorder             bool     `json:"recorder"`
}

// Claims is a call token's whole body.
type Claims struct {
	Video Grant `json:"video"`
	jwt.RegisteredClaims
}

// Room is the call's room on the media server: opaque, made from the call's id with the API secret, so it is never
// stored and cannot be guessed from the id alone.
func (s Server) Room(callID string) string {
	mac := hmac.New(sha256.New, []byte(s.APISecret))
	mac.Write([]byte("talyvor-call-room:" + callID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:18])
}

// Token signs the token device identity joins callID's room with, valid from now for JoinWindow.
func (s Server) Token(callID, identity string, now time.Time) (string, time.Time, error) {
	if s.APIKey == "" || s.APISecret == "" || callID == "" || identity == "" {
		return "", time.Time{}, errors.New("calls: a token needs the API key and secret, the call and the device")
	}
	expires := now.Add(JoinWindow)
	claims := Claims{
		Video: Grant{Room: s.Room(callID), RoomJoin: true, CanPublish: true, CanSubscribe: true, CanPublishData: true,
			CanPublishSources: []string{"camera", "microphone"}},
		RegisteredClaims: jwt.RegisteredClaims{Issuer: s.APIKey, Subject: identity, NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires)},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.APISecret))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("calls: sign: %w", err)
	}
	return signed, expires, nil
}

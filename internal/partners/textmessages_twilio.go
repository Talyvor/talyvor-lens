package partners

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// B61.31 — the real text sender: Twilio Programmable Messaging, through a Messaging Service whose sender is the name
// "Talyvor". Lens makes the code; Twilio only carries the text.

// ErrTextRefused is a text the sender would not carry, in Lens's own words.
var ErrTextRefused = errors.New("the number cannot get texts; try again shortly")

// TextRefusedError is Twilio's refusal: its HTTP status (0 when it was not reached) and its error code. It holds no
// number, code or key.
type TextRefusedError struct {
	Status int
	Code   int
}

func (e *TextRefusedError) Error() string {
	return fmt.Sprintf("partners: twilio answered %d (code %d): %v", e.Status, e.Code, ErrTextRefused)
}

func (e *TextRefusedError) Unwrap() error { return ErrTextRefused }

// TwilioTextSender texts a code with Twilio's Messages API, authenticated by an API key's SID and secret.
type TwilioTextSender struct {
	AccountSID          string
	APIKeySID           string
	APIKeySecret        string
	MessagingServiceSID string
	Base                string // https://api.twilio.com unless set
	HTTP                *http.Client
}

// NewTwilioTextSender is the sender for these four values, or nil while any is empty.
func NewTwilioTextSender(accountSID, apiKeySID, apiKeySecret, messagingServiceSID string) *TwilioTextSender {
	if accountSID == "" || apiKeySID == "" || apiKeySecret == "" || messagingServiceSID == "" {
		return nil
	}
	return &TwilioTextSender{AccountSID: accountSID, APIKeySID: apiKeySID, APIKeySecret: apiKeySecret, MessagingServiceSID: messagingServiceSID}
}

// Name is "twilio".
func (*TwilioTextSender) Name() string { return "twilio" }

// Sandbox is false: a number it confirms counts live.
func (*TwilioTextSender) Sandbox() bool { return false }

var twilioHTTP = &http.Client{Timeout: 15 * time.Second}

// SendCode texts code to phone. The second line lets a phone offer to fill the code in.
func (s *TwilioTextSender) SendCode(ctx context.Context, phone, code string) error {
	return s.send(ctx, phone, "Your Talyvor code is "+code+". Never share it.\n@app.talyvor.com #"+code)
}

// SendInvite texts phone the link a person sent to join them on Talyvor (B68.35).
func (s *TwilioTextSender) SendInvite(ctx context.Context, phone, name, link string) error {
	return s.send(ctx, phone, InviteText(name, link))
}

// send texts body to phone.
func (s *TwilioTextSender) send(ctx context.Context, phone, body string) error {
	base := s.Base
	if base == "" {
		base = "https://api.twilio.com"
	}
	form := url.Values{
		"To":                  {phone},
		"MessagingServiceSid": {s.MessagingServiceSID},
		"Body":                {body},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/2010-04-01/Accounts/"+url.PathEscape(s.AccountSID)+"/Messages.json",
		strings.NewReader(form.Encode()))
	if err != nil {
		return s.refused(phone, 0, 0)
	}
	req.SetBasicAuth(s.APIKeySID, s.APIKeySecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := s.HTTP
	if client == nil {
		client = twilioHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return s.refused(phone, 0, 0)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	var answer struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(raw, &answer)
	return s.refused(phone, resp.StatusCode, answer.Code)
}

// refused logs a refusal with the number's last 2 digits only, and answers it.
func (s *TwilioTextSender) refused(phone string, status, code int) error {
	slog.Warn("partners: twilio refused a text", slog.Int("status", status), slog.Int("twilio_code", code),
		slog.String("to", "…"+phone[max(0, len(phone)-2):]))
	return &TextRefusedError{Status: status, Code: code}
}

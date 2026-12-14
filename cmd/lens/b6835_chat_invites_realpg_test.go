package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/workspace"
)

// b6835Texter is a text sender that keeps what it was asked to send, and refuses the numbers in stopped as Twilio
// refuses a number that answered STOP.
type b6835Texter struct {
	mu      sync.Mutex
	sent    []string // number, name and link of each text
	stopped map[string]bool
}

func (*b6835Texter) Name() string                                   { return "b6835" }
func (*b6835Texter) Sandbox() bool                                  { return false }
func (*b6835Texter) SendCode(context.Context, string, string) error { return nil }
func (f *b6835Texter) SendInvite(_ context.Context, phone, name, link string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped[phone] {
		return &partners.TextRefusedError{Status: http.StatusBadRequest, Code: partners.TwilioUnsubscribed}
	}
	f.sent = append(f.sent, phone+" "+name+" "+link)
	return nil
}

func (f *b6835Texter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// b6835Invites is B68.23's people with the invite routes mounted, and Dan: someone who has just signed up, passed the
// identity check and taken a handle.
type b6835Invites struct {
	*b6823People
	dan    string
	texter *b6835Texter
}

func newB6835Invites(t *testing.T, ws string) *b6835Invites {
	t.Helper()
	c := &b6835Invites{b6823People: newB6823People(t, ws), texter: &b6835Texter{stopped: map[string]bool{}}}
	mountChatInviteRoutes(c.r, c.store, func() partners.TextSender { return c.texter })
	c.r.Get("/v1/public/chat-invites/{token}", publicChatInviteHandler(c.store))
	c.dan = workspace.FirstAccountID("test|" + ws + "-dan")
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspace_verifications
		(workspace_id, level, subject, method, status, evidence_ref, verified_name) VALUES ($1, 2, 'person', 'test', 'completed', $2, 'Daniel Ng')`,
		c.dan, "ev-"+c.dan); err != nil {
		t.Fatal(err)
	}
	if code, out := c.call(c.dan, http.MethodPut, "/v1/chat/me", `{"handle":"dan","name":"Dan"}`); code != http.StatusOK {
		t.Fatalf("Dan takes a handle = %d %v", code, out)
	}
	return c
}

// contact is where a and b stand as contacts: "accepted", "asked", "declined" or "" for no row.
func (c *b6835Invites) contact(a, b string) string {
	c.t.Helper()
	var status string
	err := c.pool.QueryRow(context.Background(), `SELECT coalesce(max(status), '') FROM chat_contacts
		WHERE (asker_id = $1 AND asked_id = $2) OR (asker_id = $2 AND asked_id = $1)`, a, b).Scan(&status)
	if err != nil {
		c.t.Fatal(err)
	}
	return status
}

// B68.35 — a link made to share holds a 32-character token, works for 14 days and shows whoever opens it only the
// sender's chosen name. Someone whose identity check has not passed can't use it and it stays as it was; the first
// person with a passed check who uses it becomes the sender's contact, and then it is used for everyone. The sender
// can't use their own link, someone whose ask the sender declined can't use it to overturn that, an expired link is
// used by nobody, and Lens keeps only the token's SHA-256.
func TestB6835_ALinkJoinsOnceAndExpires(t *testing.T) {
	t.Parallel()
	c := newB6835Invites(t, "ws-b6835-link")

	code, out := c.call(c.ada, http.MethodPost, "/v1/chat/invites", `{}`)
	link, _ := out["link"].(string)
	token := strings.TrimPrefix(link, economy.ChatInviteLinkBase)
	if code != http.StatusCreated || !strings.HasPrefix(link, economy.ChatInviteLinkBase) || len(token) != 32 {
		t.Fatalf("make a link = %d %v; want 201 and a link with a 32-character token", code, out)
	}
	expires, err := time.Parse(time.RFC3339Nano, out["expires_at"].(string))
	if err != nil || time.Until(expires) < 14*24*time.Hour-time.Minute || time.Until(expires) > 14*24*time.Hour+time.Minute {
		t.Fatalf("the link expires at %v; want 14 days from now", out["expires_at"])
	}
	var kept int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_invites WHERE token_sha256 = $1 OR id = $2`,
		token, token).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("rows holding the token itself = %d, %v; want none", kept, err)
	}

	code, page := c.raw("", http.MethodGet, "/v1/public/chat-invites/"+token, "")
	var view map[string]any
	_ = json.Unmarshal([]byte(page), &view)
	var keys []string
	for k := range view {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if code != http.StatusOK || strings.Join(keys, ",") != "expires_at,name" || view["name"] != "Ada" {
		t.Fatalf("open the link signed out = %d %s; want only Ada's chosen name and when it expires", code, page)
	}
	for _, private := range []string{c.ada, c.ws, "Lovelace", "ada\""} {
		if strings.Contains(page, private) {
			t.Fatalf("the link's page %s holds %q", page, private)
		}
	}

	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/invites/"+token+"/use", ``); code != http.StatusConflict {
		t.Fatalf("Ada uses her own link = %d %v; want 409", code, out)
	}
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/invites/"+token+"/use", ``); code != http.StatusForbidden || c.contact(c.carol, c.ada) != "" {
		t.Fatalf("Carol, unchecked, uses the link = %d %v; want 403 and no contact", code, out)
	}
	code, out = c.call(c.dan, http.MethodPost, "/v1/chat/invites/"+token+"/use", ``)
	if person, _ := out["person"].(map[string]any); code != http.StatusOK || person["id"] != c.id(c.ada) || person["name"] != "Ada" {
		t.Fatalf("Dan uses the link = %d %v; want 200 and Ada", code, out)
	}
	if got := c.contact(c.dan, c.ada); got != "accepted" {
		t.Fatalf("Dan and Ada after the link = %q; want accepted contacts", got)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/invites/"+token+"/use", ``); code != http.StatusGone || c.contact(c.bob, c.ada) != "" {
		t.Fatalf("Bob uses the link Dan used = %d %v; want 410 and no contact", code, out)
	}
	if code, _ := c.raw("", http.MethodGet, "/v1/public/chat-invites/"+token, ""); code != http.StatusGone {
		t.Fatalf("open a used link = %d; want 410", code)
	}

	if _, err := c.pool.Exec(context.Background(), `INSERT INTO chat_contacts (asker_id, asked_id, workspace_id, status, answered_at)
		VALUES ($1, $2, $3, 'declined', now())`, c.bob, c.ada, c.ws); err != nil {
		t.Fatal(err)
	}
	_, out = c.call(c.ada, http.MethodPost, "/v1/chat/invites", ``)
	declined := strings.TrimPrefix(out["link"].(string), economy.ChatInviteLinkBase)
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/invites/"+declined+"/use", ``); code != http.StatusGone || c.contact(c.bob, c.ada) != "declined" {
		t.Fatalf("Bob, whose ask Ada declined, uses her link = %d %v; want 410 and her decline kept", code, out)
	}
	if code, _ := c.raw("", http.MethodGet, "/v1/public/chat-invites/"+declined, ""); code != http.StatusOK {
		t.Fatalf("open the link Bob could not use = %d; want 200: it stays as it was", code)
	}

	_, out = c.call(c.ada, http.MethodPost, "/v1/chat/invites", ``)
	old := strings.TrimPrefix(out["link"].(string), economy.ChatInviteLinkBase)
	if _, err := c.pool.Exec(context.Background(), `UPDATE chat_invites SET created_at = now() - interval '15 days',
		expires_at = now() - interval '1 day' WHERE id = $1`, out["id"]); err != nil {
		t.Fatal(err)
	}
	if code, out := c.call(c.dan, http.MethodPost, "/v1/chat/invites/"+old+"/use", ``); code != http.StatusGone {
		t.Fatalf("Dan uses an expired link = %d %v; want 410", code, out)
	}
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/invites", ``); code != http.StatusForbidden {
		t.Fatalf("Carol, unchecked, makes a link = %d %v; want 403", code, out)
	}
}

// B68.35 — invites are not texted until Nick sets LENS_CHAT_INVITE_TEXTS_PER_DAY: a text to someone not on Talyvor
// needs their consent. Unset, a text is refused, nothing is sent or kept, and a link to share still works.
func TestB6835_InvitesAreNotTextedUntilNickSetsTheLimit(t *testing.T) {
	t.Parallel()
	c := newB6835Invites(t, "ws-b6835-off")
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/invites", `{"phone":"+447911123456"}`); code != http.StatusForbidden || c.texter.count() != 0 {
		t.Fatalf("text an invite with no limit set = %d %v; want 403 and nothing sent", code, out)
	}
	var kept int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_invites WHERE via = 'text'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 0 {
		t.Fatalf("texted invites kept = %d; want 0", kept)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/invites", ``); code != http.StatusCreated || out["link"] == nil {
		t.Fatalf("make a link with texting off = %d %v; want 201 and the link", code, out)
	}
}

// B68.35 — an invite is texted to one UK number, never shown back to its sender; each person texts at most the day's
// limit, and another person's limit is their own. A number the sender refuses as having answered STOP is kept by its
// hash, and nobody texts it again: the sender is not even asked, and nothing is kept of a text that was not sent.
func TestB6835_TextsAreLimitedADayAndAStoppedNumberIsNeverTextedAgain(t *testing.T) {
	t.Parallel()
	c := newB6835Invites(t, "ws-b6835-text")
	c.store.SetChatInviteTextsPerDay(2)
	text := func(user, phone string) (int, map[string]any) {
		return c.call(user, http.MethodPost, "/v1/chat/invites", `{"phone":"`+phone+`"}`)
	}

	if code, out := text(c.ada, "+33 6 12 34 56 78"); code != http.StatusBadRequest || c.texter.count() != 0 {
		t.Fatalf("text a French number = %d %v; want 400 and nothing sent", code, out)
	}
	code, out := text(c.ada, "+44 7911 123456")
	if _, shown := out["link"]; code != http.StatusCreated || shown || out["sandbox"] != false || c.texter.count() != 1 {
		t.Fatalf("text a UK number = %d %v; want 201, one text and no link shown", code, out)
	}
	if sent := c.texter.sent[0]; !strings.HasPrefix(sent, "+447911123456 Ada "+economy.ChatInviteLinkBase) {
		t.Fatalf("the text went as %q; want to +447911123456 from Ada with the link", sent)
	}
	if code, _ := text(c.ada, "+447911123457"); code != http.StatusCreated {
		t.Fatalf("Ada's second text = %d; want 201", code)
	}
	if code, out := text(c.ada, "+447911123458"); code != http.StatusTooManyRequests || c.texter.count() != 2 {
		t.Fatalf("Ada's third text of the day = %d %v; want 429 and nothing sent", code, out)
	}
	if code, _ := text(c.bob, "+447911123458"); code != http.StatusCreated || c.texter.count() != 3 {
		t.Fatalf("Bob's first text = %d; want 201: Ada's limit is hers", code)
	}

	c.texter.stopped["+447911999000"] = true
	if code, out := text(c.bob, "+447911999000"); code != http.StatusConflict {
		t.Fatalf("text a number that answered STOP = %d %v; want 409", code, out)
	}
	delete(c.texter.stopped, "+447911999000")
	if code, out := text(c.dan, "+44 7911 999000"); code != http.StatusConflict || c.texter.count() != 3 {
		t.Fatalf("Dan texts the number that answered STOP = %d %v; want 409 and the sender never asked", code, out)
	}
	var stops, texts int
	if err := c.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM chat_text_stops WHERE phone_sha256 = $1),
		(SELECT count(*) FROM chat_invites WHERE via = 'text')`, economy.ChatPhoneDigest("+447911999000")).Scan(&stops, &texts); err != nil {
		t.Fatal(err)
	}
	if stops != 1 || texts != 3 {
		t.Fatalf("stops kept = %d, texts kept = %d; want the number's hash once and only the 3 texts sent", stops, texts)
	}
	if code, _ := text(c.bob, "+447911123459"); code != http.StatusCreated {
		t.Fatalf("Bob's text after a refused one = %d; want 201: a text not sent counts for nothing", code)
	}
}

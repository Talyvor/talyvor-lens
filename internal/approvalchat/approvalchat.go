// Package approvalchat is Slack and Teams approvals (B56.16): a workspace on a plan with slack_teams_approvals saves
// one incoming webhook, Slack's or Teams', and each approval filed is posted there — the agent, the payee or model,
// the amount, the reason, the expiry and one button that opens the approval in Talyvor. The decision is made in
// Talyvor with the passkey; the post carries no action Slack or Teams could send back, and no route takes one.
//
// B68.65 widens it the same way and no further: Discord's incoming webhooks are a third kind, and the webhook says
// what it is sent — approvals, receipts of the agents' payments, or both. A receipt names the agent, the payee, the
// amount and a button that opens the agent in Talyvor; never a balance, an account number or a card. Every post goes
// out as Talyvor, never as a person.
//
// The webhook's URL is its credential, so it is kept as a provider key is (internal/byok): sealed by internal/envelope
// with the workspace and kind as aad, accepted only while LENS_PROVIDER_SECRET_KEK is armed, and never returned —
// an answer names its kind and host. Errors from a delivery are stripped of the URL before anyone logs them.
//
// B68.77: a test (synthetic) workspace's posts never leave Lens. Each one's exact body is kept instead, the latest
// maxCaptures of them, and the testers read them back through the synthetic-key routes (Captured).
package approvalchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/plans"
)

// The kinds of webhook.
const (
	Slack   = "slack"
	Teams   = "teams"
	Discord = "discord"
)

// ErrInvalidHook is a webhook that is not Slack's, Teams' or Discord's.
var ErrInvalidHook = errors.New("approvalchat: the webhook must be a Slack incoming webhook (https://hooks.slack.com/...), " +
	"a Teams one (https://...webhook.office.com, ...logic.azure.com or ...api.powerplatform.com) " +
	"or a Discord one (https://discord.com/api/webhooks/...)")

// ErrNothingSent is a webhook that would be sent neither approvals nor receipts.
var ErrNothingSent = errors.New("approvalchat: the webhook must be sent approvals, receipts or both")

// Hook is what is ever shown of a saved webhook: its kind, its host and what it is sent.
type Hook struct {
	Kind      string    `json:"kind"`
	Host      string    `json:"host"`
	Approvals bool      `json:"approvals"`
	Receipts  bool      `json:"receipts"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Sends is what a webhook is sent; a nil field keeps its default, approvals on and receipts off.
type Sends struct {
	Approvals *bool `json:"approvals"`
	Receipts  *bool `json:"receipts"`
}

// Approval is one approval as it is posted; the amount is already in words (economy.LXCMoney).
type Approval struct {
	ID, Agent, To, Amount, Reason, URL string
	ExpiresAt                          time.Time
}

// Receipt is one payment an agent made, as it is posted: who paid whom how much, the amount already in words. It has
// no field for a balance, an account number or a card, so none can be posted.
type Receipt struct {
	EntryID, Agent, To, Amount, URL string
}

// maxCaptures is how many of a test workspace's posts are kept; older ones are deleted as new ones come.
const maxCaptures = 100

// Capture is one post a test workspace's webhook would have been sent: its kind, approval or receipt, the exact JSON
// body and when. It holds no part of the webhook's URL.
type Capture struct {
	Kind string          `json:"kind"`
	What string          `json:"what"`
	Body json.RawMessage `json:"body"`
	At   time.Time       `json:"at"`
}

// Store keeps workspaces' webhooks, sealed, and posts approvals to them.
type Store struct {
	pool   *pgxpool.Pool
	ring   *envelope.Keyring
	client *http.Client
	tries  int
	pause  time.Duration
}

// New returns a Store sealing under ring and posting through client; a nil client is one that waits 10 seconds and
// follows no redirect, since a redirect could send an approval anywhere.
func New(pool *pgxpool.Pool, ring *envelope.Keyring, client *http.Client) *Store {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Store{pool: pool, ring: ring, client: client, tries: 3, pause: time.Second}
}

func aad(workspaceID, kind string) []byte { return []byte(workspaceID + "|approval_chat|" + kind) }

// Allowed reports whether u can be kind's incoming webhook: https on the default port, on Slack's or Microsoft's own
// webhook hosts, or Discord's under /api/webhooks/, so a saved URL cannot point Lens at anything else.
func Allowed(kind string, u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch kind {
	case Slack:
		return host == "hooks.slack.com"
	case Teams:
		for _, s := range []string{".webhook.office.com", ".logic.azure.com", ".api.powerplatform.com"} {
			if strings.HasSuffix(host, s) {
				return true
			}
		}
	case Discord:
		switch host {
		case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
			return strings.HasPrefix(u.Path, "/api/webhooks/")
		}
	}
	return false
}

// On reports whether workspaceID's plan has Slack and Teams approvals.
func (s *Store) On(ctx context.Context, workspaceID string) (bool, error) {
	w, err := plans.Of(ctx, s.pool, workspaceID)
	return w.SlackTeamsApprovals, err
}

// Put saves (or replaces) the workspace's webhook and what it is sent. It refuses, with a *plans.Refusal, a plan
// without it.
func (s *Store) Put(ctx context.Context, workspaceID, kind, rawURL string, sends Sends) (Hook, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || len(rawURL) > 2048 || !Allowed(kind, u) {
		return Hook{}, ErrInvalidHook
	}
	h := Hook{Kind: kind, Host: strings.ToLower(u.Hostname()), Approvals: true}
	if sends.Approvals != nil {
		h.Approvals = *sends.Approvals
	}
	if sends.Receipts != nil {
		h.Receipts = *sends.Receipts
	}
	if !h.Approvals && !h.Receipts {
		return Hook{}, ErrNothingSent
	}
	w, err := plans.Of(ctx, s.pool, workspaceID)
	if err != nil {
		return Hook{}, fmt.Errorf("approvalchat: %w", err)
	}
	if !w.SlackTeamsApprovals {
		return Hook{}, w.RefuseSlackTeams(plans.Current())
	}
	sealed, err := s.ring.Seal([]byte(u.String()), aad(workspaceID, kind))
	if err != nil {
		return Hook{}, fmt.Errorf("approvalchat: seal: %w", err)
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO workspace_approval_chat (workspace_id, kind, host, key_id, wrapped_dek, dek_nonce, ciphertext, ct_nonce, approvals, receipts)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (workspace_id) DO UPDATE SET kind = EXCLUDED.kind, host = EXCLUDED.host, key_id = EXCLUDED.key_id,
			wrapped_dek = EXCLUDED.wrapped_dek, dek_nonce = EXCLUDED.dek_nonce, ciphertext = EXCLUDED.ciphertext,
			ct_nonce = EXCLUDED.ct_nonce, approvals = EXCLUDED.approvals, receipts = EXCLUDED.receipts, updated_at = NOW()
		RETURNING updated_at`,
		workspaceID, kind, h.Host, sealed.KeyID, sealed.WrappedDEK, sealed.DEKNonce, sealed.Ciphertext, sealed.CTNonce,
		h.Approvals, h.Receipts).Scan(&h.UpdatedAt)
	if err != nil {
		return Hook{}, fmt.Errorf("approvalchat: save the webhook: %w", err)
	}
	return h, nil
}

// Get is the workspace's webhook as it is shown; nil when it has none.
func (s *Store) Get(ctx context.Context, workspaceID string) (*Hook, error) {
	var h Hook
	err := s.pool.QueryRow(ctx, `SELECT kind, host, approvals, receipts, updated_at FROM workspace_approval_chat WHERE workspace_id = $1`,
		workspaceID).Scan(&h.Kind, &h.Host, &h.Approvals, &h.Receipts, &h.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("approvalchat: read the webhook: %w", err)
	}
	return &h, nil
}

// Delete forgets the workspace's webhook; false when it had none.
func (s *Store) Delete(ctx context.Context, workspaceID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM workspace_approval_chat WHERE workspace_id = $1`, workspaceID)
	if err != nil {
		return false, fmt.Errorf("approvalchat: delete the webhook: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// Post sends a to the workspace's webhook, while its plan has Slack and Teams approvals and the webhook is sent
// approvals; otherwise it sends nothing. A 429, a 5xx or a failed connection is tried again, up to three times in all;
// any other answer is final, so a webhook that took the post is never sent it twice.
func (s *Store) Post(ctx context.Context, workspaceID string, a Approval) error {
	return s.deliver(ctx, workspaceID, "approvals", "approval "+a.ID, func(kind string) any { return message(kind, a) })
}

// PostReceipt sends r to the workspace's webhook, once per payment, while its plan has Slack and Teams approvals and
// the webhook is sent receipts; otherwise it sends nothing.
func (s *Store) PostReceipt(ctx context.Context, workspaceID string, r Receipt) error {
	return s.deliver(ctx, workspaceID, "receipts", "receipt "+r.EntryID, func(kind string) any { return receiptMessage(kind, r) })
}

// deliver posts what msg makes for the webhook's kind, when the webhook is sent what (approvals or receipts). A
// receipt is marked posted before it goes, so two sweeps reading the same payment never both post it.
func (s *Store) deliver(ctx context.Context, workspaceID, what, name string, msg func(kind string) any) error {
	var kind string
	var approvals, receipts, test bool
	var sealed envelope.Sealed
	err := s.pool.QueryRow(ctx, `SELECT c.kind, c.approvals, c.receipts, c.key_id, c.wrapped_dek, c.dek_nonce, c.ciphertext, c.ct_nonce,
			COALESCE(w.synthetic, false)
		FROM workspace_approval_chat c LEFT JOIN workspaces w ON w.id = c.workspace_id WHERE c.workspace_id = $1`, workspaceID).
		Scan(&kind, &approvals, &receipts, &sealed.KeyID, &sealed.WrappedDEK, &sealed.DEKNonce, &sealed.Ciphertext, &sealed.CTNonce, &test)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("approvalchat: read the webhook: %w", err)
	}
	if (what == "approvals" && !approvals) || (what == "receipts" && !receipts) {
		return nil
	}
	if on, err := s.On(ctx, workspaceID); err != nil || !on {
		return err
	}
	body, err := json.Marshal(msg(kind))
	if err != nil {
		return err
	}
	var hook string
	if err := s.ring.Use(sealed, aad(workspaceID, kind), func(pt []byte) error { hook = string(pt); return nil }); err != nil {
		return fmt.Errorf("approvalchat: the %s webhook of %s cannot be opened, so it must be saved again: %w", kind, workspaceID, err)
	}
	if what == "receipts" {
		tag, err := s.pool.Exec(ctx, `INSERT INTO approval_chat_receipts (workspace_id, entry_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			workspaceID, strings.TrimPrefix(name, "receipt "))
		if err != nil {
			return fmt.Errorf("approvalchat: mark %s posted: %w", name, err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		// A sweep reads minutes back, so a day of marks is plenty.
		_, _ = s.pool.Exec(ctx, `DELETE FROM approval_chat_receipts WHERE workspace_id = $1 AND posted_at < NOW() - INTERVAL '1 day'`, workspaceID)
	}
	if test {
		return s.capture(ctx, workspaceID, kind, strings.TrimSuffix(what, "s"), body)
	}
	for try := 1; ; try++ {
		again, err := s.send(ctx, hook, body)
		if err == nil || !again || try == s.tries {
			if err != nil {
				return fmt.Errorf("approvalchat: posting %s to %s: %w", name, kind, err)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("approvalchat: posting %s to %s: %w", name, kind, ctx.Err())
		case <-time.After(time.Duration(try) * s.pause):
		}
	}
}

// capture keeps body as what a test workspace's webhook would have been sent, and only the latest maxCaptures.
func (s *Store) capture(ctx context.Context, workspaceID, kind, what string, body []byte) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO approval_chat_captures (workspace_id, kind, what, body) VALUES ($1, $2, $3, $4)`,
		workspaceID, kind, what, string(body)); err != nil { // a string: under PgBouncer a []byte would be bytea (B39.1)
		return fmt.Errorf("approvalchat: keep a test workspace's %s: %w", what, err)
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM approval_chat_captures WHERE workspace_id = $1 AND id <= (
		SELECT id FROM approval_chat_captures WHERE workspace_id = $1 ORDER BY id DESC OFFSET $2 LIMIT 1)`, workspaceID, maxCaptures)
	return nil
}

// Captured is what a test workspace's webhook would have been sent, newest last; test is false, and there are none,
// for a workspace that is not a test one.
func (s *Store) Captured(ctx context.Context, workspaceID string) (posts []Capture, test bool, err error) {
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT synthetic FROM workspaces WHERE id = $1), false)`, workspaceID).
		Scan(&test); err != nil || !test {
		return nil, false, err
	}
	rows, err := s.pool.Query(ctx, `SELECT kind, what, body, created_at FROM approval_chat_captures WHERE workspace_id = $1 ORDER BY id`,
		workspaceID)
	if err != nil {
		return nil, true, fmt.Errorf("approvalchat: read a test workspace's posts: %w", err)
	}
	defer rows.Close()
	posts = []Capture{}
	for rows.Next() {
		var c Capture
		if err := rows.Scan(&c.Kind, &c.What, &c.Body, &c.At); err != nil {
			return nil, true, err
		}
		posts = append(posts, c)
	}
	return posts, true, rows.Err()
}

// send posts body once; again says whether another try is safe and may succeed. Its error never holds the URL.
func (s *Store) send(ctx context.Context, hook string, body []byte) (again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("the webhook cannot be posted to")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // a *url.Error quotes the URL
		}
		return true, err
	}
	_ = resp.Body.Close()
	switch c := resp.StatusCode; {
	case c >= 200 && c <= 299:
		return false, nil
	case c == http.StatusTooManyRequests || c >= 500:
		return true, fmt.Errorf("the webhook answered HTTP %d", c)
	default:
		return false, fmt.Errorf("the webhook answered HTTP %d", c)
	}
}

// message is a as kind's webhook takes it: a Slack message with a link button, a Teams Adaptive Card with one
// Action.OpenUrl, or a Discord embed whose title is the link. The agent named itself and wrote the reason, so neither
// can mention anyone or hide a link behind words.
func message(kind string, a Approval) any {
	line := a.Agent + " wants to spend " + a.Amount
	if a.To != "" {
		line = a.Agent + " wants to pay " + a.To + " " + a.Amount
	}
	expires := "Expires " + a.ExpiresAt.UTC().Format("2 Jan 2006, 15:04 UTC")
	if kind == Discord {
		lines := []string{line}
		if a.Reason != "" {
			lines = append(lines, a.Reason)
		}
		return discordMessage("Approval needed", append(lines, expires), a.URL)
	}
	if kind == Teams {
		safe := strings.NewReplacer("[", "(", "]", ")").Replace
		body := []any{
			map[string]any{"type": "TextBlock", "text": "Approval needed", "weight": "Bolder", "size": "Medium"},
			map[string]any{"type": "TextBlock", "text": safe(line), "wrap": true},
		}
		if a.Reason != "" {
			body = append(body, map[string]any{"type": "TextBlock", "text": safe(a.Reason), "wrap": true, "isSubtle": true})
		}
		body = append(body, map[string]any{"type": "TextBlock", "text": expires, "isSubtle": true})
		return map[string]any{"type": "message", "attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content": map[string]any{"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.4",
				"body": body, "actions": []any{map[string]any{"type": "Action.OpenUrl", "title": "Open in Talyvor", "url": a.URL}}},
		}}}
	}
	safe := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	text := "*Approval needed*\n" + safe(line)
	if a.Reason != "" {
		text += "\n" + safe(a.Reason)
	}
	return map[string]any{
		"text": "Approval needed: " + safe(line),
		"blocks": []any{
			map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text + "\n" + expires}},
			map[string]any{"type": "actions", "elements": []any{map[string]any{"type": "button", "style": "primary",
				"text": map[string]any{"type": "plain_text", "text": "Open in Talyvor"}, "url": a.URL}}},
		},
	}
}

// receiptMessage is r as kind's webhook takes it, in the same shapes as an approval: the agent, the payee, the amount
// and one button that opens it in Talyvor.
func receiptMessage(kind string, r Receipt) any {
	line := r.Agent + " paid " + r.Amount
	if r.To != "" {
		line = r.Agent + " paid " + r.To + " " + r.Amount
	}
	switch kind {
	case Discord:
		return discordMessage("Payment made", []string{line}, r.URL)
	case Teams:
		safe := strings.NewReplacer("[", "(", "]", ")").Replace
		return map[string]any{"type": "message", "attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content": map[string]any{"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.4",
				"body": []any{
					map[string]any{"type": "TextBlock", "text": "Payment made", "weight": "Bolder", "size": "Medium"},
					map[string]any{"type": "TextBlock", "text": safe(line), "wrap": true},
				},
				"actions": []any{map[string]any{"type": "Action.OpenUrl", "title": "Open in Talyvor", "url": r.URL}}},
		}}}
	}
	safe := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	return map[string]any{
		"text": "Payment made: " + safe(line),
		"blocks": []any{
			map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "*Payment made*\n" + safe(line)}},
			map[string]any{"type": "actions", "elements": []any{map[string]any{"type": "button",
				"text": map[string]any{"type": "plain_text", "text": "Open in Talyvor"}, "url": r.URL}}},
		},
	}
}

// discordMessage is a Discord webhook post: one embed whose title opens it in Talyvor, posted as Talyvor and allowed
// to mention no one. Square brackets become round ones, so no line can hide a link behind words.
func discordMessage(title string, lines []string, link string) any {
	safe := strings.NewReplacer("[", "(", "]", ")").Replace
	for i, l := range lines {
		lines[i] = safe(l)
	}
	return map[string]any{
		"username":         "Talyvor",
		"allowed_mentions": map[string]any{"parse": []string{}},
		"embeds": []any{map[string]any{"title": title + " · Open in Talyvor", "url": link,
			"description": strings.Join(lines, "\n")}},
	}
}

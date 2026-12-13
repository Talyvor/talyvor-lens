package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/approvalchat"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/issuerfake"
	"github.com/talyvor/lens/internal/partners"
)

// B68.65 — a Team workspace's owner saves a Discord incoming webhook sent receipts only. It is kept sealed and is in
// no answer; an agent's card payment is posted to it once, however often the sweep reads it, as the agent, the payee,
// the amount and a link to the agent in Talyvor — with no balance, account number or card, mentioning no one and as
// Talyvor. An approval is not posted to it, a failing webhook is logged without itself, and no route takes anything
// back.
func TestB6865_ReceiptsPostToDiscordOneWay(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b6865"
	const discordURL = "https://discord.com/api/webhooks/6865000000/discordsecretb6865"
	var issuer *issuerfake.Issuer
	b := newB468Payer(t, pool, ws, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(store *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			layer, err := money.NewRegistry(money.Config{Sandbox: money.NewSandbox(reg, "whsec_b6865"), Clearances: b468Cleared{}, Limits: store.MoneyLimits(),
				Audit: store, Ledger: moneyLedger{store}, Replays: money.NewReplayStore(pool),
				Switches: money.SwitchSet{{Capability: money.CapCards, Partner: issuerfake.Name}: true}})
			if err != nil {
				t.Fatal(err)
			}
			issuer = issuerfake.New(store.AuthorizeCardCharge)
			if err := layer.Register(issuer.Adapter()); err != nil {
				t.Fatal(err)
			}
			return layer
		})
	if _, err := pool.Exec(ctx, `INSERT INTO subscriptions (workspace_id, stripe_subscription_id, stripe_customer_id, price_id, status, livemode, last_event_at, plan)
		VALUES ($1, 'sub_b6865', 'cus_b6865', 'price_team', 'active', false, NOW(), 'team')`, ws); err != nil {
		t.Fatal(err)
	}
	var partnerAccount string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'GBP'`, ws).
		Scan(&partnerAccount); err != nil {
		t.Fatal(err)
	}
	if _, err := b.store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
		IdempotencyKey: "b6865-top-up", Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
			{AccountID: partnerAccount, AmountMinor: -100000}, {AccountID: b.acct.ID, AmountMinor: 100000}}}); err != nil {
		t.Fatal(err)
	}
	charge := func(merchant string, minor int64) economy.MoneyCard {
		t.Helper()
		batch, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: b.acct.AgentID, Currency: "GBP",
			IdempotencyKey: "b6865-" + merchant, Cards: []economy.MoneyCard{{Merchant: merchant, CapMinor: minor}}})
		if err != nil {
			t.Fatal(err)
		}
		if batch, err = b.store.ApproveCardBatch(ctx, ws, batch.ID, "owner"); err != nil {
			t.Fatal(err)
		}
		c := batch.Cards[0]
		if ok, reason, err := issuer.Charge(ctx, issuerRef(t, pool, c.ID), c.Merchant, money.Amount{Minor: minor, Asset: "GBP"}); !ok || err != nil {
			t.Fatalf("charge at %s = %v %q %v, want approved", merchant, ok, reason, err)
		}
		return c
	}

	// The fake Discord: every request is kept; while failing, each answers 503.
	type post struct {
		host, path string
		raw        []byte
	}
	var mu sync.Mutex
	var got []post
	failing := false
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		got = append(got, post{r.Host, r.URL.Path, raw})
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(fake.Close)
	roots := x509.NewCertPool()
	roots.AddCert(fake.Certificate())
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, fake.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"},
	}}
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{9}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	chat := approvalchat.New(pool, ring, client)
	b.store.SetApprovalChat(chat)

	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r := chi.NewRouter()
	mountApprovalChatRoutes(r, chat)
	var answers strings.Builder
	call := func(method, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/workspaces/"+ws+"/approval-chat", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT,
			UserID: "owner", Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		answers.WriteString(w.Body.String())
		return w.Code, w.Body.String()
	}

	// Only a Discord webhook under /api/webhooks/, and only one sent something.
	for _, bad := range []string{`{"kind":"discord","url":"https://discord.com/channels/6865/1"}`,
		`{"kind":"discord","url":"https://discord.com.evil.example/api/webhooks/1/x"}`,
		`{"kind":"discord","url":"` + discordURL + `","approvals":false,"receipts":false}`} {
		if code, body := call(http.MethodPut, bad); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s, want 400", bad, code, body)
		}
	}
	if code, body := call(http.MethodPut, `{"kind":"discord","url":"`+discordURL+`","approvals":false,"receipts":true}`); code != http.StatusOK ||
		!strings.Contains(body, `"kind":"discord"`) || !strings.Contains(body, `"host":"discord.com"`) ||
		!strings.Contains(body, `"approvals":false`) || !strings.Contains(body, `"receipts":true`) {
		t.Fatalf("saving a Discord webhook for receipts = %d %s", code, body)
	}
	if code, body := call(http.MethodGet, ""); code != http.StatusOK || !strings.Contains(body, `"kind":"discord"`) || !strings.Contains(body, `"receipts":true`) {
		t.Errorf("GET = %d %s", code, body)
	}
	var ciphertext []byte
	if err := pool.QueryRow(ctx, `SELECT ciphertext FROM workspace_approval_chat WHERE workspace_id = $1`, ws).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte("discordsecretb6865")) || bytes.Contains(ciphertext, []byte("/api/webhooks/")) {
		t.Errorf("the Discord webhook is stored in the clear")
	}

	// An agent's card payment is posted once, however often the sweep reads it.
	card := charge("Fly.io", 1234)
	for range 2 {
		if _, err := b.store.NotifySpending(ctx, ws, nil, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	posts := append([]post(nil), got...)
	mu.Unlock()
	if len(posts) != 1 {
		t.Fatalf("%d posts reached Discord, want 1: %v", len(posts), posts)
	}
	raw := string(posts[0].raw)
	if posts[0].host != "discord.com" || posts[0].path != "/api/webhooks/6865000000/discordsecretb6865" {
		t.Errorf("the receipt went to %s%s", posts[0].host, posts[0].path)
	}
	for _, want := range []string{"Payment made", "Payer paid Fly.io GBP 12.34", `"url":"` + economy.ReceiptLinkBase + b.acct.AgentID + `"`,
		`"username":"Talyvor"`, `"allowed_mentions":{"parse":[]}`} {
		if !strings.Contains(raw, want) {
			t.Errorf("the receipt lacks %q: %s", want, raw)
		}
	}
	// No balance (1,000.00 less 12.34), no account number, no card.
	for _, never := range []string{"balance", "Balance", "987.66", "98766", "55779911", "200000", b.acct.ID, card.ID, "components"} {
		if strings.Contains(raw, never) {
			t.Errorf("the receipt holds %q: %s", never, raw)
		}
	}
	if card.Last4 != "" && strings.Contains(raw, card.Last4) {
		t.Errorf("the receipt holds the card's last four digits: %s", raw)
	}

	// The webhook is sent receipts only: an approval is not posted to it.
	if err := chat.Post(ctx, ws, approvalchat.Approval{ID: "apr_b6865", Agent: "Payer", Amount: "$1.00", URL: economy.ApprovalURLBase + "apr_b6865",
		ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 {
		t.Errorf("an approval reached a webhook sent receipts only: %d posts", len(got))
	}
	failing = true
	mu.Unlock()

	// A webhook that keeps failing is logged without itself.
	charge("Render", 500)
	if _, err := b.store.NotifySpending(ctx, ws, nil, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "approval chat") {
		t.Errorf("a failing webhook was not logged: %s", logs.String())
	}
	for _, secret := range []string{"discordsecretb6865", "6865000000"} {
		if strings.Contains(logs.String(), secret) || strings.Contains(answers.String(), secret) {
			t.Errorf("the webhook's %q is in a log or an answer:\nlogs %s\nanswers %s", secret, logs.String(), answers.String())
		}
	}

	// The routes are still these three: none takes an action back from Slack, Teams or Discord.
	var routes []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	})
	sort.Strings(routes)
	if strings.Join(routes, ",") != "DELETE /v1/workspaces/{wsID}/approval-chat,GET /v1/workspaces/{wsID}/approval-chat,PUT /v1/workspaces/{wsID}/approval-chat" {
		t.Errorf("the approval chat routes = %v", routes)
	}
}

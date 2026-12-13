package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/approvalchat"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
)

// B68.77 — a test workspace with a saved Slack webhook gets an approval and a receipt kept, not sent: no request
// leaves Lens, and the synthetic-key route answers the exact bodies, newest last, without the webhook's URL. A
// workspace that is not a test one still posts to its webhook and has nothing to read; the route needs the key, and
// only the latest 100 posts are kept.
func TestB6877_SyntheticWorkspaceChatPostsAreKeptNotSent(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const testWS, realWS = "ws-b6877-test", "ws-b6877-real"
	const slackURL = "https://hooks.slack.com/services/T0B6877/B0B6877/slacksecretb6877"
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, cache_prefix, synthetic) VALUES ('ws-b6877-test', 'a', 'a', true), ('ws-b6877-real', 'b', 'b', false)`,
		`INSERT INTO subscriptions (workspace_id, stripe_subscription_id, stripe_customer_id, price_id, status, livemode, last_event_at, plan)
			VALUES ('ws-b6877-test', 'sub_b6877_test', 'cus_b6877_test', 'price_team', 'active', false, NOW(), 'team'),
			       ('ws-b6877-real', 'sub_b6877_real', 'cus_b6877_real', 'price_team', 'active', false, NOW(), 'team')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	// The fake Slack: every host dials it, so a request that left Lens is counted whatever its address.
	var sent atomic.Int32
	fake := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	t.Cleanup(fake.Close)
	roots := x509.NewCertPool()
	roots.AddCert(fake.Certificate())
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, fake.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"},
	}}
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{6}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	chat := approvalchat.New(pool, ring, client)
	yes := true
	for _, ws := range []string{testWS, realWS} {
		if _, err := chat.Put(ctx, ws, approvalchat.Slack, slackURL, approvalchat.Sends{Receipts: &yes}); err != nil {
			t.Fatal(err)
		}
	}
	approval := approvalchat.Approval{ID: "apr_b6877", Agent: "Payer", To: "Fly.io", Amount: "GBP 12.34", Reason: "deploy",
		URL: economy.ApprovalURLBase + "apr_b6877", ExpiresAt: time.Now().Add(time.Hour)}
	receipt := approvalchat.Receipt{EntryID: "ent_b6877", Agent: "Payer", To: "Fly.io", Amount: "GBP 12.34", URL: economy.ReceiptLinkBase + "agt_b6877"}

	// The test workspace: an approval and a receipt (read twice by the sweep) are kept and nothing is sent.
	if err := chat.Post(ctx, testWS, approval); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := chat.PostReceipt(ctx, testWS, receipt); err != nil {
			t.Fatal(err)
		}
	}
	if n := sent.Load(); n != 0 {
		t.Fatalf("%d requests left Lens for a test workspace, want 0", n)
	}

	r := chi.NewRouter()
	mountSyntheticApprovalChatRoute(r, "b6877-key", syntheticDeps{chatPosts: chat})
	get := func(r http.Handler, ws, key string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/synthetic/workspaces/"+ws+"/approval-chat/posts", nil)
		req.Header.Set(syntheticKeyHeader, key)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	code, body := get(r, testWS, "b6877-key")
	if code != http.StatusOK {
		t.Fatalf("GET posts = %d %s", code, body)
	}
	for _, secret := range []string{"slacksecretb6877", "hooks.slack.com", "T0B6877"} {
		if strings.Contains(body, secret) {
			t.Errorf("the answer holds the webhook's %q: %s", secret, body)
		}
	}
	var out struct {
		Posts []approvalchat.Capture `json:"posts"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Posts) != 2 {
		t.Fatalf("%d posts kept, want an approval and one receipt: %s", len(out.Posts), body)
	}
	for i, want := range []struct{ what, line, link string }{
		{"approval", "Payer wants to pay Fly.io GBP 12.34", economy.ApprovalURLBase + "apr_b6877"},
		{"receipt", "Payer paid Fly.io GBP 12.34", economy.ReceiptLinkBase + "agt_b6877"},
	} {
		p := out.Posts[i]
		if p.Kind != approvalchat.Slack || p.What != want.what || !strings.Contains(string(p.Body), want.line) ||
			!strings.Contains(string(p.Body), `"url":"`+want.link+`"`) || !strings.Contains(string(p.Body), `"blocks":`) {
			t.Errorf("post %d = %s %s %s, want the Slack %s naming %q and %s", i, p.Kind, p.What, p.Body, want.what, want.line, want.link)
		}
	}

	// A workspace that is not a test one still posts, and has nothing to read.
	if err := chat.Post(ctx, realWS, approval); err != nil {
		t.Fatal(err)
	}
	if n := sent.Load(); n != 1 {
		t.Errorf("%d posts reached the real workspace's webhook, want 1", n)
	}
	if code, body := get(r, realWS, "b6877-key"); code != http.StatusNotFound {
		t.Errorf("GET a real workspace's posts = %d %s, want 404", code, body)
	}

	// The key: a wrong one is refused, and without LENS_SYNTHETIC_KEY there is no route.
	if code, _ := get(r, testWS, "wrong"); code != http.StatusUnauthorized {
		t.Errorf("GET with a wrong key = %d, want 401", code)
	}
	unkeyed := chi.NewRouter()
	mountSyntheticApprovalChatRoute(unkeyed, "", syntheticDeps{chatPosts: chat})
	if code, _ := get(unkeyed, testWS, ""); code != http.StatusNotFound {
		t.Errorf("GET without LENS_SYNTHETIC_KEY = %d, want 404", code)
	}

	// Only the latest 100 are kept.
	for i := range 105 {
		a := approval
		a.ID = fmt.Sprintf("apr_b6877_%d", i)
		a.URL = economy.ApprovalURLBase + a.ID
		if err := chat.Post(ctx, testWS, a); err != nil {
			t.Fatal(err)
		}
	}
	var kept int
	var oldest string
	if err := pool.QueryRow(ctx, `SELECT count(*), min(body::text) FILTER (WHERE id = (SELECT min(id) FROM approval_chat_captures WHERE workspace_id = $1))
		FROM approval_chat_captures WHERE workspace_id = $1`, testWS).Scan(&kept, &oldest); err != nil {
		t.Fatal(err)
	}
	if kept != 100 || !strings.Contains(oldest, `apr_b6877_5"`) {
		t.Errorf("%d posts kept, the oldest %s; want the latest 100, from apr_b6877_5", kept, oldest)
	}
	if n := sent.Load(); n != 1 {
		t.Errorf("%d posts left Lens in all, want only the real workspace's 1", n)
	}
}

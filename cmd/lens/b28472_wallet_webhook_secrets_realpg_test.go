package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
)

// B28.472 — a wallet webhook's signing secret read straight from its row is not the secret: what is kept is sealed
// under the KEK, before and after a rotation, and every POST is still signed with the secrets the owner was shown. A row
// kept in plain text before this is sealed by the next send and still signs. Without the KEK an endpoint cannot be
// added at all.
func TestB28472_ASecretReadFromTheTableIsNotTheSecret(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28472"
	store, _ := b501Agents(t, pool, ws)
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{7}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}

	call := func(bank walletWebhooksBank, method, path, body string) (int, string) {
		t.Helper()
		r := chi.NewRouter()
		mountWalletWebhookRoutes(r, bank)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT,
			UserID: "owner", Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, out := call(store, http.MethodPost, "/v1/money/event-webhooks", `{"url": "https://hooks.example.com/no-kek"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("add without the KEK = %d %s, want 503", code, out)
	}
	store.SetWalletWebhookKeyring(ring)
	code, out := call(store, http.MethodPost, "/v1/money/event-webhooks", `{"url": "https://hooks.example.com/sealed"}`)
	var added economy.WalletWebhook
	if code != http.StatusCreated || json.Unmarshal([]byte(out), &added) != nil || !strings.HasPrefix(added.Secret, "whsec_") {
		t.Fatalf("add = %d %s", code, out)
	}
	stored := func(id string) string {
		t.Helper()
		var row string
		if err := pool.QueryRow(ctx, `SELECT row_to_json(h)::text FROM wallet_webhooks h WHERE id = $1`, id).Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	notKept := func(id string, secrets ...string) {
		t.Helper()
		row := stored(id)
		for _, s := range secrets {
			if strings.Contains(row, strings.TrimPrefix(s, "whsec_")) {
				t.Fatalf("the row of %s holds its signing secret: %s", id, row)
			}
		}
		if !strings.Contains(row, `"secret_sealed":{`) {
			t.Fatalf("the row of %s has no sealed secret: %s", id, row)
		}
	}
	notKept(added.ID, added.Secret)

	code, out = call(store, http.MethodPost, "/v1/money/event-webhooks/"+added.ID+"/rotate", "")
	var rotated economy.WalletWebhook
	if code != http.StatusOK || json.Unmarshal([]byte(out), &rotated) != nil || rotated.Secret == added.Secret {
		t.Fatalf("rotate = %d %s", code, out)
	}
	notKept(added.ID, added.Secret, rotated.Secret)

	// A row from before B28.472, its secret in plain text.
	legacySecret := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	if _, err := pool.Exec(ctx, `INSERT INTO wallet_webhooks (id, workspace_id, url, events, secret) VALUES ('wwh_legacy', $1,
		'https://hooks.example.com/legacy', '{}', $2)`, ws, legacySecret); err != nil {
		t.Fatal(err)
	}

	// An event to each, sent to a server of the owner's.
	type post struct {
		path string
		hdr  http.Header
		body []byte
	}
	var mu sync.Mutex
	var posts []post
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		posts = append(posts, post{req.URL.Path, req.Header.Clone(), body})
	}))
	defer srv.Close()
	if _, err := pool.Exec(ctx, `UPDATE wallet_webhooks SET url = $2 || '/' || split_part(url, '/', 4), created_at = now() - interval '1 hour'
		WHERE workspace_id = $1`, ws, srv.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO low_balance_alerts (id, workspace_id, agent_id, currency, hour_start, balance_minor, threshold_minor)
		VALUES ('lba_b28472', $1, 'agent', 'USD', date_trunc('hour', now()), 50, 100)`, ws); err != nil {
		t.Fatal(err)
	}
	if n, err := store.QueueWalletWebhookEvents(ctx, ws); err != nil || n != 2 {
		t.Fatalf("queued %d, %v; want one event to each endpoint", n, err)
	}
	if n, err := store.SendWalletWebhookEvents(ctx, ws, srv.Client(), time.Now()); err != nil || n != 2 {
		t.Fatalf("delivered %d, %v; want both", n, err)
	}
	sign := func(secret string, p post) string {
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(p.hdr.Get("webhook-id") + "." + p.hdr.Get("webhook-timestamp") + "."))
		mac.Write(p.body)
		return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	for _, p := range posts {
		want := sign(rotated.Secret, p) + " " + sign(added.Secret, p) // the new secret and, for a day, the old one
		if p.path == "/legacy" {
			want = sign(legacySecret, p)
		}
		if got := p.hdr.Get("webhook-signature"); got != want {
			t.Fatalf("POST to %s signed %q, want %q", p.path, got, want)
		}
	}
	notKept("wwh_legacy", legacySecret)
}

// B28.472 — the sweep queues each endpoint's events from the newest it already has: on a seeded history, a second
// sweep with nothing new reads none of the old rows, a new row is read alone, and a row that commits late, dated just
// before the newest one queued, is still queued once.
func TestB28472_ASecondSweepWithNothingNewReadsNoOldRow(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28472-sweep"
	store, _ := b501Agents(t, pool, ws)
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{8}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	store.SetWalletWebhookKeyring(ring)
	h, err := store.AddWalletWebhook(ctx, ws, "https://hooks.example.com/low", []string{economy.WalletEventLowBalance}, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wallet_webhooks SET created_at = now() - interval '1 day' WHERE id = $1`, h.ID); err != nil {
		t.Fatal(err)
	}
	const history = 500
	if _, err := pool.Exec(ctx, `INSERT INTO low_balance_alerts (id, workspace_id, agent_id, currency, hour_start, balance_minor,
		threshold_minor, created_at)
		SELECT 'lba_old_' || i, $1, 'agent', 'USD', date_trunc('hour', now()) - i * interval '1 hour', 50, 100,
			now() - interval '2 hours' - i * interval '1 minute'
		FROM generate_series(1, $2::int) AS i`, ws, history); err != nil {
		t.Fatal(err)
	}
	sweep := func(wantQueued, wantRead int, why string) {
		t.Helper()
		queued, read, err := store.QueueWalletWebhookEventsCounting(ctx, ws)
		if err != nil || queued != wantQueued || read != wantRead {
			t.Fatalf("%s: queued %d and read %d, %v; want %d and %d", why, queued, read, err, wantQueued, wantRead)
		}
	}
	sweep(history, history, "first sweep of the history")
	sweep(0, 0, "second sweep, nothing new")

	if _, err := pool.Exec(ctx, `INSERT INTO low_balance_alerts (id, workspace_id, agent_id, currency, hour_start, balance_minor,
		threshold_minor) VALUES ('lba_new', $1, 'agent', 'USD', date_trunc('hour', now()) + interval '1 hour', 50, 100)`, ws); err != nil {
		t.Fatal(err)
	}
	sweep(1, 1, "one new alert")
	// Committed after that sweep, but dated a minute before the newest queued.
	if _, err := pool.Exec(ctx, `INSERT INTO low_balance_alerts (id, workspace_id, agent_id, currency, hour_start, balance_minor,
		threshold_minor, created_at) VALUES ('lba_late', $1, 'agent', 'USD', date_trunc('hour', now()) + interval '2 hours', 50, 100,
		now() - interval '1 minute')`, ws); err != nil {
		t.Fatal(err)
	}
	sweep(1, 2, "a late commit within the overlap")
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM wallet_webhook_events WHERE webhook_id = $1`, h.ID).Scan(&n); err != nil || n != history+2 {
		t.Fatalf("%d events, %v; want each alert once", n, err)
	}
}

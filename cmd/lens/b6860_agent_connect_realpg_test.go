package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/issuerfake"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.60 — an agent built elsewhere shows a code holding its builder's signed connect request. The owner's phone reads
// it, is shown exactly what it asks for, and on the phone's signature over the challenge for it the agent is created
// once, with exactly the asked rules and its card. An unsigned, reused or expired code is refused, as is one asking for
// the owner's balance or other agents, whole. Another workspace sees nothing. Its builder takes its key once.
func TestB6860_AnAgentConnectsByItsSignedCodeOnceWithExactlyTheRulesItAskedFor(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-b6860", "ws-b6860-other"
	reg := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(reg)
	layer, err := money.NewRegistry(money.Config{Sandbox: money.NewSandbox(reg, "whsec_b6860"), Clearances: b468Cleared{}, Limits: store.MoneyLimits(),
		Audit: store, Ledger: moneyLedger{store}, Replays: money.NewReplayStore(pool),
		Switches: money.SwitchSet{{Capability: money.CapCards, Partner: issuerfake.Name}: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := layer.Register(issuerfake.New(store.AuthorizeCardCharge).Adapter()); err != nil {
		t.Fatal(err)
	}
	store.SetMoneyLayer(layer)
	r := chi.NewRouter()
	mountAgentConnectOwnerRoutes(r, store)
	mountAgentConnectPublicRoutes(r, store, store, tenant.NewStore(pool))
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))

	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, 'Scout''s owner', $1)`, ws); err != nil {
		t.Fatal(err)
	}
	// The owner's phone holds the workspace's key.
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation) VALUES ('dev-b6860', $1, 'test', $2, '')`,
		ws, spki); err != nil {
		t.Fatal(err)
	}

	call := func(as, method, path string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		if as != "" {
			req = req.WithContext(auth.WithAuthContext(req.Context(),
				&auth.AuthContext{WorkspaceID: as, AuthMethod: auth.MethodJWT, UserID: "owner-" + as, Scopes: []string{auth.ScopeKeys}}))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	builderPub, builder, _ := ed25519.GenerateKey(nil)
	// code is the builder's signed connect request; extra is merged into it, and signer signs it.
	code := func(asks []map[string]any, extra map[string]any, issued time.Time, signer ed25519.PrivateKey) string {
		t.Helper()
		req := map[string]any{"key": base64.RawURLEncoding.EncodeToString(builderPub), "name": "Scout", "built_by": "Acme Labs",
			"runs_on": "Claude", "asks": asks, "nonce": base64.RawURLEncoding.EncodeToString([]byte(issued.String())), "issued_at": issued}
		for k, v := range extra {
			req[k] = v
		}
		raw, _ := json.Marshal(req)
		return economy.AgentConnectCodePrefix + base64.RawURLEncoding.EncodeToString(raw) + "." +
			base64.RawURLEncoding.EncodeToString(ed25519.Sign(signer, economy.AgentConnectMessage(raw)))
	}
	asks := []map[string]any{{"kind": "account"}, {"kind": "card"}, {"kind": "pay", "currency": "USD", "up_to_minor": 5000}, {"kind": "read_chats"}}
	sign := func(challenge string) *passkey.Assertion {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return &passkey.Assertion{DeviceID: "dev-b6860", Challenge: challenge, Signature: base64.RawURLEncoding.EncodeToString(sig)}
	}
	agents := func(workspace string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_accounts WHERE workspace_id = $1`, workspace).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	base := "/v1/workspaces/" + ws + "/agent-connects"
	good := code(asks, nil, time.Now(), builder)

	// Unsigned — signed by a key other than the one it names — refused, as is one past its ten minutes.
	_, stranger, _ := ed25519.GenerateKey(nil)
	if c, out := call(ws, http.MethodPost, base+"/read", map[string]string{"code": code(asks, nil, time.Now(), stranger)}); c != http.StatusBadRequest {
		t.Fatalf("read an unsigned code = %d %v, want 400", c, out)
	}
	if c, out := call(ws, http.MethodPost, base+"/read", map[string]string{"code": code(asks, nil, time.Now().Add(-11*time.Minute), builder)}); c != http.StatusGone {
		t.Fatalf("read an expired code = %d %v, want 410", c, out)
	}
	// Asking for the owner's balance or other agents, as a kind or as any other field, is refused whole.
	for _, bad := range []string{
		code(append(asks, map[string]any{"kind": "balance"}), nil, time.Now(), builder),
		code(append(asks, map[string]any{"kind": "other_agents"}), nil, time.Now(), builder),
		code(asks, map[string]any{"other_agents": true}, time.Now(), builder),
	} {
		if c, out := call(ws, http.MethodPost, base+"/read", map[string]string{"code": bad}); c != http.StatusBadRequest {
			t.Fatalf("read a code asking for more = %d %v, want 400", c, out)
		}
		if c, out := call(ws, http.MethodPost, base, map[string]any{"code": bad, "assertion": sign("x")}); c != http.StatusBadRequest {
			t.Fatalf("connect a code asking for more = %d %v, want 400", c, out)
		}
	}

	// The builder asks for the key before it is connected: waiting.
	id := ""
	take := func(signer ed25519.PrivateKey) (int, map[string]any) {
		at := time.Now().UTC().Format(time.RFC3339)
		return call("", http.MethodPost, "/agent-connects/"+id+"/key", map[string]string{"at": at,
			"signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(signer, economy.AgentConnectKeyMessage(id, at)))})
	}

	// The phone reads exactly what it asks for, what it never gets, and what its builder will learn of the owner.
	c, view := call(ws, http.MethodPost, base+"/read", map[string]string{"code": good})
	if c != http.StatusOK || view["name"] != "Scout" || view["label"] != "AI agent" || view["built_by"] != "Acme Labs" || view["runs_on"] != "Claude" ||
		len(view["asks"].([]any)) != 4 || len(view["never_gets"].([]any)) != 3 || view["challenge"] == "" ||
		fmt.Sprint(view["builder_sees"]) != "[account_name]" {
		t.Fatalf("read = %d %v", c, view)
	}
	id = view["request"].(string)
	if c, out := take(builder); c != http.StatusNotFound || out["status"] != "waiting" {
		t.Fatalf("take the key before the connect = %d %v, want 404 waiting", c, out)
	}

	// Another workspace's owner sees nothing of it.
	if c, out := call(other, http.MethodPost, base+"/read", map[string]string{"code": good}); c != http.StatusNotFound {
		t.Fatalf("another workspace reads = %d %v, want 404", c, out)
	}
	if c, out := call(other, http.MethodPost, base, map[string]any{"code": good, "assertion": sign(view["challenge"].(string))}); c != http.StatusNotFound {
		t.Fatalf("another workspace connects = %d %v, want 404", c, out)
	}
	// Without the phone's signature nothing is created.
	if c, out := call(ws, http.MethodPost, base, map[string]any{"code": good}); c != http.StatusForbidden || agents(ws) != 0 {
		t.Fatalf("connect unsigned = %d %v with %d agents, want 403 and none", c, out, agents(ws))
	}

	// Signed: one agent, with exactly the asked rules and its card.
	c, got := call(ws, http.MethodPost, base, map[string]any{"code": good, "assertion": sign(view["challenge"].(string))})
	if c != http.StatusCreated || got["label"] != "AI agent" || got["built_by"] != "Acme Labs" || got["card"] == nil {
		t.Fatalf("connect = %d %v", c, got)
	}
	agentID := got["agent"].(map[string]any)["id"].(string)
	var name, owner, currency string
	var askAbove, perPayment int64
	if err := pool.QueryRow(ctx, `SELECT a.name, a.owner_user_id, r.currency, r.approval_above_minor, COALESCE(r.max_per_payment_minor, 0)
		FROM agent_accounts a JOIN agent_rules r ON r.agent_id = a.id WHERE a.id = $1 AND a.workspace_id = $2`, agentID, ws).
		Scan(&name, &owner, &currency, &askAbove, &perPayment); err != nil {
		t.Fatal(err)
	}
	if agents(ws) != 1 || name != "Scout" || owner != "owner-"+ws || currency != "USD" || askAbove != 5000 || perPayment != 0 {
		t.Fatalf("agents %d: %q of %q asks above %s %d (per payment %d), want one Scout of the owner asking above USD 5000", agents(ws), name, owner, currency, askAbove, perPayment)
	}
	var cardAgent, cardCurrency string
	var cardPer, cardDaily int64
	if err := pool.QueryRow(ctx, `SELECT agent_id, currency, per_payment_limit_minor, daily_limit_minor FROM money_reusable_cards WHERE workspace_id = $1`, ws).
		Scan(&cardAgent, &cardCurrency, &cardPer, &cardDaily); err != nil || cardAgent != agentID || cardCurrency != "USD" || cardPer != 5000 || cardDaily != 5000 {
		t.Fatalf("its card: %q %s %d/%d %v, want the agent's own USD card at 5000", cardAgent, cardCurrency, cardPer, cardDaily, err)
	}

	// A code works once.
	if c, out := call(ws, http.MethodPost, base+"/read", map[string]string{"code": good}); c != http.StatusGone {
		t.Fatalf("read a used code = %d %v, want 410", c, out)
	}
	if c, out := call(ws, http.MethodPost, base, map[string]any{"code": good, "assertion": sign(view["challenge"].(string))}); c != http.StatusGone || agents(ws) != 1 {
		t.Fatalf("connect a used code = %d %v with %d agents, want 410 and one", c, out, agents(ws))
	}
	// Another workspace does not see the agent.
	if c, out := call(other, http.MethodGet, "/v1/workspaces/"+other+"/agents/"+agentID+"/rules", nil); c != http.StatusNotFound {
		t.Fatalf("another workspace reads the agent's rules = %d %v, want 404", c, out)
	}

	// Its builder takes its key once, signed by the key that signed the code; no one else can.
	if c, out := take(stranger); c != http.StatusBadRequest {
		t.Fatalf("take the key signed by another key = %d %v, want 400", c, out)
	}
	c, key := take(builder)
	if c != http.StatusOK || key["agent_id"] != agentID || key["key"] == "" || key["connected_to"] != "Scout's owner" {
		t.Fatalf("take the key = %d %v", c, key)
	}
	var attached int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_account_keys WHERE agent_id = $1`, agentID).Scan(&attached); err != nil || attached != 1 {
		t.Fatalf("the agent has %d keys (%v), want 1", attached, err)
	}
	if c, out := take(builder); c != http.StatusGone {
		t.Fatalf("take the key again = %d %v, want 410", c, out)
	}
}

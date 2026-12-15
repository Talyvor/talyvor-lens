package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B41.209 — raising or removing an assistant's daily limit is signed, as a rule raise is. With a phone key on the
// workspace, a first limit and a lowering go through on the session alone; a raise or a removal unsigned is refused and
// the limit stays; a signature over another client's, currency's or amount's challenge is refused; a raise signed over
// its own challenge is kept, and so is a removal. An agent's key is 403; another workspace's session finds no such
// limit, 404, and changes nothing.
func TestB41209_RaisingOrRemovingAnAssistantLimitIsSigned(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other, claude, chatgpt = "ws-b41209", "ws-b41209-other", "mcp:tlv_oc_claude", "mcp:tlv_oc_chatgpt"
	store := economy.NewDualTokenStore(nil, pool, nil)
	r := chi.NewRouter()
	mountPaymentRequestRoutes(r, store)
	owner := func(workspace string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: workspace, AuthMethod: auth.MethodJWT, UserID: "ada", Scopes: []string{auth.ScopeKeys}}
	}
	call := func(who *auth.AuthContext, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	limit := func(client, currency string, n int64, a *passkey.Assertion) string {
		b, _ := json.Marshal(map[string]any{"client": client, "currency": currency, "per_day_minor": n, "assertion": a})
		return string(b)
	}
	put := func(who *auth.AuthContext, client, currency string, n int64, a *passkey.Assertion) (int, map[string]any) {
		return call(who, http.MethodPut, "/v1/money/assistant-limits", limit(client, currency, n, a))
	}
	kept := func(workspace, client, currency string) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT per_day_minor FROM assistant_limits WHERE workspace_id = $1 AND client = $2 AND currency = $3), 0)`,
			workspace, client, currency).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation) VALUES ('dev-b41209', $1, 'test', $2, '')`, ws, spki); err != nil {
		t.Fatal(err)
	}
	sign := func(client, currency string, n int64) *passkey.Assertion {
		t.Helper()
		code, out := call(owner(ws), http.MethodPost, "/v1/money/assistant-limits/challenge", limit(client, currency, n, nil))
		challenge, _ := out["challenge"].(string)
		if code != http.StatusOK || out["looser"] != true || challenge == "" {
			t.Fatalf("the challenge for %s %s %d = %d %v, want 200, looser, with a challenge", client, currency, n, code, out)
		}
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return &passkey.Assertion{DeviceID: "dev-b41209", Challenge: challenge, Signature: base64.RawURLEncoding.EncodeToString(sig)}
	}

	// A first limit, and a lowering, need no signature.
	for _, l := range []struct {
		client, currency string
		n                int64
	}{{claude, "GBP", 20000}, {claude, "USD", 20000}, {chatgpt, "GBP", 20000}, {claude, "GBP", 10000}} {
		if code, out := put(owner(ws), l.client, l.currency, l.n, nil); code != http.StatusOK {
			t.Fatalf("setting %s %s to %d unsigned = %d %v, want 200: a first limit or a lower one tightens", l.client, l.currency, l.n, code, out)
		}
	}

	// Unsigned, a raise and a removal are refused, and the limit stays.
	if code, out := put(owner(ws), claude, "GBP", 50000, nil); code != http.StatusForbidden {
		t.Fatalf("raising Claude's limit unsigned = %d %v, want 403", code, out)
	}
	if code, out := put(owner(ws), claude, "GBP", 0, nil); code != http.StatusForbidden {
		t.Fatalf("removing Claude's limit unsigned = %d %v, want 403", code, out)
	}
	if n := kept(ws, claude, "GBP"); n != 10000 {
		t.Fatalf("Claude's GBP limit = %d after two refusals, want 10000", n)
	}
	if code, out := call(owner(ws), http.MethodPost, "/v1/money/assistant-limits/challenge", limit(claude, "GBP", 5000, nil)); code != http.StatusOK || out["looser"] != false || out["challenge"] != nil {
		t.Fatalf("the challenge for a lowering = %d %v, want 200, not looser, no challenge", code, out)
	}

	// A signature over another client, currency or amount is refused.
	a := sign(claude, "GBP", 60000)
	for _, l := range []struct {
		client, currency string
		n                int64
	}{{chatgpt, "GBP", 60000}, {claude, "USD", 60000}, {claude, "GBP", 70000}, {claude, "GBP", 0}} {
		if code, out := put(owner(ws), l.client, l.currency, l.n, a); code != http.StatusForbidden {
			t.Fatalf("%s %s to %d signed over Claude GBP 60000 = %d %v, want 403", l.client, l.currency, l.n, code, out)
		}
	}
	if kept(ws, chatgpt, "GBP") != 20000 || kept(ws, claude, "USD") != 20000 || kept(ws, claude, "GBP") != 10000 {
		t.Fatal("a refused signature changed a limit")
	}

	// Signed over its own challenge, the raise is kept, once.
	if code, out := put(owner(ws), claude, "GBP", 60000, a); code != http.StatusOK {
		t.Fatalf("raising Claude's limit signed over its challenge = %d %v, want 200", code, out)
	}
	if n := kept(ws, claude, "GBP"); n != 60000 {
		t.Fatalf("Claude's GBP limit = %d after the signed raise, want 60000", n)
	}

	// An agent's own key may not change a limit or ask for its challenge.
	agent, err := store.CreateAgent(ctx, ws, "Bookkeeper", "ada")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_account_keys (scoped_key_id, agent_id) VALUES ('key_b41209', $1)`, agent.ID); err != nil {
		t.Fatal(err)
	}
	agentKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key_b41209", Scopes: []string{auth.ScopeProxy}}
	if code, out := put(agentKey, claude, "GBP", 90000, nil); code != http.StatusForbidden {
		t.Fatalf("an agent's key raising Claude's limit = %d %v, want 403", code, out)
	}
	if code, out := call(agentKey, http.MethodPost, "/v1/money/assistant-limits/challenge", limit(claude, "GBP", 90000, nil)); code != http.StatusForbidden {
		t.Fatalf("an agent's key asking for the challenge = %d %v, want 403", code, out)
	}

	// Another workspace's session finds no such limit to remove.
	if code, out := put(owner(other), claude, "GBP", 0, nil); code != http.StatusNotFound {
		t.Fatalf("another workspace removing Claude's limit = %d %v, want 404", code, out)
	}
	if code, out := call(owner(other), http.MethodPost, "/v1/money/assistant-limits/challenge", limit(claude, "GBP", 0, nil)); code != http.StatusNotFound {
		t.Fatalf("another workspace asking to remove Claude's limit = %d %v, want 404", code, out)
	}

	// Signed, the removal is kept.
	if code, out := put(owner(ws), claude, "GBP", 0, sign(claude, "GBP", 0)); code != http.StatusOK {
		t.Fatalf("removing Claude's limit signed = %d %v, want 200", code, out)
	}
	if n := kept(ws, claude, "GBP"); n != 0 {
		t.Fatalf("Claude's GBP limit = %d after the signed removal, want none", n)
	}
}

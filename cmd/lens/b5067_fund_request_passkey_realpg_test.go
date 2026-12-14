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

// B50.67 — once a workspace has a passkey, or approves on its phone only (its one key is the phone's), a signed-in
// session alone funds no agent from a fund request: approving with no signature, or with one over another request's
// challenge, is refused 403 and posts nothing. Signed over that request's own challenge, by the passkey or the phone, it
// funds the agent once. Checked on agent_postings, never on a status code alone.
func TestB5067_AFundRequestIsApprovedOnlyWithTheWorkspacesKey(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const rpID, origin = "app.talyvor.test", "https://app.talyvor.test"
	bank := economy.NewDualTokenStore(nil, pool, nil)
	bank.SetApprovalAuth(passkey.RelyingParty{ID: rpID, Origins: []string{origin}}, nil)
	r := chi.NewRouter()
	mountAgentFundRequestRoutes(r, bank)

	for _, c := range []struct {
		ws   string
		sign func(t *testing.T, ws string) func(challenge string) *passkey.Assertion
	}{
		{"ws-b5067-passkey", func(t *testing.T, ws string) func(string) *passkey.Assertion {
			return b5018Passkey(t, bank, ws, rpID, origin)
		}},
		{"ws-b5067-phone", func(t *testing.T, ws string) func(string) *passkey.Assertion {
			phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
			if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation) VALUES ($1, $2, 'test', $3, '')`,
				"dev-"+ws, ws, spki); err != nil {
				t.Fatal(err)
			}
			return func(challenge string) *passkey.Assertion {
				h := sha256.Sum256(devicekey.Message(challenge))
				sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
				return &passkey.Assertion{DeviceID: "dev-" + ws, Challenge: challenge, Signature: base64.RawURLEncoding.EncodeToString(sig)}
			}
		}},
	} {
		t.Run(c.ws, func(t *testing.T) {
			ws := c.ws
			if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, ws); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 100000000, 100000000)`, ws); err != nil {
				t.Fatal(err)
			}
			agent, err := bank.CreateAgent(ctx, ws, "researcher", "user-owner")
			if err != nil {
				t.Fatal(err)
			}
			sign := c.sign(t, ws)
			sdkKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-owner-sdk", Scopes: []string{auth.ScopeAdmin}}
			person := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
			call := func(as *auth.AuthContext, path, key, body string) (int, map[string]any, string) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				req = req.WithContext(auth.WithAuthContext(req.Context(), as))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				var out map[string]any
				_ = json.Unmarshal(w.Body.Bytes(), &out)
				return w.Code, out, w.Body.String()
			}
			postings := func() int {
				t.Helper()
				var n int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings WHERE workspace_id = $1 AND kind = 'fund'`, ws).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			file := func(key string) string {
				t.Helper()
				code, out, body := call(sdkKey, "/v1/workspaces/"+ws+"/agents/"+agent.ID+"/fund-requests", key, `{"amount_ulxc":5000000}`)
				if code != http.StatusCreated {
					t.Fatalf("filing a fund request = %d %s, want 201", code, body)
				}
				return "/v1/workspaces/" + ws + "/agents/fund-requests/" + out["id"].(string)
			}
			challenge := func(path string) string {
				t.Helper()
				code, out, body := call(person, path+"/challenge", "", "")
				if code != http.StatusOK {
					t.Fatalf("the fund request's challenge = %d %s, want 200", code, body)
				}
				return out["challenge"].(string)
			}
			this, other := file("sdk-fund-this"), file("sdk-fund-other")

			if code, _, body := call(person, this+"/approve", "", ""); code != http.StatusForbidden || postings() != 0 {
				t.Fatalf("a signed-in session approving with no signature = %d %s with %d postings, want 403 and none", code, body, postings())
			}
			signedOther := `{"assertion":` + jsonOf(sign(challenge(other))) + `}`
			if code, _, body := call(person, this+"/approve", "", signedOther); code != http.StatusForbidden || postings() != 0 {
				t.Fatalf("approving with a signature over another request = %d %s with %d postings, want 403 and none", code, body, postings())
			}
			if code, _, body := call(sdkKey, this+"/challenge", "", ""); code != http.StatusForbidden {
				t.Fatalf("the SDK's key asking for the challenge = %d %s, want 403: a key never decides", code, body)
			}
			signed := `{"assertion":` + jsonOf(sign(challenge(this))) + `}`
			if code, out, body := call(person, this+"/approve", "", signed); code != http.StatusOK || out["status"] != economy.FundRequestApproved || postings() != 2 {
				t.Fatalf("approving signed over its own challenge = %d %s with %d postings, want 200, approved, one fund entry (2 postings)", code, body, postings())
			}
			if code, _, body := call(person, this+"/approve", "", signed); code != http.StatusForbidden || postings() != 2 {
				t.Fatalf("the same signature again = %d %s with %d postings, want 403 and the one entry still", code, body, postings())
			}
		})
	}
}

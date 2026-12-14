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
	"github.com/talyvor/lens/internal/mcp"
	"github.com/talyvor/lens/internal/tenant"
)

// B28.319 — an agent asks, through MCP with its own key, for a higher daily limit with a reason. Nothing changes until a
// person approves it: the agent's key cannot, an unsigned approval cannot, and once the owner signs its challenge the
// daily limit of the rules in force is raised and nothing else. A declined request never applies.
func TestB28319_AnAgentAsksForAHigherDailyLimitAndAPersonApproves(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28319"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetDeviceKeys(devicekey.Verifier{AllowTest: true})
	a, err := store.CreateAgent(ctx, ws, "spender", "user-owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetAgentRules(ctx, ws, a.ID, economy.AgentRules{Currency: economy.CurrencyUSD, DailyLimitMinor: 500, MonthlyLimitMinor: 10_000}); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, a.ID, "key-b28319"); err != nil {
		t.Fatal(err)
	}
	mcpServer := mcp.New(pool, nil, nil, nil, nil, "test")
	mcpServer.SetAgentBank(store)
	r := chi.NewRouter()
	mountDeviceKeyRoutes(r, store)
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	r.Post("/mcp", mcpServer.HandleRPC)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	agent := &auth.AuthContext{WorkspaceID: ws, APIKeyID: "key-b28319"}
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
	ask := func(limit, reason string) (bool, string) {
		t.Helper()
		_, rpc := call(agent, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_request_limit",`+
			`"arguments":{"daily_limit_minor":`+limit+`,"reason":"`+reason+`"}}}`)
		res, _ := rpc["result"].(map[string]any)
		content, _ := res["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("agent_request_limit = %v", rpc)
		}
		refused, _ := res["isError"].(bool)
		return refused, content[0].(map[string]any)["text"].(string)
	}
	rules := func() economy.AgentRules {
		t.Helper()
		got, err := store.GetAgentRules(ctx, ws, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	b64 := base64.RawURLEncoding.EncodeToString
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	sign := func(challenge string) string {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return b64(sig)
	}
	_, ch := call(owner, http.MethodPost, "/v1/money/devices/challenge", "")
	regChallenge, _ := ch["challenge"].(string)
	code, dev := call(owner, http.MethodPost, "/v1/money/devices", jsonOf(map[string]string{"platform": "test", "name": "Ada's phone",
		"public_key": b64(spki), "challenge": regChallenge, "signature": sign(regChallenge), "attestation": ""}))
	if code != http.StatusCreated {
		t.Fatalf("register device = %d %v", code, dev)
	}
	proposals := "/v1/workspaces/" + ws + "/agents/" + a.ID + "/rules/proposals"

	// The agent asks; its request waits and changes nothing, and a second one waits behind it.
	refused, text := ask("2000", "a large batch of orders tonight")
	var filed economy.FiledRules
	if refused || json.Unmarshal([]byte(text), &filed) != nil || filed.Status != "pending" || filed.ID == "" || filed.FiledBy != "agent" ||
		jsonOf(filed.Changes) != `["Daily limit: was $5.00, now $20.00"]` || rules().DailyLimitMinor != 500 {
		t.Fatalf("agent_request_limit = %v %s, daily %d; want a pending request and 500 kept", refused, text, rules().DailyLimitMinor)
	}
	if refused, text := ask("3000", "and more"); !refused || !strings.Contains(text, "already waiting") {
		t.Fatalf("a second request = %v %s; want it refused while the first waits", refused, text)
	}
	// The person sees it with its reason.
	code, list := call(owner, http.MethodGet, "/v1/workspaces/"+ws+"/agents/rules-proposals", "")
	if code != http.StatusOK || jsonOf(list["proposals"]) == "[]" {
		t.Fatalf("rules-proposals = %d %v", code, list)
	}
	seen := list["proposals"].([]any)[0].(map[string]any)
	if seen["id"] != filed.ID || seen["agent_id"] != a.ID || seen["filed_by"] != "agent" || seen["daily_limit_minor"] != 2000.0 ||
		seen["currency"] != "USD" || seen["reason"] != "a large batch of orders tonight" {
		t.Fatalf("the waiting request = %v", seen)
	}
	// The agent's own key cannot approve it, nor can an unsigned approval.
	if code, out := call(agent, http.MethodPost, proposals+"/"+filed.ID+"/approve", `{}`); code != http.StatusForbidden || rules().DailyLimitMinor != 500 {
		t.Fatalf("the agent approves its own request = %d %v, daily %d; want 403 and 500 kept", code, out, rules().DailyLimitMinor)
	}
	if code, out := call(owner, http.MethodPost, proposals+"/"+filed.ID+"/approve", `{}`); code != http.StatusForbidden || rules().DailyLimitMinor != 500 {
		t.Fatalf("approve unsigned = %d %v, daily %d; want 403 and 500 kept", code, out, rules().DailyLimitMinor)
	}
	// The owner tightens another rule meanwhile; approving the request keeps it.
	tightened := rules()
	tightened.MonthlyLimitMinor = 8_000
	if _, err := store.SetAgentRules(ctx, ws, a.ID, tightened); err != nil {
		t.Fatal(err)
	}
	code, c := call(owner, http.MethodPost, proposals+"/"+filed.ID+"/challenge", "")
	if code != http.StatusOK || c["looser"] != true || jsonOf(c["changes"]) != `["Daily limit: was $5.00, now $20.00"]` {
		t.Fatalf("the request's challenge = %d %v, want looser with only the daily limit in words", code, c)
	}
	challenge := c["challenge"].(string)
	if code, out := call(owner, http.MethodPost, proposals+"/"+filed.ID+"/approve", jsonOf(map[string]any{"assertion": map[string]string{
		"device_id": dev["id"].(string), "challenge": challenge, "signature": sign(challenge)}})); code != http.StatusOK ||
		rules().DailyLimitMinor != 2000 || rules().MonthlyLimitMinor != 8_000 {
		t.Fatalf("approve signed = %d %v, rules %+v; want 200, daily 2000 and monthly 8000 kept", code, out, rules())
	}
	_, rpc := call(agent, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_balance","arguments":{}}}`)
	if !strings.Contains(jsonOf(rpc), `\"daily_limit_minor\":2000`) {
		t.Fatalf("agent_balance after approval = %v, want daily_limit_minor 2000", rpc)
	}
	// A declined request never applies, and the agent may ask again.
	refused, text = ask("5000", "a second batch")
	if refused || json.Unmarshal([]byte(text), &filed) != nil {
		t.Fatalf("agent_request_limit = %v %s", refused, text)
	}
	if code, out := call(owner, http.MethodPost, proposals+"/"+filed.ID+"/decline", ""); code != http.StatusOK || rules().DailyLimitMinor != 2000 {
		t.Fatalf("decline = %d %v, daily %d; want 200 and 2000 kept", code, out, rules().DailyLimitMinor)
	}
	if code, out := call(owner, http.MethodPost, proposals+"/"+filed.ID+"/approve", `{}`); code != http.StatusNotFound || rules().DailyLimitMinor != 2000 {
		t.Fatalf("approve a declined request = %d %v, daily %d; want 404 and 2000 kept", code, out, rules().DailyLimitMinor)
	}
	if refused, text := ask("5000", "a second batch, again"); refused {
		t.Fatalf("asking again after a decline = %s", text)
	}
}

// B28.319 — another workspace's owner never lists, opens, approves or declines an agent's request for a higher limit.
// Mounted behind workspaceIsolationMiddleware as main.go mounts it: B's owner signed in to B is refused A's paths, and
// through B's own paths A's request is not there. A's request stays pending and A's rules are unchanged.
func TestB28319_AnotherWorkspaceNeverSeesOrDecidesALimitRequest(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const wsA, wsB = "ws-b28319-a", "ws-b28319-b"
	store := economy.NewDualTokenStore(nil, pool, nil)
	agents, requests := map[string]string{}, map[string]string{}
	for _, ws := range []string{wsA, wsB} {
		a, err := store.CreateAgent(ctx, ws, "spender", "user-owner-"+ws)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetAgentRules(ctx, ws, a.ID, economy.AgentRules{Currency: economy.CurrencyUSD, DailyLimitMinor: 500, MonthlyLimitMinor: 10_000}); err != nil {
			t.Fatal(err)
		}
		f, err := store.RequestAgentDailyLimit(ctx, ws, a.ID, 2000, "a large batch of orders tonight")
		if err != nil {
			t.Fatal(err)
		}
		agents[ws], requests[ws] = a.ID, f.ID
	}
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
	})
	personB := &auth.AuthContext{WorkspaceID: wsB, AuthMethod: auth.MethodJWT, UserID: "user-owner-" + wsB, Scopes: []string{auth.ScopeKeys}}
	call := func(method, path string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req = req.WithContext(auth.WithAuthContext(req.Context(), personB))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	onA := "/v1/workspaces/" + wsA + "/agents/" + agents[wsA] + "/rules/proposals/" + requests[wsA]
	onB := "/v1/workspaces/" + wsB + "/agents/" + agents[wsA] + "/rules/proposals/" + requests[wsA]
	for _, path := range []string{"/v1/workspaces/" + wsA + "/agents/rules-proposals", "/v1/workspaces/" + wsA + "/agents/rules-proposals?agent_id=" + agents[wsA]} {
		if code, body := call(http.MethodGet, path); code != http.StatusForbidden {
			t.Fatalf("B's owner, signed in to B, lists %s = %d %s, want 403", path, code, body)
		}
	}
	for _, step := range []string{"/challenge", "/approve", "/decline"} {
		if code, body := call(http.MethodPost, onA+step); code != http.StatusForbidden {
			t.Fatalf("B's owner, signed in to B, POST %s = %d %s, want 403", onA+step, code, body)
		}
		if code, body := call(http.MethodPost, onB+step); code != http.StatusNotFound {
			t.Fatalf("B's owner POST A's request through B's path %s = %d %s, want 404", onB+step, code, body)
		}
	}
	// Through B's own listing B sees its own request and never A's.
	for _, path := range []string{"/v1/workspaces/" + wsB + "/agents/rules-proposals", "/v1/workspaces/" + wsB + "/agents/rules-proposals?agent_id=" + agents[wsA]} {
		code, body := call(http.MethodGet, path)
		if code != http.StatusOK || strings.Contains(body, requests[wsA]) || strings.Contains(body, agents[wsA]) {
			t.Fatalf("B's owner lists %s = %d %s, want 200 without A's request", path, code, body)
		}
	}
	if _, body := call(http.MethodGet, "/v1/workspaces/"+wsB+"/agents/rules-proposals"); !strings.Contains(body, requests[wsB]) {
		t.Fatalf("B's own listing = %s, want B's own request in it", body)
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM agent_rules_proposals WHERE id = $1`, requests[wsA]).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("A's request after B's attempts = %q %v, want still pending", status, err)
	}
	rulesA, err := store.GetAgentRules(ctx, wsA, agents[wsA])
	if err != nil || rulesA.DailyLimitMinor != 500 || rulesA.MonthlyLimitMinor != 10_000 {
		t.Fatalf("A's rules after B's attempts = %+v %v, want daily 500 and monthly 10000 unchanged", rulesA, err)
	}
}

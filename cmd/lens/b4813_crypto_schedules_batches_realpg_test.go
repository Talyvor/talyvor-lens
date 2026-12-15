package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/coinbase/cdpfake"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/tenant"
)

// B48.13 — scheduled, recurring and batch sends from an agent's crypto wallet, through the app's own routes, against
// fakeChain's node and bundler. A weekly order the owner signed pays on its day inside the agent's spend permission —
// its first tick to a new address once the owner approves it, the next on its own, each tick once however often the
// engine runs — and a tick outside the permission waits for the owner instead of paying, and the owner's yes does not
// let it past the permission. A batch of five, signed once, pays five times, once each, however often it is asked
// again; a batch with a bad address fails that line alone. Every check is on the operations the bundler took and the
// rows kept.
func TestB4813_CryptoStandingOrdersAndBatches(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, rpID, origin = "ws-b4813", "app.talyvor.com", "https://app.talyvor.com"
	store := economy.NewDualTokenStore(nil, pool, nil)
	reg := partners.NewRegistry(nil)
	store.SetAccountPartners(reg)
	store.SetScreener(screening.NewScreener(pool, reg))
	layer, err := money.NewRegistry(money.Config{Sandbox: money.NewSandbox(reg, "whsec_b4813"), Clearances: store, Limits: store.MoneyLimits(),
		Audit: store, Ledger: moneyLedger{store}, Replays: money.NewReplayStore(pool)})
	if err != nil {
		t.Fatal(err)
	}
	store.SetMoneyLayer(layer)
	store.SetApprovalAuth(passkey.RelyingParty{ID: rpID, Origins: []string{origin}}, nil)
	store.SetSmartAccounts(cdpfake.New(t).Signers(t), "coinbase", smartaccount.CoinbaseV11)
	const usdc = "0x036CbD53842c5426634e7929541eC2318f3dCF7e"
	const shop = "0x000000000000000000000000000000000000b0b0"
	chain := &fakeChain{t: t, chainID: 84532}
	url := chain.serve()
	store.SetCryptoSendNetworks([]economy.CryptoSendNetwork{{Name: "base-sepolia", USDC: usdc, Funding: economy.FundingTest,
		Explorer: "https://sepolia.basescan.org", ArrivalSeconds: 6, Chain: smartaccount.Chain{ID: chain.chainID, RPCURL: url, BundlerURL: url}}})

	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	mountAgentCryptoSendRoutes(r, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	sign := b5018Passkey(t, store, ws, rpID, origin)
	do := func(method, path, key, body string, out any) int {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("%s %s: %v in %s", method, path, err, w.Body.String())
			}
		}
		return w.Code
	}
	// signed posts body to path with the owner's passkey assertion over path's own …/challenge, as the app does.
	signed := func(path, key, body string, out any) int {
		t.Helper()
		var ch struct{ Challenge string }
		if code := do(http.MethodPost, path+"/challenge", key, body, &ch); code != http.StatusOK {
			t.Fatalf("challenge for %s = %d", path, code)
		}
		var in map[string]any
		if err := json.Unmarshal([]byte(body), &in); err != nil {
			t.Fatal(err)
		}
		in["assertion"] = sign(ch.Challenge)
		b, _ := json.Marshal(in)
		return do(http.MethodPost, path, key, string(b), out)
	}

	keys, err := store.ListPasskeys(ctx, ws)
	if err != nil || len(keys) != 1 {
		t.Fatalf("passkeys = %v %v", keys, err)
	}
	var agent economy.Agent
	if code := do(http.MethodPost, "/v1/workspaces/"+ws+"/agents", "", `{"name":"Payer","wallet_kind":"crypto"}`, &agent); code != http.StatusCreated {
		t.Fatalf("create agent = %d", code)
	}
	base := "/v1/workspaces/" + ws + "/agents/" + agent.ID
	owners := `"credential_id":"` + keys[0].CredentialID + `"`
	var ch struct{ Challenge string }
	if code := do(http.MethodPost, base+"/smart-account/challenge", "", "{"+owners+"}", &ch); code != http.StatusOK {
		t.Fatalf("smart account challenge = %d", code)
	}
	if code := do(http.MethodPost, base+"/smart-account", "", "{"+owners+`,"assertion":`+jsonOf(sign(ch.Challenge))+"}", nil); code != http.StatusOK {
		t.Fatalf("smart account = %d", code)
	}
	var perm struct{ Canonical, Challenge string }
	if code := do(http.MethodPost, base+"/spend-permission/prepare", "", `{"tokens":[{"token":"`+usdc+`","allowance":100000000,"period":"day",
		"per_payment":25000000}],"expires":"`+time.Now().Add(time.Hour).Format(time.RFC3339)+`"}`, &perm); code != http.StatusOK {
		t.Fatalf("prepare = %d", code)
	}
	b, _ := json.Marshal(map[string]any{"canonical": perm.Canonical, "assertion": sign(perm.Challenge)})
	if code := do(http.MethodPut, base+"/spend-permission", "", string(b), nil); code != http.StatusOK {
		t.Fatalf("sign the permission = %d", code)
	}

	paid := func(want int) []smartaccount.Payment {
		t.Helper()
		p := chain.payments()
		var uses int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_spend_permission_uses WHERE agent_id = $1`, agent.ID).Scan(&uses); err != nil {
			t.Fatal(err)
		}
		if len(p) != want || uses != want {
			t.Fatalf("the bundler took %d operations and the allowance counts %d payments, want %d: %+v", len(p), uses, want, p)
		}
		return p
	}
	paidTo := func(p smartaccount.Payment, to string, amount int64) {
		t.Helper()
		if !strings.EqualFold(p.To, to) || p.Amount.Int64() != amount || !strings.EqualFold(p.Token, usdc) {
			t.Fatalf("operation = %+v, want %d of USDC to %s", p, amount, to)
		}
	}
	lastRun := func(scheduleID string) economy.AgentScheduleRun {
		t.Helper()
		runs, err := store.ListAgentScheduleRuns(ctx, ws, scheduleID)
		if err != nil || len(runs) == 0 {
			t.Fatalf("runs of %s = %+v %v", scheduleID, runs, err)
		}
		return runs[0]
	}
	run := func(at time.Time) {
		t.Helper()
		if _, err := store.RunAgentSchedules(ctx, at); err != nil {
			t.Fatalf("run schedules at %s: %v", at, err)
		}
	}

	// 1. A weekly order of 10 USDC to a new address, signed by the owner.
	t0 := time.Now().UTC().Truncate(time.Second)
	var weekly economy.AgentSchedule
	if code := signed(base+"/schedules", "weekly-shop", fmt.Sprintf(`{"to_crypto":%q,"network":"base-sepolia","amount_minor":10000000,
		"every":"week","first_run_at":%q}`, strings.ToLower(shop), t0.Format(time.RFC3339)), &weekly); code != http.StatusCreated ||
		weekly.CryptoAddress != smartaccount.Checksum(shop) || weekly.Network != "base-sepolia" || weekly.AmountMinor != 10_000_000 {
		t.Fatalf("create the weekly order = %d %+v", code, weekly)
	}

	// The agent's own key cannot make a send under a tick's key ahead of the tick, so the tick pays what was signed.
	if _, err := store.SendAgentCrypto(ctx, ws, agent.ID, "agent:"+agent.ID, false, "schedule:"+weekly.ID+":"+t0.Format(time.RFC3339),
		economy.CryptoSendRequest{To: shop, Network: "base-sepolia", Token: "USDC", AmountMinor: 1}); !errors.Is(err, economy.ErrCryptoSend) {
		t.Fatalf("a send under a tick's key = %v, want refused", err)
	}

	// Its first tick goes to an address the workspace never paid: it waits for the owner, and nothing moves.
	run(t0)
	first := lastRun(weekly.ID)
	if first.Outcome != "awaiting_approval" || first.PaymentID == "" {
		t.Fatalf("first tick = %+v, want awaiting_approval with its send", first)
	}
	paid(0)
	var approved economy.CryptoSend
	if code := signed(base+"/crypto-sends/"+first.PaymentID+"/approve", "", `{}`, &approved); code != http.StatusOK ||
		approved.Status != "landed" || approved.ScheduleID != weekly.ID {
		t.Fatalf("the owner approves the first tick = %d %+v", code, approved)
	}
	paidTo(paid(1)[0], shop, 10_000_000)
	run(t0) // the tick has run: nothing more is due
	paid(1)

	// A week later it pays on its own, inside the permission — once, however often the engine runs.
	run(t0.AddDate(0, 0, 7))
	run(t0.AddDate(0, 0, 7))
	second := lastRun(weekly.ID)
	if second.Outcome != "paid" || second.Detail != "landed" || second.PaymentID == first.PaymentID {
		t.Fatalf("second tick = %+v, want paid and landed", second)
	}
	paidTo(paid(2)[1], shop, 10_000_000)

	// 2. An order above the permission's 25 USDC a payment: its tick asks the owner, and pays nothing.
	t1 := t0.AddDate(0, 0, 7).Add(time.Hour)
	var big economy.AgentSchedule
	if code := signed(base+"/schedules", "weekly-big", fmt.Sprintf(`{"to_crypto":%q,"network":"base-sepolia","amount_minor":30000000,
		"every":"week","first_run_at":%q}`, shop, t1.Format(time.RFC3339)), &big); code != http.StatusCreated {
		t.Fatalf("create the big order = %d %+v", code, big)
	}
	run(t1)
	asked := lastRun(big.ID)
	if asked.Outcome != "awaiting_approval" || !strings.Contains(asked.Detail, "outside the agent's spend permission") {
		t.Fatalf("a tick over the permission = %+v, want it to ask the owner", asked)
	}
	var waiting economy.CryptoSend
	if code := do(http.MethodGet, base+"/crypto-sends/"+asked.PaymentID, "", "", &waiting); code != http.StatusAccepted ||
		waiting.Status != "awaiting_owner" || !waiting.OutsidePermission || waiting.NewAddress {
		t.Fatalf("the asked tick's send = %d %+v", code, waiting)
	}
	paid(2)
	// The owner's yes asks the gate again; the permission still does not allow it, so it is refused and moves nothing.
	var refused economy.CryptoSend
	if code := signed(base+"/crypto-sends/"+asked.PaymentID+"/approve", "", `{}`, &refused); code != http.StatusForbidden || refused.Status != "refused" {
		t.Fatalf("the owner's yes outside the permission = %d %+v", code, refused)
	}
	paid(2)

	// 3. A batch of five, signed once: five payments, once each, however often it is asked again.
	addr := func(i int) string { return fmt.Sprintf("0x00000000000000000000000000000000000b48%02d", 13+i) }
	var lines []string
	for i := range 5 {
		lines = append(lines, fmt.Sprintf(`{"to":%q,"amount_minor":%d}`, addr(i), 1_000_000+i))
	}
	five := `{"network":"base-sepolia","token":"USDC","lines":[` + strings.Join(lines, ",") + `]}`
	var batch economy.CryptoBatch
	if code := signed(base+"/crypto-batches", "batch-five", five, &batch); code != http.StatusOK || len(batch.Lines) != 5 {
		t.Fatalf("batch of five = %d %+v", code, batch)
	}
	for _, l := range batch.Lines {
		if l.Status != "landed" || l.Send == nil || l.Send.BatchID != batch.ID {
			t.Fatalf("line %d = %+v, want landed", l.Line, l)
		}
	}
	for i, p := range paid(7)[2:] {
		paidTo(p, addr(i), int64(1_000_000+i))
	}
	for range 2 {
		var again economy.CryptoBatch
		if code := signed(base+"/crypto-batches", "batch-five", five, &again); code != http.StatusOK || again.ID != batch.ID ||
			again.Lines[4].Send == nil || again.Lines[4].Send.ID != batch.Lines[4].Send.ID {
			t.Fatalf("the batch asked again = %d %+v", code, again)
		}
	}
	paid(7)
	if code := signed(base+"/crypto-batches", "batch-five", strings.Replace(five, "1000004", "1000005", 1), nil); code != http.StatusConflict {
		t.Fatalf("its key used for other lines = %d, want 409", code)
	}
	paid(7)

	// 4. A bad address fails only its own line.
	mixed := fmt.Sprintf(`{"network":"base-sepolia","token":"USDC","lines":[{"to":%q,"amount_minor":2000000},{"to":"0xnot-an-address","amount_minor":2000000},
		{"to":%q,"amount_minor":3000000}]}`, addr(0), addr(1))
	var m economy.CryptoBatch
	if code := signed(base+"/crypto-batches", "batch-mixed", mixed, &m); code != http.StatusOK || len(m.Lines) != 3 ||
		m.Lines[0].Status != "landed" || m.Lines[1].Status != "failed" || m.Lines[1].Send != nil || m.Lines[1].Reason == "" ||
		m.Lines[2].Status != "landed" {
		t.Fatalf("a batch with a bad address = %d %+v", code, m)
	}
	p := paid(9)
	paidTo(p[7], addr(0), 2_000_000)
	paidTo(p[8], addr(1), 3_000_000)
	var read economy.CryptoBatch
	if code := do(http.MethodGet, base+"/crypto-batches/"+m.ID, "", "", &read); code != http.StatusOK || len(read.Lines) != 3 ||
		read.Lines[1].Status != "failed" || read.Lines[2].Status != "landed" {
		t.Fatalf("the batch read again = %d %+v", code, read)
	}
	paid(9)
}

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B17.608 — the card-merchant-categories scenario, on the lists the nightly screens against: one approval issues an
// agent a one-time card at Tesco (close to TEACO only as a short respelling, so issued on an open case, B30.155) and one
// at bet365, each up to £20.00, and then the owner blocks gambling in the agent's rules. The charge at bet365 (7995) is
// declined and posts nothing; the charge at Tesco (5411) on the other card is approved, not a 500, one card_charge giving
// back the £5.00 it did not spend. Once an operator refuses the open case of its card at Shell (close to SHELLEST), that
// card's charge is declined and posts nothing.
func TestB17608_AGamblingBlockDeclinesBet365AndPaysTesco(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, syntheticKey = "ws-b17608", "b17608-synthetic-key"
	lists := b30155Lists(t, pool)
	b := newB468Payer(t, pool, ws, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(store *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			reg.UseScreeningList(lists)
			return sandboxMoneyLayer(t, pool, store, reg)
		})
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic) VALUES ($1, $1, $1, true)`, ws); err != nil {
		t.Fatal(err)
	}
	batch, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: b.acct.AgentID, Purpose: "Shopping", Currency: "GBP", IdempotencyKey: "shopping",
		Cards: []economy.MoneyCard{{Merchant: "Tesco", CapMinor: 2000}, {Merchant: "bet365", CapMinor: 2000}, {Merchant: "Shell", CapMinor: 2000}}})
	if err != nil {
		t.Fatal(err)
	}
	if batch, err = b.store.ApproveCardBatch(ctx, ws, batch.ID, "owner"); err != nil || batch.Status != economy.CardBatchIssued {
		t.Fatalf("approve = %+v %v, want the three cards issued", batch, err)
	}
	if _, err := b.store.SetAgentRules(ctx, ws, b.acct.AgentID, economy.AgentRules{Timezone: "UTC", BlockedMerchantCategories: []string{"gambling"}}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountSyntheticDueRoutes(r, syntheticKey, syntheticDeps{audit: pool, due: syntheticDueDeps{db: pool, moneyCards: b.store}})
	charge := func(card economy.MoneyCard) (int, bool, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/synthetic/workspaces/"+ws+"/money/cards/"+card.ID+"/charge",
			strings.NewReader(`{"merchant": "`+card.Merchant+`", "amount_minor": 1500}`))
		req.Header.Set(syntheticKeyHeader, syntheticKey)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out struct {
			Approved bool   `json:"approved"`
			Reason   string `json:"reason"`
			Error    string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Approved, out.Reason + out.Error
	}

	if code, ok, reason := charge(batch.Cards[1]); code != http.StatusOK || ok || !strings.Contains(reason, "outside the agent's merchants and categories") {
		t.Fatalf("the bet365 charge = %d %v %q, want 200 declined as outside the agent's merchants and categories", code, ok, reason)
	}
	if got, want := b4610Postings(t, pool, ws), "card_hold agent -6000; card_hold hold 6000"; got != want {
		t.Fatalf("after the bet365 charge the cards posted %q, want %q: nothing for it", got, want)
	}
	if code, ok, reason := charge(batch.Cards[0]); code != http.StatusOK || !ok {
		t.Fatalf("the Tesco charge = %d %v %q, want 200 approved while only gambling is blocked", code, ok, reason)
	}
	if got, want := b4610Postings(t, pool, ws), "card_hold agent -6000; card_hold hold 6000; card_charge hold -2000; card_charge partner 1500; card_charge agent 500"; got != want {
		t.Fatalf("the cards posted %q, want %q: one card_charge for Tesco, giving back £5.00", got, want)
	}

	var refused string
	if err := pool.QueryRow(ctx, `SELECT id FROM compliance_cases WHERE workspace_id = $1 AND subject_id = $2`, ws, "card_issue:"+batch.Cards[2].ID).
		Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if _, err := screening.NewScreener(pool, b30155Registry(lists)).Decide(ctx, refused, false, "operator", "it is the listed entity"); err != nil {
		t.Fatal(err)
	}
	if code, ok, reason := charge(batch.Cards[2]); code != http.StatusOK || ok || !strings.Contains(reason, "screening") {
		t.Fatalf("a charge on a card whose case an operator refused = %d %v %q, want 200 declined on its screening", code, ok, reason)
	}
	if got, want := b4610Postings(t, pool, ws), "card_hold agent -6000; card_hold hold 6000; card_charge hold -2000; card_charge partner 1500; card_charge agent 500"; got != want {
		t.Fatalf("the refused card's charge posted: %q, want %q", got, want)
	}
}

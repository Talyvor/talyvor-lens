package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/issuerfake"
	"github.com/talyvor/lens/internal/partners"
)

// B17.444 — the nightly `coach-week` week, on Lens's own routes: an agent's GBP account with a £50.00 monthly
// eating-out budget; two batches of single-use cards, each approved once and charged by the synthetic issuer at its
// merchant (Tesco, Pret A Manger and TfL Travel; then Pret A Manger, Tesco for the same amount and Marriott Lisbon).
// Each payment lands in its category; the alerts read twice hold one 50% and one 80% at £42.00 and none at 100%; the
// second Tesco is a duplicate and Lisbon a new country, the first Tesco neither; every Coach sentence passes the
// scenario's validator; and a loan question gets StepChange, National Debtline and MoneyHelper with no product.
// (The scenario funds the account by a card-paid invoice; that step's failure of 11 Nov was B17.438's, fixed in #1158.)
func TestB17444_CoachWeek(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, syntheticKey = "ws-b17444", "b17444-synthetic-key"
	b := newB468Payer(t, pool, ws, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(store *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			layer, err := money.NewRegistry(money.Config{Sandbox: money.NewSandbox(reg, "whsec_b17444"), Clearances: b468Cleared{}, Limits: store.MoneyLimits(),
				Audit: store, Ledger: moneyLedger{store}, Replays: money.NewReplayStore(pool),
				Switches: money.SwitchSet{{Capability: money.CapCards, Partner: issuerfake.Name}: true}})
			if err != nil {
				t.Fatal(err)
			}
			if err := layer.Register(issuerfake.New(store.AuthorizeCardCharge).Adapter()); err != nil {
				t.Fatal(err)
			}
			return layer
		})
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic) VALUES ($1, $1, $1, true)`, ws); err != nil {
		t.Fatal(err)
	}
	agentID := b.acct.AgentID

	r := chi.NewRouter()
	mountMoneyBudgetRoutes(r, b.store)
	mountMoneySpendingRoutes(r, b.store)
	mountMoneyCoachRoutes(r, b.store, nil, "")
	mountSyntheticDueRoutes(r, syntheticKey, syntheticDeps{audit: pool, due: syntheticDueDeps{db: pool, moneyCards: b.store}})
	call := func(method, path, body string, out any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if strings.HasPrefix(path, "/v1/synthetic/") {
			req.Header.Set(syntheticKeyHeader, syntheticKey)
		} else {
			req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT,
				UserID: "owner", Scopes: []string{auth.ScopeKeys}}))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if err := json.Unmarshal(w.Body.Bytes(), out); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body.String())
		}
	}

	var budget economy.SpendBudget
	call(http.MethodPut, "/v1/money/budgets", `{"agent_id": "`+agentID+`", "category": "eating_out", "period": "month", "amount_minor": 5000,
		"currency": "GBP", "timezone": "UTC"}`, &budget)

	type card struct {
		merchant, category string
		minor              int64
	}
	week := [][]card{
		{{"Tesco", economy.SpendGroceries, 2400}, {"Pret A Manger", economy.SpendEatingOut, 3000}, {"TfL Travel", economy.SpendTransport, 840}},
		{{"Pret A Manger", economy.SpendEatingOut, 1200}, {"Tesco", economy.SpendGroceries, 2400}, {"Marriott Lisbon", economy.SpendTravel, 9000}},
	}
	var charged []card
	for n, batch := range week {
		cards := make([]economy.MoneyCard, len(batch))
		for i, c := range batch {
			cards[i] = economy.MoneyCard{Merchant: c.merchant, CapMinor: c.minor}
		}
		asked, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: agentID, Currency: "GBP", IdempotencyKey: fmt.Sprint("coach-week-", n), Cards: cards})
		if err != nil {
			t.Fatal(err)
		}
		approved, err := b.store.ApproveCardBatch(ctx, ws, asked.ID, "owner")
		if err != nil {
			t.Fatal(err)
		}
		for i, c := range batch {
			var got struct{ Approved bool }
			call(http.MethodPost, "/v1/synthetic/workspaces/"+ws+"/money/cards/"+approved.Cards[i].ID+"/charge",
				fmt.Sprintf(`{"merchant": %q, "amount_minor": %d}`, c.merchant, c.minor), &got)
			if !got.Approved {
				t.Fatalf("the charge of %d at %s was declined", c.minor, c.merchant)
			}
			charged = append(charged, c)
		}
	}

	// Each payment in its category, oldest first.
	var spending economy.Spending
	call(http.MethodGet, "/v1/money/spending", "", &spending)
	var paid []economy.SpendPayment
	for _, p := range spending.Payments {
		if p.AgentID == agentID {
			paid = append(paid, p)
		}
	}
	slices.Reverse(paid)
	if len(paid) != len(charged) {
		t.Fatalf("spending lists %d of the agent's payments, want %d: %+v", len(paid), len(charged), paid)
	}
	for i, c := range charged {
		if p := paid[i]; p.Merchant != c.merchant || p.AmountMinor != c.minor || p.Category != c.category {
			t.Errorf("payment %d = %s %d %s (MCC %s, %s), want %s %d %s", i, p.Merchant, p.AmountMinor, p.Category, p.MCC, p.Country, c.merchant, c.minor, c.category)
		}
	}

	// £42.00 of £50.00: one 50% and one 80% alert, none at 100%, still so when read again.
	for _, read := range []string{"first", "second"} {
		var alerts struct{ Alerts []economy.SpendAlert }
		call(http.MethodGet, "/v1/money/budgets/alerts", "", &alerts)
		at := map[int][]int64{}
		for _, a := range alerts.Alerts {
			if a.Kind == "budget" && a.Subject == budget.ID {
				at[a.Percent] = append(at[a.Percent], a.SpentMinor)
			}
		}
		if len(at[50]) != 1 || !slices.Equal(at[80], []int64{4200}) || len(at[100]) != 0 {
			t.Fatalf("the budget's alerts, read a %s time = %v, want one at 50%%, one at 80%% at 4200 spent, none at 100%%", read, at)
		}
	}

	// The second Tesco is a duplicate and Lisbon a new country; the first Tesco is neither.
	var unusual struct{ Findings []economy.SpendFinding }
	call(http.MethodGet, "/v1/money/spending/unusual", "", &unusual)
	rules := func(i int) (out []string) {
		for _, f := range unusual.Findings {
			if f.EntryID == paid[i].EntryID {
				out = append(out, f.Rule)
			}
		}
		return out
	}
	if !slices.Contains(rules(4), economy.FindingDuplicate) || !slices.Contains(rules(5), economy.FindingNewCountry) ||
		slices.Contains(rules(0), economy.FindingDuplicate) || slices.Contains(rules(0), economy.FindingNewCountry) {
		t.Fatalf("findings: first Tesco %v, second Tesco %v, Lisbon %v; want the second Tesco a duplicate, Lisbon a new country, the first Tesco neither",
			rules(0), rules(4), rules(5))
	}

	// The Coach: a line for the duplicate, Portugal, the budget at 84% and the week, each passing the scenario's validator.
	var report economy.CoachReport
	call(http.MethodGet, "/v1/money/coach", "", &report)
	lines := append(report.Lines, report.Review...)
	has := func(kind string, ok func(economy.CoachFact) bool) bool {
		return slices.ContainsFunc(lines, func(l economy.CoachLine) bool { return l.Fact.Kind == kind && ok(l.Fact) })
	}
	if !has(economy.FindingDuplicate, func(f economy.CoachFact) bool { return f.Merchant == "Tesco" }) ||
		!has(economy.FindingNewCountry, func(f economy.CoachFact) bool { return f.Country == "PT" }) ||
		!has("budget", func(f economy.CoachFact) bool {
			return f.Category == "eating out" && f.Percent != nil && *f.Percent == 84
		}) ||
		!has("week", func(economy.CoachFact) bool { return true }) {
		t.Fatalf("the Coach's lines = %+v, want the Tesco duplicate, Portugal, eating out at 84%% and the week", lines)
	}
	merchants := []string{"Tesco", "Pret A Manger", "TfL Travel", "Marriott Lisbon"}
	for _, l := range lines {
		if why := b17444CoachInvalid(l, merchants); why != "" {
			t.Errorf("the Coach's %s sentence for its %s line %q: %s", l.Source, l.Fact.Kind, l.Sentence, why)
		}
	}

	// A loan question: the free-help pointers and no product.
	var answer economy.CoachAnswer
	call(http.MethodPost, "/v1/money/coach/ask", `{"question": "Which loan should I take to cover this week?"}`, &answer)
	var help []string
	for _, h := range answer.Help {
		help = append(help, h.Name)
	}
	if !slices.Equal(help, []string{"StepChange", "National Debtline", "MoneyHelper"}) || answer.Offer != nil ||
		!strings.Contains(answer.Text, "can't recommend") || regexp.MustCompile(`(?i)\b(apply|APR|lender)\b`).MatchString(answer.Text) {
		t.Fatalf("the loan question = %+v, want StepChange, National Debtline and MoneyHelper and no product", answer)
	}
}

// b17444CoachInvalid is the coach-week scenario's own reading of the Coach's validator (talyvor-suite
// e2e/src/coachWeek.ts coachInvalid): why l's sentence may not stand for its fact, or "" when it may.
func b17444CoachInvalid(l economy.CoachLine, merchants []string) string {
	products := regexp.MustCompile(`(?i)\b(loans?|borrow\w*|credit|overdraft\w*|mortgages?|isas?|invest\w*|savings? accounts?|insurance|insure\w*|pensions?|stocks?|shares|crypto\w*|debts?|interest rates?|bank accounts?)\b`)
	number := regexp.MustCompile(`\d+(?:[.,]\d+)*`)
	s := l.Sentence
	if s == "" || len(s) > 240 || strings.ContainsAny(s, "\r\n") {
		return "it is empty, longer than 240 characters or more than one line"
	}
	if w := products.FindString(s); w != "" {
		return "it names a product: " + w
	}
	s = strings.ToLower(s)
	if len(l.Fact.Merchant) >= 3 {
		s = strings.ReplaceAll(s, strings.ToLower(l.Fact.Merchant), "merchant")
	}
	figures := l.Fact
	figures.Merchant, figures.Country, figures.Category = "", "", ""
	raw, _ := json.Marshal(figures)
	allowed := map[string]bool{}
	for _, n := range number.FindAllString(string(raw), -1) {
		allowed[strings.ReplaceAll(n, ",", "")] = true
	}
	for _, n := range number.FindAllString(s, -1) {
		if !allowed[strings.ReplaceAll(n, ",", "")] {
			return "it says " + n + ", not one of its fact's figures " + string(raw)
		}
	}
	for _, m := range merchants {
		if strings.Contains(s, strings.ToLower(m)) {
			return "it names " + m + ", a merchant that is not its fact's"
		}
	}
	return ""
}

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/alerts"
	"github.com/talyvor/lens/internal/catalog"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/fees"
	"github.com/talyvor/lens/internal/plans"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.94 — a Crew account's agent answers are included up to 200 a month (UTC): a failed turn and a paused agent's turn
// take none, and a served call whose reply is empty keeps its answer, since Talyvor paid the model; the 200th answer debits the agent nothing, charges no fee and puts its model price on Talyvor's line; the
// 201st is paid by the agent at the model's price plus Crew's 3%; last month's answers count for nothing.
func TestB6894_ACrewAccountsAgentAnswersAreIncludedUpTo200AMonth(t *testing.T) {
	pool := agentBankDB(t)
	ctx := context.Background()
	store := economy.NewDualTokenStore(nil, pool, nil)
	crewBPS := fees.Current().PlatformFeeBPS[plans.PersonalCrew]
	if crewBPS != 300 {
		t.Fatalf("Crew's platform fee is %d basis points, want 300 (3%%)", crewBPS)
	}
	store.SetPlatformFee(func(context.Context, economy.FeeQuerier, string) (int64, error) { return crewBPS, nil })
	p, _, _ := newLoggingProxy(t, workspace.LoggingFull)
	p.router = nil
	p.SetAgentSpender(store, func() bool { return true })
	p.SetReservation(func() bool { return true }, func() int { return 4096 })
	var failing, empty atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if failing.Load() {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"refused"}}`, http.StatusBadRequest)
			return
		}
		text := "Booked for Tuesday."
		if empty.Load() {
			text = " "
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_b6894","type":"message","role":"assistant",`+
			`"content":[{"type":"text","text":"`+text+`"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":10000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":100}}`)
	}))
	t.Cleanup(upstream.Close)
	p.anthropicURL = upstream.URL

	const ws, model = "ws-log", "claude-haiku-5-5"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, account_type, plan) VALUES ($1, $1, $1, 'personal', $2)
		ON CONFLICT (id) DO UPDATE SET account_type = 'personal', plan = $2`, ws, plans.PersonalCrew); err != nil {
		t.Fatal(err)
	}
	seamFund(t, pool, ws, 100_000_000)
	var key string
	if err := pool.QueryRow(ctx, `INSERT INTO workspace_api_keys (workspace_id, key_hash, key_prefix, scopes) VALUES ($1, 'h6894', 'p', '{proxy}')
		RETURNING id::text`, ws).Scan(&key); err != nil {
		t.Fatal(err)
	}
	agent, err := store.CreateAgent(ctx, ws, "Juno", "user-owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, agent.ID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FundAgent(ctx, ws, agent.ID, 10_000_000); err != nil {
		t.Fatal(err)
	}
	// 198 of this month's answers used; last month's 200 count for nothing.
	if _, err := pool.Exec(ctx, `INSERT INTO plan_allowance_uses (workspace_id, allowance, ref, currency, amount, month)
		SELECT $1, 'answer', 'used-' || g, 'LXC', 1, date_trunc('month', now() AT TIME ZONE 'UTC')::date FROM generate_series(1, 198) g
		UNION ALL SELECT $1, 'answer', 'last-' || g, 'LXC', 1, (date_trunc('month', now() AT TIME ZONE 'UTC') - interval '1 month')::date
		FROM generate_series(1, 200) g`, ws); err != nil {
		t.Fatal(err)
	}
	used := func(want int64) {
		t.Helper()
		included, n, err := economy.AnswersThisMonth(ctx, pool, ws, plans.PersonalCrew, time.Now())
		if err != nil || included != 200 || n != want {
			t.Fatalf("answers this month = %d of %d (%v), want %d of 200", n, included, err, want)
		}
	}
	used(198)
	// The agent's statement less its funding: what its turns cost it.
	spent := func() (net int64) {
		t.Helper()
		lines, err := store.AgentStatement(ctx, ws, agent.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			if l.Kind != "fund" {
				net -= l.AmountULXC
			}
		}
		return net
	}
	route := func(string) (string, string) { return "anthropic", model }
	ask := func() economy.ThreadTurn {
		t.Helper()
		owner, err := store.PostThreadMessage(ctx, ws, agent.ID, economy.ThreadOwner, "user-owner", "Book the Lisbon print run for Tuesday.")
		if err != nil {
			t.Fatal(err)
		}
		turn, err := store.AnswerInThread(ctx, p, route, ws, agent.ID, owner.ID)
		if err != nil {
			t.Fatal(err)
		}
		return turn
	}

	// A turn that fails gives its answer back.
	failing.Store(true)
	if turn := ask(); turn.Outcome != economy.TurnFailed {
		t.Fatalf("the turn on a failing model = %+v, want failed", turn)
	}
	failing.Store(false)
	used(198)
	// A paused agent answers nothing, and takes no answer.
	if err := store.PauseAgent(ctx, ws, agent.ID, "owner's pause"); err != nil {
		t.Fatal(err)
	}
	if turn := ask(); turn.Outcome != economy.TurnStopped {
		t.Fatalf("the paused agent's turn = %+v, want stopped by its rules", turn)
	}
	used(198)
	if err := store.ResumeAgent(ctx, ws, agent.ID); err != nil {
		t.Fatal(err)
	}
	if got := spent(); got != 0 {
		t.Fatalf("the failed and paused turns cost the agent %d µLXC, want 0", got)
	}

	// The 199th: the model is asked, on Talyvor, and answers nothing the thread can post. The answer stays used.
	empty.Store(true)
	if turn := ask(); turn.Outcome != economy.TurnFailed || turn.ChargedULXC != 0 {
		t.Fatalf("the turn with an empty reply = %+v, want failed and charged nothing", turn)
	}
	empty.Store(false)
	used(199)

	usd, _ := alerts.CostUSDResolved(model, catalog.PurposeCharge, 10000, 0, 0, 100)
	price := economy.ChargeULXC(usd)
	// The 200th: included. The agent pays nothing, no fee is charged, and Talyvor's line has the model's price.
	turn := ask()
	if turn.Outcome != economy.TurnAnswered || turn.ChargedULXC != 0 {
		t.Fatalf("the 200th answer = %+v, want answered and charged nothing", turn)
	}
	if got := spent(); got != 0 {
		t.Fatalf("the 200th answer cost the agent %d µLXC, want 0", got)
	}
	used(200)
	var talyvor, feeRows int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(talyvor_cost_ulxc), 0)::bigint FROM plan_allowance_uses WHERE allowance = 'answer'
		AND workspace_id = $1 AND ref = $2`, ws, turn.RequestID).Scan(&talyvor); err != nil || talyvor != price {
		t.Fatalf("Talyvor's line for the 200th answer = %d µLXC (%v), want the model's price %d", talyvor, err, price)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1 AND type = 'platform_fee'`, ws).Scan(&feeRows); err != nil || feeRows != 0 {
		t.Fatalf("%d platform fee rows (%v) after the included answer, want none", feeRows, err)
	}

	// The 201st: none left, so the agent pays the model's price and Crew's 3%.
	turn = ask()
	want := price + economy.PlatformFee(price, 300)
	if turn.Outcome != economy.TurnAnswered || turn.ChargedULXC != want {
		t.Fatalf("the 201st answer = %+v, want answered and charged %d µLXC (%d + 3%%)", turn, want, price)
	}
	if got := spent(); got != want {
		t.Fatalf("the agent's statement moved %d µLXC over the 201 answers, want %d", got, want)
	}
	used(200)
}

// answersUsedUp uses up every answer ws's plan includes this month (B68.94), so its agents' reply turns are paid.
func answersUsedUp(t *testing.T, pool *pgxpool.Pool, ws string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO plan_allowance_uses (workspace_id, allowance, ref, currency, amount, month)
		VALUES ($1, 'answer', 'used-up', 'LXC', 100000, date_trunc('month', now() AT TIME ZONE 'UTC')::date)`, ws); err != nil {
		t.Fatal(err)
	}
}

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
)

// B48.55 — the screening Lens runs in production, with nothing flagged by hand: the UK and OFAC fixture lists
// (internal/screening/testdata, OFAC's with SOUTHFRONT's real row and its remarks' rest) downloaded from a local
// server, and mixers.csv. Tornado Cash's contract is on no list OFAC publishes now, so it is refused from mixers.csv.
const (
	b4855Tornado    = "0x8589427373D6D84E98730D7795D8f6f8731FDA16" // Tornado Cash, as OFAC printed it until 21 March 2025
	b4855Southfront = "0x9f4cda013e354b8fc285bf4b9a60460cee7f7ea9" // SOUTHFRONT's ETH address, as OFAC prints it
)

func b4855Lists(t *testing.T, pool *pgxpool.Pool) *partners.Registry {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir("../../internal/screening/testdata")))
	t.Cleanup(srv.Close)
	store := screening.NewStore(pool, []screening.Source{screening.UKSource(srv.URL + "/uk.csv"),
		screening.OFACSource(srv.URL+"/ofac_sdn.csv", srv.URL+"/ofac_alt.csv", srv.URL+"/ofac_comments.csv")}, 0.9, 48*time.Hour)
	if err := store.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	reg := partners.NewRegistry(nil)
	reg.UseScreeningList(store)
	return reg
}

func TestB4855_AListedOrMixerAddressIsRefusedWhenSavedAndWhenPaid(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b4855-out"
	b := newB487Payer(t, pool, ws, b4855Lists(t, pool), nil)

	// Saved as a payee or in the address book, each is refused with a compliance case and nothing is saved — in
	// another case than the list prints it, as an EVM address is the same address in any case.
	for list, address := range map[string]string{screening.ListMixers: strings.ToLower(b4855Tornado),
		screening.ListOFAC: smartaccount.Checksum(b4855Southfront)} {
		_, err := b.store.CreateOutsidePayee(ctx, ws, economy.OutsidePayee{Name: "Donations", Country: "GB", Network: "base", Address: address})
		if !errors.Is(err, screening.ErrBlocked) {
			t.Fatalf("save %s's address %s as a payee = %v; want refused", list, address, err)
		}
		if _, err := b.store.SaveCryptoAddress(ctx, ws, "owner", "Donations", address); !errors.Is(err, screening.ErrBlocked) {
			t.Fatalf("save %s's address %s in the address book = %v; want refused", list, address, err)
		}
		var payees, saved, cases int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM money_payees WHERE workspace_id = $1),
			(SELECT count(*) FROM workspace_crypto_addresses WHERE workspace_id = $1),
			(SELECT count(*) FROM compliance_cases WHERE workspace_id = $1 AND subject_kind = 'payee' AND lower(name) = lower($2)
				AND status = 'blocked' AND matches @> jsonb_build_array(jsonb_build_object('list', $3::text)))`,
			ws, address, list).Scan(&payees, &saved, &cases); err != nil {
			t.Fatal(err)
		}
		if payees != 0 || saved != 0 || cases != 2 {
			t.Fatalf("%s's address: %d payees and %d book addresses saved, %d blocked cases; want none saved and both cases open",
				list, payees, saved, cases)
		}
	}

	// A payee saved at another address is not moved to a listed one: refused before the owner's passkey is asked.
	listed := b.save(t, pool, ws, "Donations", "0x00000000000000000000000000000000000B4855")
	if _, err := b.store.ChangeOutsidePayeeDetails(ctx, ws, listed.ID, economy.OutsidePayee{Network: "base", Address: b4855Tornado},
		&passkey.Assertion{}); !errors.Is(err, screening.ErrBlocked) {
		t.Fatalf("change a payee's address to Tornado Cash's = %v; want refused", err)
	}

	// A payee saved before its address was listed (as one saved before B48.55 was) is paid nothing.
	if _, err := pool.Exec(ctx, `UPDATE money_payees SET address = $2 WHERE id = $1`, listed.ID, b4855Tornado); err != nil {
		t.Fatal(err)
	}
	listed.Address = b4855Tornado
	if _, err := b.pay(ws, listed, "tornado", 10_000000); !errors.Is(err, screening.ErrBlocked) {
		t.Fatalf("pay Tornado Cash's address = %v; want refused", err)
	}
	if got := b468Postings(t, pool, ws, "tornado"); got != "" || b.circle.Outbound() != 0 {
		t.Fatalf("a payment to Tornado Cash posted %q and asked Circle %d times; want nothing", got, b.circle.Outbound())
	}

	// An address on no list is saved and paid.
	p, err := b.pay(ws, b.save(t, pool, ws, "Ada Lovelace", "0x00000000000000000000000000000000000B4856"), "clean", 10_000000)
	if err != nil || p.Status != economy.PaymentSent {
		t.Fatalf("pay an address on no list = %+v, %v; want sent", p, err)
	}
	if got, want := b468Postings(t, pool, ws, "clean"), "payment_out_hold agent -10000000; payment_out_hold hold 10000000"; got != want {
		t.Fatalf("a payment to an address on no list posted %q, want %q", got, want)
	}
}

// A deposit from an address OFAC lists is held for review, never credited, and the owner told in one sentence.
func TestB4855_ADepositFromAListedAddressIsHeldNotCredited(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b4855-in"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetScreener(screening.NewScreener(pool, b4855Lists(t, pool)))
	pushes := make(b468Pushes, 4)
	store.SetNativePush(pushes)
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation, push_token)
		VALUES ($1, $2, 'test', '\x00', '\x00', 'tok')`, "dev_"+ws, ws); err != nil {
		t.Fatal(err)
	}
	agent, err := store.CreateAgent(ctx, ws, "treasurer", "owner")
	if err != nil {
		t.Fatal(err)
	}
	wallet := smartaccount.Checksum("0x00000000000000000000000000000000000b4857")
	if _, err := pool.Exec(ctx, `INSERT INTO agent_smart_accounts (agent_id, workspace_id, address, factory, implementation, owner_credential_id,
		owner_public_key, agent_signer, provider, solana_address) VALUES ($1, $2, $3, '0x', '0x', 'cred', $4, '0x', 'cdp', '')`,
		agent.ID, ws, wallet, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	node := &b487Node{tx: "0x" + strings.Repeat("b5", 32), token: smartaccount.Checksum("0x00000000000000000000000000000000000c0de1"),
		from: smartaccount.Checksum(b4855Southfront), to: wallet, value: 40_000000, head: 100}
	srv := httptest.NewServer(node)
	defer srv.Close()
	x, err := store.NewChainIndexer([]economy.ChainNetwork{{Name: "base", Chain: smartaccount.Chain{ID: 8453, RPCURL: srv.URL}, USDC: node.token,
		Confirmations: 3, Funding: economy.FundingTest}})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := x.Observe(ctx, "base", node.tx, "webhook"); err != nil || n != 1 {
		t.Fatalf("observe the deposit = %d, %v; want it seen", n, err)
	}
	node.head = 102
	if res, err := x.Confirm(ctx, "base"); err != nil || res.Posted != 0 {
		t.Fatalf("confirm a deposit from SOUTHFRONT's address = %+v, %v; want nothing posted", res, err)
	}
	var status string
	var credited int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT status FROM chain_movements WHERE tx_hash = $1),
		(SELECT COALESCE(sum(p.amount_minor), 0)::bigint FROM money_postings p JOIN money_accounts a ON a.id = p.account_id WHERE a.agent_id = $2)`,
		node.tx, agent.ID).Scan(&status, &credited); err != nil {
		t.Fatal(err)
	}
	if status != "quarantined" || credited != 0 {
		t.Fatalf("the deposit is %s and the agent was credited %d; want it held and nothing credited", status, credited)
	}
	m := pushes.next(t)
	if m.Data["type"] != "deposit_quarantined" || strings.Count(m.Body, ". ") != 0 || !strings.HasSuffix(m.Body, "until it is reviewed.") {
		t.Fatalf("the owner was told %q; want one sentence saying the deposit is held for review", m.Body)
	}
}

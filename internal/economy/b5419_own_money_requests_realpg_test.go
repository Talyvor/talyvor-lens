package economy

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B54.19 on the real schema: a request naming no payer is never closed by the workspace's own money — an exact-amount
// deposit from an address the owner proved they hold, from the workspace's payout address, from the owner's wallet
// at the money layer or from an agent's wallet there leaves it open, as one from its smart accounts did (B48.10);
// the same exact deposit from anyone else closes it. None of the addresses the ledger keeps may be named as payer.
func TestB5419_RequestsAreNeverClosedByTheWorkspacesOwnMoney(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	reg := partners.NewRegistry(nil)
	s.SetScreener(screening.NewScreener(pool, reg))
	layer, err := money.NewRegistry(money.Config{Sandbox: money.NewSandbox(reg, "whsec_b5419"), Clearances: s, Limits: s.MoneyLimits(),
		Audit: s, Replays: money.NewReplayStore(pool)})
	if err != nil {
		t.Fatal(err)
	}
	s.SetMoneyLayer(layer)
	const usdc = "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
	x, err := s.NewChainIndexer([]ChainNetwork{{Name: "base", Chain: smartaccount.Chain{ID: 8453, RPCURL: tokenNode(t, "USDC", "2")}, USDC: usdc,
		Confirmations: 1, Funding: FundingTest}})
	if err != nil {
		t.Fatal(err)
	}
	const ws = "ws-b5419-seller"
	const smart = "0x0000000000000000000000000000000000b54190"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
		t.Fatal(err)
	}
	sandboxConfirmed(t, pool, ws)
	seller, err := s.CreateAgent(ctx, ws, "Seller", "owner") // a crypto agent: its USDC wallet opens at the money layer
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_smart_accounts (agent_id, workspace_id, address, factory, implementation,
		owner_credential_id, owner_public_key, agent_signer, provider, solana_address) VALUES ($1, $2, $3, '0x0', '0x0', 'cred', $4, '0x0', 'coinbase', '')`,
		seller.ID, ws, smart, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}

	// The workspace's own addresses, one of each kind it holds or has proved.
	const proved, payout = "0x0000000000000000000000000000000000B54191", "0x0000000000000000000000000000000000b54192"
	if _, err := pool.Exec(ctx, `INSERT INTO crypto_address_proofs (workspace_id, network, address, message, signature)
		VALUES ($1, 'base', lower($2), 'I hold this address', '\x00')`, ws, proved); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO money_payout_details (workspace_id, asset, holder, network, address, partner, kyc_ref, status)
		VALUES ($1, 'USDC', 'Owner', 'base', lower($2), 'sandbox', 'kyc', 'verified')`, ws, payout); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OwnerWallets(ctx, ws); err != nil { // opens the owner's USDC wallet at the money layer
		t.Fatal(err)
	}
	ownerWallet, ref, err := s.readOwnerWallet(ctx, ws, money.USDC)
	if err != nil || ownerWallet.Partner != money.SandboxName {
		t.Fatalf("the owner's USDC wallet: %+v, %v", ownerWallet, err)
	}
	accounts, err := layer.Accounts(ctx, agentWalletRoute(ws, "", money.USDC))
	if err != nil {
		t.Fatal(err)
	}
	ownerDetails, err := accounts.Details(ctx, ref)
	if err != nil || ownerDetails.Address == "" {
		t.Fatalf("the owner's wallet's address: %+v, %v", ownerDetails, err)
	}
	_, ref, _, err = s.readAgentWallet(ctx, ws, seller.ID, money.USDC)
	if err != nil {
		t.Fatal(err)
	}
	wallets, err := layer.Wallets(ctx, agentWalletRoute(ws, seller.ID, money.USDC))
	if err != nil {
		t.Fatal(err)
	}
	agentDetails, err := wallets.Receive(ctx, ref)
	if err != nil || agentDetails.Address == "" {
		t.Fatalf("the agent's wallet's address: %+v, %v", agentDetails, err)
	}

	deposit := func(from string, amount int64) {
		t.Helper()
		m := chainMovement{id: "cmv_" + uuid.NewString(), network: "base", workspaceID: ws, agentID: seller.ID, txHash: "0x" + uuid.NewString(),
			direction: "in", wallet: smart, counterparty: from, token: usdc, asset: money.USDC, funding: FundingTest, amount: big.NewInt(amount)}
		if _, err := pool.Exec(ctx, `INSERT INTO chain_movements (id, workspace_id, agent_id, network, tx_hash, log_position, direction,
			wallet, counterparty, token, asset, amount_minor, funding, source) VALUES ($1, $2, $3, 'base', $4, 0, 'in', $5, $6, $7, 'USDC', $8, 'test', 'poll')`,
			m.id, ws, seller.ID, m.txHash, smart, from, usdc, amount); err != nil {
			t.Fatal(err)
		}
		if err := x.move(ctx, m, false); err != nil {
			t.Fatal(err)
		}
	}
	r, err := x.CreatePaymentRequest(ctx, CryptoRequestIn{WorkspaceID: ws, AgentID: seller.ID, Token: "USDC", Network: "base",
		AmountMinor: 7_000000, ExpiresAt: time.Now().Add(time.Hour), IdempotencyKey: "b5419", CreatedBy: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	read := func() CryptoRequest {
		t.Helper()
		got, err := s.CryptoPaymentRequest(ctx, ws, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, own := range []struct{ name, from string }{{"an address the owner proved they hold", proved},
		{"the workspace's payout address", payout}, {"the owner's wallet at the money layer", ownerDetails.Address},
		{"the agent's wallet at the money layer", agentDetails.Address}} {
		deposit(own.from, 7_000000)
		if got := read(); got.Status != "open" || got.ReceivedMinor != 0 {
			t.Fatalf("after %s sent exactly what is asked: %+v, want it open", own.name, got)
		}
	}
	for _, addr := range []string{proved, payout} {
		if _, err := x.CreatePaymentRequest(ctx, CryptoRequestIn{WorkspaceID: ws, AgentID: seller.ID, Network: "base", AmountMinor: 1,
			ExpiresAt: time.Now().Add(time.Hour), PayerAddress: addr, IdempotencyKey: "own-" + addr}); !errors.Is(err, ErrCryptoRequest) {
			t.Fatalf("naming the workspace's own %s as payer = %v, want ErrCryptoRequest", addr, err)
		}
	}

	// Anyone else's exact deposit still closes it.
	deposit("0x0000000000000000000000000000000000Ba5e5", 7_000000)
	if got := read(); got.Status != "paid" || got.ReceivedMinor != 7_000000 {
		t.Fatalf("after a stranger sent exactly what is asked: %+v, want it paid", got)
	}
}

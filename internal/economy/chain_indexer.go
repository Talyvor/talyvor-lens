package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
	tokens "github.com/talyvor/lens/internal/money/holdings"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/nativepush"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// chain_indexer.go — B48.6: EVERY MOVEMENT OF AN AGENT'S CRYPTO WALLET SEEN, CONFIRMED AND RECONCILED.
//
// A transfer of USDC into or out of an agent's smart account (B48.2) is seen when the provider's signed webhook names
// its transaction (Observe), or when the node's logs show it (Poll, the fallback for a webhook that never came). Either
// way Lens reads the transaction from the node itself, so a notification brings in nothing that is not on the chain,
// and the same transfer told of twice, or by both, is one chain_movements row (migration 0286).
//
// It moves the ledger only once it has its network's confirmations, more for a large amount (Confirm): then it is
// posted between the agent's account for the wallet on that network — purpose chain, which nothing in Lens spends, as
// the money is the person's on the chain and not Talyvor's to move — and the partner account it came in or went out
// through. Until it is deep enough not to move it is watched: a reorg that takes it off the chain posts the reversal,
// and it posts again if it comes back.
//
// B48.28: it sees every verified token (holdings.Verified) on the network, not only USDC, and values each movement in
// its owner's currency when it confirms, so the accountant's export (WalletTaxExport) can cost each disposal. Only
// USDC's movements post to the ledger, whose chain accounts are in USDC; every other token's is kept, confirmed and
// reversed on its chain_movements row alone.
//
// Each night every wallet's balance on the chain is compared with its account and the movements seen but not yet
// confirmed (Reconcile); any difference — money that moved behind Talyvor's back — is kept and raised to the operator.

// ChainNetwork is one EVM network the indexer reads, and how deep a movement there must be before it posts.
type ChainNetwork struct {
	Name               string             `json:"name"` // base, ethereum, arbitrum, optimism or polygon
	Chain              smartaccount.Chain `json:"-"`
	USDC               string             `json:"usdc"`                // USDC's contract on the network
	Confirmations      int64              `json:"confirmations"`       // before a movement posts
	LargeConfirmations int64              `json:"large_confirmations"` // before a large one posts; 0 = Confirmations
	LargeFromMinor     int64              `json:"large_from_minor"`    // a movement of this many micro-USDC or more is large; 0 = none is
	Funding            string             `json:"funding"`             // test on a devnet or testnet, live on a real network
	// Tokens names, by symbol, a verified token's contract where it is not the verified one — a devnet's mock token.
	Tokens map[string]string `json:"tokens,omitempty"`

	contracts map[string]tokens.Token // every token the indexer reads on the network, by EIP-55 contract
}

// threshold is how many confirmations a movement of amount of asset needs on n.
func (n ChainNetwork) threshold(asset string, amount *big.Int) int64 {
	// shortcut: a token other than USDC always counts as large, as its size in dollars is not known before it is
	// valued; size it by its value once a live price adapter is wired.
	if n.LargeConfirmations > n.Confirmations &&
		(asset != money.USDC || n.LargeFromMinor > 0 && amount.Cmp(big.NewInt(n.LargeFromMinor)) >= 0) {
		return n.LargeConfirmations
	}
	return n.Confirmations
}

// readTokens fills n.contracts from the verified list and n's own contracts: USDC, and any in Tokens.
func (n *ChainNetwork) readTokens() error {
	n.contracts = map[string]tokens.Token{}
	verified := map[string]tokens.Token{"USDC": {Network: n.Name, Symbol: money.USDC, Name: "USD Coin", Decimals: 6}}
	for _, t := range tokens.Verified().Tokens {
		if t.Network != n.Name {
			continue
		}
		verified[t.Symbol] = t
		if t.Address != "" {
			n.contracts[smartaccount.Checksum(t.Address)] = t
		}
	}
	own := map[string]string{money.USDC: n.USDC}
	for symbol, addr := range n.Tokens {
		if symbol != money.USDC {
			own[symbol] = addr
		}
	}
	for symbol, addr := range own {
		t, ok := verified[symbol]
		if addr = smartaccount.Checksum(addr); !ok || addr == "" {
			return fmt.Errorf("economy: chain indexer: %s: %s is not a verified token there with a contract", n.Name, symbol)
		}
		for k, v := range n.contracts {
			if v.Symbol == symbol { // its own contract stands in for the verified one
				delete(n.contracts, k)
			}
		}
		t.Address = addr
		n.contracts[addr] = t
	}
	return nil
}

// token is the token n reads with symbol.
func (n ChainNetwork) token(symbol string) (tokens.Token, bool) {
	for _, t := range n.contracts {
		if t.Symbol == symbol {
			return t, true
		}
	}
	return tokens.Token{}, false
}

// ChainIndexer mirrors agents' crypto wallets in the ledger.
type ChainIndexer struct {
	s          *DualTokenStore
	nets       map[string]ChainNetwork
	testPrices tokens.Prices // values a movement of test funding; nil leaves it unpriced
	livePrices tokens.Prices // values a movement of live funding; nil leaves it unpriced
	// PayerRequestsPerDay is how many requests to be paid naming a payer a workspace may make a day (B48.10).
	PayerRequestsPerDay int
}

// SetPrices values each movement as it confirms: test's figures for a movement on a devnet or testnet, live's for one
// on a real network. A movement either leaves nil is unpriced, and the accountant's export lists it so.
func (x *ChainIndexer) SetPrices(test, live tokens.Prices) {
	x.testPrices, x.livePrices = test, live
}

// ErrChainNetwork: a network the indexer does not read.
var ErrChainNetwork = errors.New("economy: the chain indexer does not read that network")

// NewChainIndexer reads nets into s's ledger. Every network names its USDC contract, its confirmations and its funding.
func (s *DualTokenStore) NewChainIndexer(nets []ChainNetwork) (*ChainIndexer, error) {
	x := &ChainIndexer{s: s, nets: map[string]ChainNetwork{}, PayerRequestsPerDay: DefaultPayerRequestsPerDay}
	for _, n := range nets {
		n.USDC = smartaccount.Checksum(n.USDC)
		switch {
		case n.Name == "" || x.nets[n.Name].Name != "":
			return nil, fmt.Errorf("economy: chain indexer: each network once, by name, not %q", n.Name)
		case n.USDC == "":
			return nil, fmt.Errorf("economy: chain indexer: %s: USDC's contract address", n.Name)
		case n.Confirmations < 1 || n.LargeConfirmations < 0 || n.LargeFromMinor < 0:
			return nil, fmt.Errorf("economy: chain indexer: %s: confirmations are set, and at least 1", n.Name)
		case n.Funding != FundingTest && n.Funding != FundingLive:
			return nil, fmt.Errorf("economy: chain indexer: %s: funding is test or live, not %q", n.Name, n.Funding)
		case n.Chain.RPCURL == "":
			return nil, fmt.Errorf("economy: chain indexer: %s: a node", n.Name)
		}
		if err := n.readTokens(); err != nil {
			return nil, err
		}
		x.nets[n.Name] = n
	}
	return x, nil
}

// Networks is the networks x reads.
func (x *ChainIndexer) Networks() []string {
	out := make([]string, 0, len(x.nets))
	for name := range x.nets {
		out = append(out, name)
	}
	return out
}

func (x *ChainIndexer) network(name string) (ChainNetwork, error) {
	n, ok := x.nets[name]
	if !ok {
		return ChainNetwork{}, fmt.Errorf("%w: %q", ErrChainNetwork, name)
	}
	return n, nil
}

// chainWallet is an agent's smart account.
type chainWallet struct{ agentID, workspaceID, address string }

// wallets is the agents' smart accounts, by lower-case address; only those among addresses unless it is nil.
func (x *ChainIndexer) wallets(ctx context.Context, addresses []string) (map[string]chainWallet, error) {
	rows, err := x.s.pool.Query(ctx, `SELECT agent_id, workspace_id, address FROM agent_smart_accounts
		WHERE $1::text[] IS NULL OR lower(address) = ANY($1)`, addresses)
	if err != nil {
		return nil, fmt.Errorf("economy: chain wallets: %w", err)
	}
	defer rows.Close()
	out := map[string]chainWallet{}
	for rows.Next() {
		var w chainWallet
		if err := rows.Scan(&w.agentID, &w.workspaceID, &w.address); err != nil {
			return nil, fmt.Errorf("economy: chain wallets: %w", err)
		}
		out[strings.ToLower(w.address)] = w
	}
	return out, rows.Err()
}

// Observe reads transaction txHash on network from the node and keeps every transfer of a token it reads in it into or out of an
// agent's wallet, once however often it is told: source says who told (webhook or poll). It answers how many it had
// not seen. A transaction the node does not have yet is money.ErrNotFound, so the provider sends its webhook again.
func (x *ChainIndexer) Observe(ctx context.Context, network, txHash, source string) (int, error) {
	n, err := x.network(network)
	if err != nil {
		return 0, err
	}
	ts, mined, err := n.Chain.TxTransfers(ctx, strings.ToLower(strings.TrimSpace(txHash)))
	if err != nil {
		return 0, err
	}
	if !mined {
		return 0, fmt.Errorf("%w: %s has no mined transaction %s", money.ErrNotFound, network, txHash)
	}
	var addrs []string
	for _, t := range ts {
		addrs = append(addrs, strings.ToLower(t.From), strings.ToLower(t.To))
	}
	ours, err := x.wallets(ctx, addrs)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, t := range ts {
		token, ok := n.contracts[t.Token]
		if !ok {
			continue
		}
		for _, side := range []struct {
			wallet, counterparty, direction string
		}{{t.To, t.From, "in"}, {t.From, t.To, "out"}} {
			w, ok := ours[strings.ToLower(side.wallet)]
			if !ok {
				continue
			}
			if t.Value.Sign() <= 0 {
				slog.Warn("economy: a chain transfer's amount is out of range; it is not mirrored", "network", network,
					"tx", t.TxHash, "position", t.Position)
				continue
			}
			tag, err := x.s.pool.Exec(ctx, `INSERT INTO chain_movements (id, workspace_id, agent_id, network, tx_hash, log_position,
				direction, wallet, counterparty, token, asset, amount_minor, funding, source, block_number, block_hash)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::numeric, $13, $14, $15, $16)
				ON CONFLICT (network, tx_hash, log_position, direction) DO NOTHING`,
				"cmv_"+uuid.NewString(), w.workspaceID, w.agentID, network, t.TxHash, t.Position, side.direction, w.address,
				side.counterparty, t.Token, token.Symbol, t.Value.String(), n.Funding, source, t.BlockNumber, t.BlockHash)
			if err != nil {
				return added, fmt.Errorf("economy: observe chain movement: %w", err)
			}
			added += int(tag.RowsAffected())
		}
	}
	return added, nil
}

// pollChunk is how many blocks one eth_getLogs asks for.
const pollChunk = 2000

// Poll reads network's logs since it last did, and Observes every transaction with a transfer of a token it reads into
// or out of an agent's wallet. It reads again the blocks a reorg could still change, so a transaction a reorg brought in is seen.
func (x *ChainIndexer) Poll(ctx context.Context, network string) (int, error) {
	n, err := x.network(network)
	if err != nil {
		return 0, err
	}
	head, err := n.Chain.Head(ctx)
	if err != nil {
		return 0, err
	}
	depth := 2 * max(n.Confirmations, n.LargeConfirmations)
	var next int64
	err = x.s.pool.QueryRow(ctx, `SELECT next_block FROM chain_index_cursors WHERE network = $1`, network).Scan(&next)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		next = head - depth // a network read for the first time is read from as deep as a reorg reaches
	case err != nil:
		return 0, fmt.Errorf("economy: chain poll: %w", err)
	}
	from := max(0, min(next, head+1)-depth)
	ws, err := x.wallets(ctx, nil)
	if err != nil {
		return 0, err
	}
	addrs := make([]string, 0, len(ws))
	for _, w := range ws {
		addrs = append(addrs, w.address)
	}
	contracts := make([]string, 0, len(n.contracts))
	for c := range n.contracts {
		contracts = append(contracts, c)
	}
	added := 0
	for lo := from; lo <= head; lo += pollChunk {
		txs, err := n.Chain.TransferTxs(ctx, contracts, addrs, lo, min(lo+pollChunk-1, head))
		if err != nil {
			return added, err
		}
		for _, tx := range txs {
			k, err := x.Observe(ctx, network, tx, "poll")
			if err != nil && !errors.Is(err, money.ErrNotFound) { // reorged out since the logs were read
				return added, err
			}
			added += k
		}
	}
	if _, err := x.s.pool.Exec(ctx, `INSERT INTO chain_index_cursors (network, next_block) VALUES ($1, $2)
		ON CONFLICT (network) DO UPDATE SET next_block = GREATEST(chain_index_cursors.next_block, EXCLUDED.next_block)`, network, head+1); err != nil {
		return added, fmt.Errorf("economy: chain poll: %w", err)
	}
	return added, nil
}

// ChainConfirmed is what one Confirm did.
type ChainConfirmed struct {
	Posted   int `json:"posted"`
	Reversed int `json:"reversed"`
	Final    int `json:"final"`
}

type chainMovement struct {
	id, network, workspaceID, agentID, txHash, direction, wallet, counterparty, token, asset, funding, status string
	position                                                                                                  int
	amount                                                                                                    *big.Int
	posted                                                                                                    int
	valued                                                                                                    bool
	value                                                                                                     int64 // in valueCurrency, once valued
	valueCurrency                                                                                             string
}

// Confirm looks again at every movement on network not yet final: one with its confirmations posts; one a reorg took
// off the chain is reversed; one that came back posts again; one twice as deep as it needed is final.
func (x *ChainIndexer) Confirm(ctx context.Context, network string) (ChainConfirmed, error) {
	var res ChainConfirmed
	n, err := x.network(network)
	if err != nil {
		return res, err
	}
	head, err := n.Chain.Head(ctx)
	if err != nil {
		return res, err
	}
	rows, err := x.s.pool.Query(ctx, `SELECT id, workspace_id, agent_id, tx_hash, log_position, direction, wallet, counterparty, token,
		asset, amount_minor::text, funding, status, posted, value_minor IS NOT NULL, COALESCE(value_minor, 0), COALESCE(value_currency, '')
		FROM chain_movements WHERE network = $1 AND status <> 'final' ORDER BY seen_at, id`, network)
	if err != nil {
		return res, fmt.Errorf("economy: chain confirm: %w", err)
	}
	var ms []chainMovement
	for rows.Next() {
		m := chainMovement{network: network}
		var amount string
		if err := rows.Scan(&m.id, &m.workspaceID, &m.agentID, &m.txHash, &m.position, &m.direction, &m.wallet, &m.counterparty,
			&m.token, &m.asset, &amount, &m.funding, &m.status, &m.posted, &m.valued, &m.value, &m.valueCurrency); err != nil {
			rows.Close()
			return res, fmt.Errorf("economy: chain confirm: %w", err)
		}
		m.amount, _ = new(big.Int).SetString(amount, 10)
		ms = append(ms, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("economy: chain confirm: %w", err)
	}
	txs := map[string][]smartaccount.Transfer{}
	var errs []error
	for _, m := range ms {
		ts, ok := txs[m.txHash]
		if !ok {
			if ts, _, err = n.Chain.TxTransfers(ctx, m.txHash); err != nil {
				return res, err
			}
			txs[m.txHash] = ts
		}
		var on *smartaccount.Transfer
		for i, t := range ts {
			from, to := m.counterparty, m.wallet
			if m.direction == "out" {
				from, to = to, from
			}
			if t.Position == m.position && t.Token == m.token && t.From == from && t.To == to && t.Value.Cmp(m.amount) == 0 {
				on = &ts[i]
			}
		}
		posted := m.status == "confirmed"
		var err error
		switch {
		case on == nil && posted:
			if err = x.move(ctx, m, true); err == nil {
				res.Reversed++
			}
		case on == nil:
			_, err = x.s.pool.Exec(ctx, `UPDATE chain_movements SET block_number = NULL, block_hash = '', confirmations = 0, updated_at = now()
				WHERE id = $1`, m.id)
		default:
			conf, need := head-on.BlockNumber+1, n.threshold(m.asset, m.amount)
			status := m.status
			// B54.20: one that posted unvalued, its price not read as it confirmed, is valued on each look until it is
			// final; valuing never posts it again.
			if posted && !m.valued {
				if verr := x.value(ctx, n, &m); verr != nil {
					errs = append(errs, fmt.Errorf("economy: chain movement %s: %w", m.id, verr))
				}
			}
			switch {
			case !posted && conf >= need:
				// valued first: a deposit of a token other than USDC is screened at its value
				if !m.valued {
					if err = x.value(ctx, n, &m); err != nil {
						break
					}
				}
				var held bool
				if held, err = x.quarantined(ctx, n, m); held {
					status = "quarantined"
				}
				if err != nil || held {
					break
				}
				if err = x.move(ctx, m, false); err != nil {
					break
				}
				status = "confirmed"
				res.Posted++
			case posted && conf >= 2*need:
				// shortcut: final at twice the confirmations a movement needed; upgrade to the network's finalized
				// block (eth_getBlockByNumber "finalized") once every network's node serves it.
				status = "final"
				res.Final++
			case status == "quarantined": // B48.7: it stays so until its case is released
			case !posted:
				status = "seen"
			}
			if err == nil {
				_, err = x.s.pool.Exec(ctx, `UPDATE chain_movements SET status = $2, block_number = $3, block_hash = $4, confirmations = $5,
					updated_at = now() WHERE id = $1`, m.id, status, on.BlockNumber, on.BlockHash, conf)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("economy: chain movement %s: %w", m.id, err))
		}
	}
	return res, errors.Join(errs...)
}

// quarantined screens the sender of deposit m before it posts (B48.7). A flagged one is quarantined: the money is in
// the agent's wallet on the chain, but nothing is posted until an operator releases its case, and the owner is told
// once. A released one posts — and screens again as it does, under the same key, so the release is what lets it.
func (x *ChainIndexer) quarantined(ctx context.Context, n ChainNetwork, m chainMovement) (bool, error) {
	if m.direction != "in" {
		return false, nil
	}
	if x.s.screener == nil {
		return false, fmt.Errorf("%w: no screener is set, so no deposit posts", partners.ErrScreeningUnavailable)
	}
	// A deposit of another token is screened at its value in its owner's currency (B48.28), which screening counts in,
	// and at least one minor unit of it; one with no price waits for one, as a deposit with no screener does.
	amount, currency := max(m.value, 1), m.valueCurrency
	switch {
	case m.asset == money.USDC:
		amount, currency = m.amount.Int64(), money.USDC
	case !m.valued:
		return false, fmt.Errorf("%w: a deposit of %s with no price is not screened yet", partners.ErrScreeningUnavailable, m.asset)
	}
	text := m.amount.String() + " " + m.asset
	if t, ok := n.token(m.asset); ok {
		text = new(big.Rat).SetFrac(m.amount, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(t.Decimals)), nil)).FloatString(t.Decimals) + " " + m.asset
	}
	err := x.s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: m.workspaceID, ID: fmt.Sprintf("chain:%s:%d", m.id, m.posted+1),
		Capability: CapabilityStablecoins, Direction: "in", Counterparty: m.counterparty, AmountMinor: amount, Currency: currency,
		Funding: m.funding, Quarantine: true})
	var r *screening.Refusal
	if !errors.As(err, &r) {
		return false, err
	}
	if m.status != "quarantined" && x.s.nativePusher != nil {
		msg := nativepush.Message{Title: "Deposit held for review",
			Body: text + " came into an agent's wallet from " + m.counterparty +
				", an address on a screening list, and isn't in the agent's balance until it is reviewed.",
			Data: map[string]string{"type": "deposit_quarantined", "agent_id": m.agentID, "case_id": r.Case.ID, "workspace_id": m.workspaceID}}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			x.s.pushDevices(ctx, m.workspaceID, msg)
		}()
	}
	return true, nil
}

// chainRef is the reference the ledger's accounts for wallet on network carry.
func chainRef(network, wallet string) string {
	return "chain:" + network + ":" + strings.ToLower(wallet)
}

// chainAccount is the ledger's account of purpose — chain, for agentID's, or partner — for wallet on network, opened
// the first time money moves there.
func (x *ChainIndexer) chainAccount(ctx context.Context, workspaceID, agentID, purpose, network, wallet string) (string, error) {
	ref := chainRef(network, wallet)
	var id string
	err := x.s.pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = $2 AND partner_account_ref = $3
		AND currency = 'USDC' ORDER BY created_at LIMIT 1`, workspaceID, purpose, ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if purpose != MoneyChain {
			agentID = ""
		}
		a, err := x.s.OpenMoneyAccount(ctx, MoneyAccount{WorkspaceID: workspaceID, AgentID: agentID, Currency: money.USDC, Purpose: purpose,
			Name: "chain:" + network, PartnerAccountRef: ref})
		return a.ID, err
	}
	if err != nil {
		return "", fmt.Errorf("economy: chain account: %w", err)
	}
	return id, nil
}

// move posts m to the ledger — or, reverse, takes back its last posting — and records it on m's row. A movement of
// a token other than USDC is recorded on its row alone: the ledger's chain accounts are in USDC.
func (x *ChainIndexer) move(ctx context.Context, m chainMovement, reverse bool) error {
	status, posted, entryID := "confirmed", m.posted+1, ""
	if reverse {
		status, posted = "reversed", m.posted
	}
	if m.asset == money.USDC {
		wallet, err := x.chainAccount(ctx, m.workspaceID, m.agentID, MoneyChain, m.network, m.wallet)
		if err != nil {
			return err
		}
		mirror, err := x.chainAccount(ctx, m.workspaceID, m.agentID, MoneyPartner, m.network, m.wallet)
		if err != nil {
			return err
		}
		if !m.amount.IsInt64() {
			return fmt.Errorf("economy: chain movement of %s USDC is more than the ledger counts", m.amount)
		}
		amount, kind, key := m.amount.Int64(), "chain_deposit", fmt.Sprintf("chain:%s:%d", m.id, m.posted+1)
		if m.direction == "out" {
			amount, kind = -amount, "chain_withdrawal"
		}
		if reverse {
			amount, kind, key = -amount, "chain_reversal", fmt.Sprintf("chain_reversal:%s:%d", m.id, m.posted)
		}
		e, err := x.s.PostMoney(ctx, MoneyEntry{WorkspaceID: m.workspaceID, Capability: CapabilityStablecoins, Kind: kind, IdempotencyKey: key,
			Funding: m.funding, Counterparty: m.counterparty, PartnerRef: m.txHash + ":" + strconv.Itoa(m.position),
			Postings: []MoneyPosting{{AccountID: wallet, AmountMinor: amount, Currency: money.USDC},
				{AccountID: mirror, AmountMinor: -amount, Currency: money.USDC}}})
		if err != nil {
			return err
		}
		entryID = e.ID
	}
	_, err := x.s.pool.Exec(ctx, `UPDATE chain_movements SET status = $2, posted = $3, entry_id = $4,
		block_number = CASE WHEN $5 THEN NULL ELSE block_number END, updated_at = now() WHERE id = $1`,
		m.id, status, posted, entryID, reverse)
	if err == nil {
		paid := x.matchRequest(ctx, m, reverse) // B48.10
		if !reverse && m.posted == 0 {
			x.tellOwnerOfMovement(m, paid) // B48.52: as it first posts, never as a reorg brings it back
		}
	}
	return err
}

// tellOwnerOfMovement pushes to the owner's phones, as m first posts, that money came into an agent's wallet or left
// it — or, for a deposit that paid a request in full, that the request was paid (B48.52). A movement that a reorg
// took back and the chain brought back again, or one looked at again, is not told twice. The other side's address is
// shortened, never shown in full.
func (x *ChainIndexer) tellOwnerOfMovement(m chainMovement, paid *CryptoRequest) {
	if x.s.nativePusher == nil {
		return
	}
	amount, other := x.movementAmount(m), shortAddress(m.counterparty)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		agent := "Your agent"
		var name string
		if x.s.pool.QueryRow(ctx, `SELECT name FROM agent_accounts WHERE id = $1 AND workspace_id = $2`, m.agentID, m.workspaceID).Scan(&name) == nil && name != "" {
			agent = name
		}
		data := map[string]string{"agent_id": m.agentID, "workspace_id": m.workspaceID, "movement_id": m.id}
		msg := nativepush.Message{Data: data}
		switch {
		case paid != nil:
			data["type"], data["request_id"] = "crypto_request_paid", paid.ID
			msg.Title, msg.Body = "Request paid", agent+"'s request for "+usdcString(paid.AmountMinor)+" USDC was paid by "+other+"."
		case m.direction == "in":
			data["type"] = "agent_wallet_money_in"
			msg.Title, msg.Body = "Money in", agent+" received "+amount+" from "+other+"."
		default:
			data["type"] = "agent_wallet_money_out"
			msg.Title, msg.Body = "Money out", agent+" sent "+amount+" to "+other+"."
		}
		x.s.pushDevices(ctx, m.workspaceID, msg)
	}()
}

// movementAmount is m's amount in its token, as 40 USDC or 0.5 WETH.
func (x *ChainIndexer) movementAmount(m chainMovement) string {
	decimals := 0
	if n, err := x.network(m.network); err == nil {
		if t, ok := n.token(m.asset); ok {
			decimals = t.Decimals
		}
	}
	s := new(big.Rat).SetFrac(m.amount, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)).FloatString(decimals)
	if decimals > 0 {
		s = strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s + " " + m.asset
}

// shortAddress is addr's first six and last four characters: 0x1234…abcd.
func shortAddress(addr string) string {
	if len(addr) <= 12 {
		return addr
	}
	return addr[:6] + "…" + addr[len(addr)-4:]
}

// value keeps what m was worth in its owner's currency as it confirms, which a price read later cannot give. A token
// with no price is left unpriced, never valued at zero.
func (x *ChainIndexer) value(ctx context.Context, n ChainNetwork, m *chainMovement) error {
	prices := x.testPrices
	if m.funding == FundingLive {
		prices = x.livePrices
	}
	t, ok := n.token(m.asset)
	if prices == nil || !ok {
		return nil
	}
	country, err := ownerCountry(ctx, x.s.pool, m.workspaceID)
	if err != nil {
		return err
	}
	currency := tokens.CurrencyFor(country)
	v, err := tokens.Value(ctx, prices, t, m.amount, currency)
	if err != nil {
		slog.Warn("economy: a chain movement was not valued; it is listed unpriced", "movement", m.id, "asset", m.asset, "err", err)
		return nil
	}
	if _, err = x.s.pool.Exec(ctx, `UPDATE chain_movements SET value_minor = $2, value_currency = $3 WHERE id = $1 AND value_minor IS NULL`,
		m.id, v, currency); err != nil {
		return err
	}
	// read back: a value another poll kept first is the one this movement is screened at
	if err = x.s.pool.QueryRow(ctx, `SELECT value_minor, value_currency FROM chain_movements WHERE id = $1`, m.id).Scan(&m.value,
		&m.valueCurrency); err != nil {
		return err
	}
	m.valued = true
	return nil
}

// ChainReconciliation is one wallet's reconciliation on one network.
type ChainReconciliation struct {
	ID              string `json:"id"`
	WorkspaceID     string `json:"workspace_id"`
	AgentID         string `json:"agent_id"`
	Network         string `json:"network"`
	Wallet          string `json:"wallet"`
	Asset           string `json:"asset"`
	BlockNumber     int64  `json:"block_number"`
	ChainMinor      int64  `json:"chain_minor"`      // what the chain says the wallet holds at BlockNumber
	LedgerMinor     int64  `json:"ledger_minor"`     // what the ledger says the wallet holds
	PendingMinor    int64  `json:"pending_minor"`    // movements seen on the chain by BlockNumber, not yet confirmed
	DifferenceMinor int64  `json:"difference_minor"` // chain minus ledger and pending: 0 when they agree
}

// Reconcile compares every agent's wallet on network with the ledger and keeps each comparison: what the chain says
// it holds at the deepest block a confirmed movement can be in, against its account in the ledger and the movements
// seen by then but not yet confirmed. It answers those that differ.
func (x *ChainIndexer) Reconcile(ctx context.Context, network string) ([]ChainReconciliation, error) {
	n, err := x.network(network)
	if err != nil {
		return nil, err
	}
	head, err := n.Chain.Head(ctx)
	if err != nil {
		return nil, err
	}
	block := max(0, head-n.Confirmations+1)
	ws, err := x.wallets(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []ChainReconciliation
	for _, w := range ws {
		on, err := n.Chain.BalanceOf(ctx, n.USDC, w.address, block)
		if err != nil {
			return out, err
		}
		if !on.IsInt64() {
			return out, fmt.Errorf("economy: reconcile: %s holds more than Lens counts", w.address)
		}
		r := ChainReconciliation{ID: "crec_" + uuid.NewString(), WorkspaceID: w.workspaceID, AgentID: w.agentID, Network: network,
			Wallet: w.address, Asset: money.USDC, BlockNumber: block, ChainMinor: on.Int64()}
		if err := x.s.pool.QueryRow(ctx, `SELECT
			COALESCE((SELECT sum(b.balance_minor) FROM money_accounts a JOIN money_account_balances b ON b.account_id = a.id
				WHERE a.workspace_id = $1 AND a.purpose = 'chain' AND a.partner_account_ref = $2), 0)::bigint,
			COALESCE((SELECT sum(CASE direction WHEN 'in' THEN amount_minor ELSE -amount_minor END) FROM chain_movements
				WHERE workspace_id = $1 AND agent_id = $3 AND network = $4 AND asset = 'USDC' AND status IN ('seen', 'reversed')
				AND block_number IS NOT NULL AND block_number <= $5), 0)::bigint`,
			w.workspaceID, chainRef(network, w.address), w.agentID, network, block).Scan(&r.LedgerMinor, &r.PendingMinor); err != nil {
			return out, fmt.Errorf("economy: reconcile: %w", err)
		}
		// B48.7: a quarantined deposit is in the wallet, and posts only once released.
		var quarantined int64
		if err := x.s.pool.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor), 0)::bigint FROM chain_movements WHERE workspace_id = $1
			AND agent_id = $2 AND network = $3 AND status = 'quarantined' AND block_number IS NOT NULL AND block_number <= $4`,
			w.workspaceID, w.agentID, network, block).Scan(&quarantined); err != nil {
			return out, fmt.Errorf("economy: reconcile: %w", err)
		}
		r.PendingMinor += quarantined
		r.DifferenceMinor = r.ChainMinor - r.LedgerMinor - r.PendingMinor
		if _, err := x.s.pool.Exec(ctx, `INSERT INTO chain_reconciliations (id, workspace_id, agent_id, network, wallet, asset, block_number,
			chain_minor, ledger_minor, pending_minor, difference_minor) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			r.ID, r.WorkspaceID, r.AgentID, r.Network, r.Wallet, r.Asset, r.BlockNumber, r.ChainMinor, r.LedgerMinor, r.PendingMinor,
			r.DifferenceMinor); err != nil {
			return out, fmt.Errorf("economy: reconcile: %w", err)
		}
		if r.DifferenceMinor != 0 {
			out = append(out, r)
		}
	}
	return out, nil
}

// ErrChainUnread: the workspace's agents have smart accounts on a network Lens does not read, so what they hold there
// is unknown.
var ErrChainUnread = errors.New("economy: Lens does not read every network, so what the smart accounts hold is unknown")

// SmartAccountsHolding is each smart account of workspaceID's agents that holds anything now, read on the chain, as
// "<address> on <network>". An account's address is the same on every EVM network the factory is on, so each is read
// on every EVM network a wallet holds tokens on (tokens.Networks), and its Solana wallet beside it by solana. Held is the
// network's coin and each token on the verified list (and the network's USDC): an airdrop nobody can value never stops
// a deletion. A network with no reader, or a read that fails, is an error: unknown is not empty.
func (s *DualTokenStore) SmartAccountsHolding(ctx context.Context, x *ChainIndexer, solana tokens.Reader, workspaceID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT address, solana_address FROM agent_smart_accounts WHERE workspace_id = $1 ORDER BY agent_id`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: smart accounts: %w", err)
	}
	type wallet struct{ evm, solana string }
	wallets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wallet, error) {
		var w wallet
		return w, r.Scan(&w.evm, &w.solana)
	})
	if err != nil || len(wallets) == 0 {
		return nil, err
	}
	listed := map[string][]string{} // each network's verified tokens
	for _, t := range tokens.Verified().Tokens {
		if t.Address != "" {
			listed[t.Network] = append(listed[t.Network], t.Address)
		}
	}
	var out []string
	for _, w := range wallets {
		for _, n := range tokens.Networks {
			var held []tokens.Held
			switch {
			case n.ChainID != 0:
				net, ok := ChainNetwork{}, false
				if x != nil {
					net, ok = x.nets[n.ID]
				}
				if !ok {
					return nil, fmt.Errorf("%w: %s", ErrChainUnread, n.ID)
				}
				toks := listed[n.ID]
				if net.USDC != "" && !slices.Contains(toks, net.USDC) {
					toks = append(slices.Clip(toks), net.USDC)
				}
				if held, err = net.Chain.Balances(ctx, w.evm, toks); err != nil {
					return nil, err
				}
			case w.solana == "":
				continue
			case solana == nil:
				return nil, fmt.Errorf("%w: solana", ErrChainUnread)
			default:
				all, err := solana.Holdings(ctx, w.solana)
				if err != nil {
					return nil, err
				}
				for _, h := range all {
					if h.Address == "" || slices.Contains(listed[n.ID], h.Address) {
						held = append(held, h)
					}
				}
			}
			address := w.evm
			if n.ChainID == 0 {
				address = w.solana
			}
			if slices.ContainsFunc(held, func(h tokens.Held) bool { return h.Amount != nil && h.Amount.Sign() > 0 }) {
				out = append(out, address+" on "+n.ID)
			}
		}
	}
	return out, nil
}

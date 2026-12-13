package economy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// money_statements.go — B56.14: EVERY PAYMENT AN AGENT MAKES REACHES A STATEMENT.
//
// A currency account's statement covers the half-open period [From, To), as a credit statement does
// (agent_statements.go), and is built from money_postings alone: append-only, so a closed period asked again re-derives
// the same lines and totals. Every posting to the account is a line, whatever moved it — a payment in or out, an invoice
// payment, a mandate pull, a payout, a card settlement, a return — and a posting made by another company's entry (a
// mandate pull's payee, an invoice's issuer) is a line on this account's statement too.
//
// A posting belongs to the period its entry's created_at falls in, and lines are ordered by (created_at, entry, line),
// so a line's balance is the account's opening balance plus every line before it. Test and live money are one balance,
// as Balance reads it; each line says which it was.
//
// B30.23: each line says where its money stands. A payment out's lines (its hold, its going out, its coming back) read
// the payment's status now — pending, sent, completed, failed or returned — and every other posting is completed.

// MoneyStatementLine is one posting to the account.
type MoneyStatementLine struct {
	EntryID           string    `json:"entry_id"`
	Line              int       `json:"line"`
	At                time.Time `json:"at"`
	Kind              string    `json:"kind"`         // the entry's: payment_in, invoice_payment, mandate_pull, card_charge, …
	AmountMinor       int64     `json:"amount_minor"` // money in positive, money out negative
	Funding           string    `json:"funding"`
	Counterparty      string    `json:"counterparty"` // who an outside payment was from or to; else the other account, or "workspace:<id>"
	Memo              string    `json:"memo,omitempty"`
	PartnerRef        string    `json:"partner_ref,omitempty"`
	State             string    `json:"state"` // B30.23: pending, sent, completed, failed or returned
	BalanceAfterMinor int64     `json:"balance_after_minor"`
	// Task is what the paying agent said the payment is for (B62.2), on money out only; shown after TaskSays.
	Task string `json:"task,omitempty"`
	// CounterpartyPerson is, on a payment to or from a person (B61.32), the other person's chat id (cp_…, B68.23) while
	// they are the account's contact and neither has blocked the other, so the apps tie it to their chat (B68.78).
	CounterpartyPerson string `json:"counterparty_person,omitempty"`
}

// MoneyStatement is one currency account over [From, To): Opening + In − Out = Closing, in its currency's minor units.
type MoneyStatement struct {
	WorkspaceID  string               `json:"workspace_id"`
	AccountID    string               `json:"account_id"`
	AgentID      string               `json:"agent_id,omitempty"`
	Name         string               `json:"name,omitempty"` // the account's own name, if it was given one
	Currency     string               `json:"currency"`
	From         time.Time            `json:"from"`
	To           time.Time            `json:"to"`
	OpeningMinor int64                `json:"opening_minor"`
	InMinor      int64                `json:"in_minor"`
	OutMinor     int64                `json:"out_minor"`
	ClosingMinor int64                `json:"closing_minor"`
	Lines        []MoneyStatementLine `json:"lines"`
}

// AccountStatement is workspaceID's company, agent or suspense (B30.15) account accountID over [from, to). With agentID
// it is only that agent's account: another's, or the company's, is ErrMoneyAccountNotFound, as for its details.
func (s *DualTokenStore) AccountStatement(ctx context.Context, workspaceID, agentID, accountID string, from, to time.Time) (MoneyStatement, error) {
	st := MoneyStatement{WorkspaceID: workspaceID, AccountID: accountID, From: from, To: to, Lines: []MoneyStatementLine{}}
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(a.agent_id, ''), a.name, a.currency, t.opening, t.money_in, t.money_out
		FROM money_accounts a, LATERAL (
		  SELECT COALESCE(sum(p.amount_minor) FILTER (WHERE e.created_at < $4), 0)::bigint AS opening,
		         COALESCE(sum(p.amount_minor) FILTER (WHERE e.created_at >= $4 AND p.amount_minor > 0), 0)::bigint AS money_in,
		         COALESCE(-sum(p.amount_minor) FILTER (WHERE e.created_at >= $4 AND p.amount_minor < 0), 0)::bigint AS money_out
		    FROM money_postings p JOIN money_entries e ON e.id = p.entry_id
		   WHERE p.account_id = a.id AND e.created_at < $5) t
		WHERE a.id = $1 AND a.workspace_id = $2 AND a.purpose IN ('company', 'agent', 'suspense') AND ($3 = '' OR a.agent_id = $3)`,
		accountID, workspaceID, agentID, from, to).Scan(&st.AgentID, &st.Name, &st.Currency, &st.OpeningMinor, &st.InMinor, &st.OutMinor)
	if errors.Is(err, pgx.ErrNoRows) {
		return MoneyStatement{}, ErrMoneyAccountNotFound
	}
	if err != nil {
		return MoneyStatement{}, fmt.Errorf("economy: account statement: %w", err)
	}
	st.ClosingMinor = st.OpeningMinor + st.InMinor - st.OutMinor

	rows, err := s.pool.Query(ctx, `
		SELECT p.entry_id, p.line, e.created_at, e.kind, p.amount_minor, p.funding,
		       COALESCE(NULLIF(e.counterparty, ''),
		         (SELECT CASE WHEN pp.from_account_id = p.account_id THEN pp.to_shown_name ELSE pp.from_shown_name END
		            FROM person_payments pp WHERE pp.id = p.entry_id), -- B61.32: each side sees the other by their shown name
		         (SELECT CASE WHEN o.workspace_id = $2 THEN o.id ELSE 'workspace:' || o.workspace_id END
		            FROM money_postings op JOIN money_accounts o ON o.id = op.account_id
		           WHERE op.entry_id = p.entry_id AND op.account_id <> p.account_id ORDER BY op.line LIMIT 1), ''),
		       e.memo, e.partner_ref,
		       COALESCE((SELECT mp.status FROM money_payments mp
		                  WHERE e.kind LIKE 'payment\_out%' AND mp.workspace_id = e.workspace_id
		                    AND mp.idempotency_key = substr(e.idempotency_key, strpos(e.idempotency_key, ':') + 1)), 'completed'),
		       sum(p.amount_minor) OVER (ORDER BY e.created_at, e.id, p.line)::bigint,
		       CASE WHEN p.amount_minor < 0 THEN e.task ELSE '' END
		  FROM money_postings p JOIN money_entries e ON e.id = p.entry_id
		 WHERE p.account_id = $1 AND e.created_at >= $3 AND e.created_at < $4
		 ORDER BY e.created_at, e.id, p.line`, accountID, workspaceID, from, to)
	if err != nil {
		return MoneyStatement{}, fmt.Errorf("economy: account statement lines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var l MoneyStatementLine
		var running int64
		if err := rows.Scan(&l.EntryID, &l.Line, &l.At, &l.Kind, &l.AmountMinor, &l.Funding, &l.Counterparty, &l.Memo, &l.PartnerRef, &l.State, &running, &l.Task); err != nil {
			return MoneyStatement{}, fmt.Errorf("economy: account statement lines: %w", err)
		}
		l.At = l.At.UTC()
		l.BalanceAfterMinor = st.OpeningMinor + running
		st.Lines = append(st.Lines, l)
	}
	if err := rows.Err(); err != nil {
		return MoneyStatement{}, fmt.Errorf("economy: account statement lines: %w", err)
	}
	rows.Close()
	if user := chatUserFrom(ctx); agentID == "" && user != "" {
		if err := s.statementPeople(ctx, user, accountID, st.Lines); err != nil {
			return MoneyStatement{}, err
		}
	}
	return st, nil
}

// statementPeople names, on each payment to or from a person among lines, the other person by the chat id they hold on
// any of their accounts, when that person is chatUser's contact and neither has blocked the other (B68.78).
func (s *DualTokenStore) statementPeople(ctx context.Context, chatUser, accountID string, lines []MoneyStatementLine) error {
	var entries []string
	for _, l := range lines {
		if l.Kind == "person_payment" {
			entries = append(entries, l.EntryID)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `
		WITH other AS (
		  SELECT pp.id, CASE WHEN pp.from_account_id = $2 THEN pp.to_workspace_id ELSE pp.from_workspace_id END AS ws
		    FROM person_payments pp WHERE pp.id = ANY($3)),
		keys AS (
		  SELECT o.id, pa.person_key FROM other o JOIN person_accounts pa ON pa.workspace_id = o.ws
		  UNION SELECT o.id, f.person_key FROM other o JOIN people_found f ON f.first_workspace_id = o.ws),
		accounts AS (
		  SELECT o.id, o.ws FROM other o
		  UNION SELECT k.id, f.first_workspace_id FROM keys k JOIN people_found f ON f.person_key = k.person_key
		  UNION SELECT k.id, pa.workspace_id FROM keys k JOIN person_accounts pa ON pa.person_key = k.person_key)
		SELECT DISTINCT ON (a.id) a.id, c.id
		  FROM accounts a JOIN other o ON o.id = a.id JOIN chat_profiles c ON c.user_id = a.ws
		 WHERE EXISTS (SELECT 1 FROM chat_contacts cc WHERE cc.status = 'accepted'
		         AND ((cc.asker_id = $1 AND cc.asked_id = c.user_id) OR (cc.asker_id = c.user_id AND cc.asked_id = $1)))
		   AND NOT EXISTS (SELECT 1 FROM chat_blocks b
		         WHERE (b.blocker_id = $1 AND b.blocked_id = c.user_id) OR (b.blocker_id = c.user_id AND b.blocked_id = $1))
		 ORDER BY a.id, (c.user_id = o.ws) DESC, c.id`, chatUser, accountID, entries)
	if err != nil {
		return fmt.Errorf("economy: account statement people: %w", err)
	}
	people, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var e, cp string
		err := r.Scan(&e, &cp)
		return [2]string{e, cp}, err
	})
	if err != nil {
		return fmt.Errorf("economy: account statement people: %w", err)
	}
	byEntry := map[string]string{}
	for _, p := range people {
		byEntry[p[0]] = p[1]
	}
	for i := range lines {
		if lines[i].Kind == "person_payment" {
			lines[i].CounterpartyPerson = byEntry[lines[i].EntryID]
		}
	}
	return nil
}

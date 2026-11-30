package economy

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// chat_list.go — B68.5: THE CHAT LIST.
//
// The first screen of Chats (CHAT-DESIGN.md sections 2 and 6): one row per agent of the workspace, one per Room it is
// in, and Talyvor Help last. An agent's row says what its newest item is in one line, as section 2's table words it —
// a request waiting for a yes, a payment, a pause, a new agent with no money, or the last message — with how many
// requests wait and how many of its messages are new to the caller (after their read marker, B68.2). A Room's row is
// its tasks and the money its wallet holds, never a message. Rows with a request waiting come first, then the newest
// first. Each kind is read in one query, never one per row; every money figure comes from Lens's own records, and an
// amount in credits is shown in dollars rounded down, as the apps show a balance. This reads and moves nothing.

// Kinds of row in the chat list.
const (
	ChatAgent = "agent"
	ChatRoom  = "room"
	ChatHelp  = "help"
)

// What an agent row's line says.
const (
	ChatLineRequest  = "request"  // a request waits for a yes
	ChatLineReceipt  = "receipt"  // the agent paid
	ChatLineDecision = "decision" // a request was approved, declined or ran out
	ChatLinePaused   = "paused"   // the agent is paused
	ChatLineNew      = "new"      // a new agent with no money
	ChatLineMessage  = "message"  // the last message, the owner's or the agent's
	ChatLineRoom     = "room"     // a Room's tasks and money held
	ChatLineHelp     = "help"
)

// States of an agent in the chat list.
const (
	ChatStateActive = "active"
	ChatStatePaused = "paused"
	ChatStateNew    = "new" // no money has ever moved in or out of it
)

// chatPreviewMax is the most characters a message's one-line preview keeps; the apps cut it to the row.
const chatPreviewMax = 160

// ChatTasks are a Room's tasks: how many there are and how many a member has taken.
type ChatTasks struct {
	Total int `json:"total"`
	Taken int `json:"taken"`
}

// ChatRow is one row of the chat list.
type ChatRow struct {
	Kind string `json:"kind"` // agent | room | help
	ID   string `json:"id"`
	Name string `json:"name"`
	// An agent's face: its colour, shape and picture (B57.10, B61.35).
	Colour  string `json:"colour,omitempty"`
	Face    string `json:"face,omitempty"`
	Picture string `json:"picture,omitempty"`
	State   string `json:"state,omitempty"` // an agent's: active | paused | new
	// Line is what the row's second line is about, Preview its words, Author whose message it is on a message line.
	Line    string       `json:"line"`
	Preview string       `json:"preview"`
	Author  string       `json:"author,omitempty"`
	Amount  *ThreadMoney `json:"amount,omitempty"`
	At      *time.Time   `json:"at"`
	Waiting int          `json:"waiting"` // requests waiting for a yes
	Unread  int          `json:"unread"`  // the agent's messages after the caller's read marker
	// A Room's tasks and what its wallet holds.
	Tasks *ChatTasks   `json:"tasks,omitempty"`
	Held  *ThreadMoney `json:"held,omitempty"`
}

// ChatList is the chat list, in the order the apps draw it.
type ChatList struct {
	Chats []ChatRow `json:"chats"`
}

// The words of a row that are not a message (CHAT-DESIGN.md section 2).
const (
	chatWordsPaused = "Paused. It pays nothing"
	chatWordsNew    = "Ready. Add money to start"
	chatWordsHelp   = "Ask how anything in Talyvor works"
	chatHelpName    = "Talyvor Help"
)

// chatSymbols are the currencies the apps write with a sign before the amount; any other is written after it.
var chatSymbols = map[string]string{CurrencyEUR: "€", CurrencyGBP: "£", CurrencyUSD: "$"}

// ChatAmount writes m as the apps show it: two decimals with thousands grouped, rounded down, a sign before euros,
// pounds and dollars ("€1,240.00") and the code after any other ("900.00 USDC"). Credits are shown in dollars.
func ChatAmount(m ThreadMoney) string {
	minor, places, currency := m.Minor, MoneyCurrencies[m.Currency], m.Currency
	if currency == "LXC" { // µLXC: dollars at the peg, then cents rounded down
		minor, places, currency = minor/ULXCPerUSDMicro/10_000, 2, CurrencyUSD
	}
	for ; places > 2; places-- {
		minor /= 10
	}
	neg := minor < 0
	if neg {
		minor = -minor
	}
	scale := int64(1)
	for range places {
		scale *= 10
	}
	whole := strconv.FormatInt(minor/scale, 10)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	out := whole
	if places > 0 {
		out += "." + fmt.Sprintf("%0*d", places, minor%scale)
	}
	if sign, ok := chatSymbols[currency]; ok {
		out = sign + out
	} else {
		out += " " + currency
	}
	if neg {
		out = "-" + out
	}
	return out
}

// chatOneLine is a message as one line: its whitespace runs made one space, cut to chatPreviewMax characters.
func chatOneLine(body string) string {
	s := strings.Join(strings.Fields(body), " ")
	if utf8.RuneCountInString(s) > chatPreviewMax {
		s = string([]rune(s)[:chatPreviewMax])
	}
	return s
}

// approvalAmount is an approval's amount as the thread shows it (approvalItem): what it pays from its account, else
// its amount in its currency, else in credits.
func approvalAmount(ulxc int64, currency string, minor int64, fromCurrency string, fromMinor int64) ThreadMoney {
	switch {
	case fromCurrency != "":
		return ThreadMoney{Minor: fromMinor, Currency: fromCurrency}
	case currency != "":
		return ThreadMoney{Minor: minor, Currency: currency}
	}
	return ThreadMoney{Minor: ulxc, Currency: "LXC"}
}

// The pending test, as agentApprovalColumns reads one past its life as expired.
const chatPending = `status = 'pending' AND (expires_at IS NULL OR expires_at > now())`

// chatAgentsQuery reads every live agent of $1 with its newest item of each kind, its waiting requests and the
// caller's ($2) unread count, in one query.
const chatAgentsQuery = `SELECT a.id, a.name, a.colour, a.face, COALESCE(a.picture, a.colour), a.created_at, COALESCE(a.paused_at, wp.paused_at),
		(EXISTS (SELECT 1 FROM agent_postings p WHERE p.workspace_id = a.workspace_id AND p.account = 'agent:' || a.id)
		 OR EXISTS (SELECT 1 FROM money_accounts m JOIN money_postings mp ON mp.account_id = m.id
		            WHERE m.workspace_id = a.workspace_id AND m.agent_id = a.id)),
		COALESCE(w.n, 0), w.created_at, COALESCE(w.amount_ulxc, 0), COALESCE(w.currency, ''), COALESCE(w.amount_minor, 0),
		COALESCE(w.from_currency, ''), COALESCE(w.from_minor, 0),
		lm.author, lm.body, lm.created_at,
		la.state, la.created_at, COALESCE(la.amount_ulxc, 0), COALESCE(la.currency, ''), COALESCE(la.amount_minor, 0),
		COALESCE(la.from_currency, ''), COALESCE(la.from_minor, 0),
		lp.sent, lp.created_at,
		lc.merchant, lc.amount_minor, lc.currency, lc.created_at,
		(SELECT count(*) FROM agent_thread_messages t WHERE t.workspace_id = a.workspace_id AND t.agent_id = a.id AND t.author = 'agent'
		   AND t.created_at > COALESCE((SELECT r.read_at FROM agent_thread_reads r
		                                WHERE r.workspace_id = a.workspace_id AND r.agent_id = a.id AND r.user_id = $2), '-infinity'))
	FROM agent_accounts a
	LEFT JOIN agent_workspace_pauses wp ON wp.workspace_id = a.workspace_id
	LEFT JOIN LATERAL (SELECT count(*) OVER () AS n, created_at, amount_ulxc, currency, amount_minor,
	                          paid_from_currency AS from_currency, paid_from_amount_minor AS from_minor
		FROM agent_approvals WHERE workspace_id = a.workspace_id AND agent_id = a.id AND ` + chatPending + `
		ORDER BY created_at DESC, id DESC LIMIT 1) w ON true
	LEFT JOIN LATERAL (SELECT author, body, created_at FROM agent_thread_messages
		WHERE workspace_id = a.workspace_id AND agent_id = a.id ORDER BY created_at DESC, id DESC LIMIT 1) lm ON true
	LEFT JOIN LATERAL (SELECT CASE WHEN status IN ('pending', 'approved') AND expires_at <= now() THEN 'expired' ELSE status END AS state,
	                          created_at, amount_ulxc, currency, amount_minor,
	                          paid_from_currency AS from_currency, paid_from_amount_minor AS from_minor
		FROM agent_approvals WHERE workspace_id = a.workspace_id AND agent_id = a.id ORDER BY created_at DESC, id DESC LIMIT 1) la ON true
	LEFT JOIN LATERAL (SELECT sent, created_at FROM payment_proofs
		WHERE workspace_id = a.workspace_id AND agent_id = a.id ORDER BY created_at DESC, id DESC LIMIT 1) lp ON true
	LEFT JOIN LATERAL (SELECT ca.merchant, ca.amount_minor, ca.currency, ca.created_at
		FROM money_card_authorizations ca JOIN money_cards c ON c.id = ca.card_id
		WHERE ca.workspace_id = a.workspace_id AND c.workspace_id = a.workspace_id AND c.agent_id = a.id AND ca.approved
		ORDER BY ca.created_at DESC, ca.id DESC LIMIT 1) lc ON true
	WHERE a.workspace_id = $1 AND a.kind = 'agent' AND a.archived_at IS NULL`

// chatRoomsQuery reads every Room $1 is a live member of, with its tasks and what its wallet holds: its money in the
// wallet's own currency, and its credits.
const chatRoomsQuery = `SELECT r.id, r.title, r.last_activity_at,
		(SELECT count(*) FROM room_tasks t WHERE t.room_id = r.id),
		(SELECT count(*) FROM room_tasks t JOIN room_members cm ON cm.room_id = t.room_id
		   AND cm.workspace_id = t.claimant_workspace_id AND cm.removed_at IS NULL WHERE t.room_id = r.id),
		COALESCE(wa.wallet_fiat_currency, ''),
		COALESCE((SELECT sum(b.balance_minor) FROM money_accounts m JOIN money_account_balances b ON b.account_id = m.id
		          WHERE m.workspace_id = wa.workspace_id AND m.agent_id = wa.id AND m.purpose = 'agent'
		            AND m.currency = wa.wallet_fiat_currency), 0)::bigint,
		COALESCE((SELECT b.balance_ulxc FROM agent_account_balances b WHERE b.workspace_id = wa.workspace_id AND b.account = 'agent:' || wa.id), 0)::bigint
	FROM rooms r
	JOIN room_members me ON me.room_id = r.id AND me.workspace_id = $1 AND me.removed_at IS NULL
	LEFT JOIN agent_accounts wa ON wa.id = r.wallet_agent_id
	WHERE r.status <> 'closed'`

// ChatList is the chat list of workspaceID as userID sees it (their read markers count what is unread).
func (s *DualTokenStore) ChatList(ctx context.Context, workspaceID, userID string) (ChatList, error) {
	agents, err := s.chatAgents(ctx, workspaceID, userID)
	if err != nil {
		return ChatList{}, err
	}
	rooms, err := s.chatRooms(ctx, workspaceID)
	if err != nil {
		return ChatList{}, err
	}
	rows := append(agents, rooms...)
	slices.SortStableFunc(rows, func(a, b ChatRow) int {
		if w := cmp.Compare(min(b.Waiting, 1), min(a.Waiting, 1)); w != 0 {
			return w
		}
		return chatTime(b).Compare(chatTime(a))
	})
	rows = append(rows, ChatRow{Kind: ChatHelp, ID: ChatHelp, Name: chatHelpName, Line: ChatLineHelp, Preview: chatWordsHelp})
	return ChatList{Chats: rows}, nil
}

func chatTime(r ChatRow) time.Time {
	if r.At == nil {
		return time.Time{}
	}
	return *r.At
}

// chatLast is a candidate for an agent row's line: the newest wins.
type chatLast struct {
	at      time.Time
	line    string
	preview string
	author  string
	amount  *ThreadMoney
}

func (s *DualTokenStore) chatAgents(ctx context.Context, workspaceID, userID string) ([]ChatRow, error) {
	rows, err := s.pool.Query(ctx, chatAgentsQuery, workspaceID, userID)
	if err != nil {
		return nil, fmt.Errorf("economy: chat list agents: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ChatRow, error) {
		var (
			r                                     ChatRow
			created                               time.Time
			paused                                *time.Time
			hadMoney                              bool
			waitAt, msgAt, aprAt, proofAt, cardAt *time.Time
			waitULXC, waitMinor, waitFromMinor    int64
			waitCur, waitFromCur                  string
			msgAuthor, msgBody, aprState          *string
			aprULXC, aprMinor, aprFromMinor       int64
			aprCur, aprFromCur                    string
			proofSent                             []byte
			cardMerchant, cardCur                 *string
			cardMinor                             *int64
		)
		if err := row.Scan(&r.ID, &r.Name, &r.Colour, &r.Face, &r.Picture, &created, &paused, &hadMoney,
			&r.Waiting, &waitAt, &waitULXC, &waitCur, &waitMinor, &waitFromCur, &waitFromMinor,
			&msgAuthor, &msgBody, &msgAt,
			&aprState, &aprAt, &aprULXC, &aprCur, &aprMinor, &aprFromCur, &aprFromMinor,
			&proofSent, &proofAt,
			&cardMerchant, &cardMinor, &cardCur, &cardAt,
			&r.Unread); err != nil {
			return ChatRow{}, err
		}
		r.Kind = ChatAgent
		r.State = ChatStateActive
		switch {
		case paused != nil:
			r.State = ChatStatePaused
		case !hadMoney:
			r.State = ChatStateNew
		}

		// The newest item of each kind; the newest of them is the row's line unless a request waits or it is paused.
		var last []chatLast
		if msgAt != nil {
			last = append(last, chatLast{at: *msgAt, line: ChatLineMessage, preview: chatOneLine(*msgBody), author: *msgAuthor})
		}
		if aprAt != nil && *aprState != "pending" {
			m := approvalAmount(aprULXC, aprCur, aprMinor, aprFromCur, aprFromMinor)
			last = append(last, chatLast{at: *aprAt, line: ChatLineDecision, preview: chatDecisionWords(*aprState) + " · " + ChatAmount(m), amount: &m})
		}
		if proofAt != nil {
			var sent ProofSent
			if err := json.Unmarshal(proofSent, &sent); err != nil {
				return ChatRow{}, fmt.Errorf("economy: chat list payment of %s: %w", r.ID, err)
			}
			m := ThreadMoney{Minor: sent.AmountMinor, Currency: sent.Currency}
			last = append(last, chatLast{at: *proofAt, line: ChatLineReceipt, preview: chatPaidWords(m, sent.Payee.Name), amount: &m})
		}
		if cardAt != nil {
			m := ThreadMoney{Minor: *cardMinor, Currency: *cardCur}
			last = append(last, chatLast{at: *cardAt, line: ChatLineReceipt, preview: chatPaidWords(m, *cardMerchant), amount: &m})
		}
		newest := chatLast{at: created, line: ChatLineNew, preview: chatWordsNew}
		for _, l := range last {
			if newest.line == ChatLineNew || l.at.After(newest.at) {
				newest = l
			}
		}
		switch {
		case r.Waiting > 0:
			m := approvalAmount(waitULXC, waitCur, waitMinor, waitFromCur, waitFromMinor)
			newest = chatLast{at: *waitAt, line: ChatLineRequest, preview: "Needs your yes · " + ChatAmount(m), amount: &m}
		case paused != nil:
			newest = chatLast{at: *paused, line: ChatLinePaused, preview: chatWordsPaused}
		case r.State == ChatStateNew && len(last) == 0:
			newest = chatLast{at: created, line: ChatLineNew, preview: chatWordsNew}
		}
		r.Line, r.Preview, r.Author, r.Amount = newest.line, newest.preview, newest.author, newest.amount
		at := newest.at
		r.At = &at
		return r, nil
	})
}

func chatPaidWords(m ThreadMoney, payee string) string {
	if payee == "" {
		return "Paid " + ChatAmount(m)
	}
	return "Paid " + ChatAmount(m) + " to " + payee
}

func chatDecisionWords(state string) string {
	switch state {
	case "approved", "used":
		return "Approved"
	case "denied":
		return "Declined"
	}
	return "Expired"
}

func (s *DualTokenStore) chatRooms(ctx context.Context, workspaceID string) ([]ChatRow, error) {
	rows, err := s.pool.Query(ctx, chatRoomsQuery, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: chat list rooms: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ChatRow, error) {
		var (
			r          = ChatRow{Kind: ChatRoom, Line: ChatLineRoom}
			at         time.Time
			tasks      ChatTasks
			currency   string
			minor, lxc int64
		)
		if err := row.Scan(&r.ID, &r.Name, &at, &tasks.Total, &tasks.Taken, &currency, &minor, &lxc); err != nil {
			return ChatRow{}, err
		}
		held := ThreadMoney{Minor: lxc, Currency: "LXC"}
		if minor != 0 || (lxc == 0 && currency != "") {
			held = ThreadMoney{Minor: minor, Currency: currency}
		}
		r.At, r.Tasks, r.Held = &at, &tasks, &held
		r.Preview = ChatAmount(held) + " held"
		if tasks.Total > 0 {
			r.Preview = fmt.Sprintf("%d of %d tasks taken · %s", tasks.Taken, tasks.Total, r.Preview)
		}
		return r, nil
	})
}

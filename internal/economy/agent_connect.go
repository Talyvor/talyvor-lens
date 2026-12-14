package economy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_connect.go — B68.60: CONNECT AN AGENT BY SCANNING ITS CODE.
//
// An agent built elsewhere shows a code, AgentConnectCodePrefix then the base64url of a connect request and of its
// builder's Ed25519 signature over AgentConnectMessage(request), joined by a dot. The request names the agent, who
// built it and what runs it, and asks for nothing but these: its own account, its own card, to pay up to an amount on
// its own, and to read the chats it is added to. One that asks for anything else, or names any other field, is refused
// whole. A code is good for agentConnectTTL from its issued_at and connects once, anywhere.
//
// The owner's phone reads it (ReadAgentConnect) and gets exactly what to show and a challenge for that request, which
// names every ask: the request's id is the hash of all of it. ConnectAgent then takes the owner's passkey or device key
// assertion over that challenge — always: a scan never acts on its own — and in one transaction spends it and creates
// the agent in the owner's workspace with exactly the asked rules: it asks a person above the amount it may pay on its
// own, in that currency. Its card, when asked for, is issued after, with that amount as its limits. The agent never
// gets the owner's balance, their other agents or their keys: it is its own account, and its key is scoped to it.
//
// The builder takes the agent's key once (TakeAgentConnectKey), signing AgentConnectKeyMessage with the same key that
// signed the request, within agentConnectTTL of the connect. The key is minted then and never kept or shown to a chat.

// AgentConnectCodePrefix starts every agent's connect code.
const AgentConnectCodePrefix = "talyvor-agent-v1:"

// agentConnectTTL is how long a code is good for after it was issued, and how long its builder has to take the key.
const agentConnectTTL = 10 * time.Minute

// agentConnectSkew is how far ahead of Lens's clock a request's issued_at may be.
const agentConnectSkew = time.Minute

// The kinds of thing an agent may ask for; nothing else is ever given.
const (
	AgentAskAccount   = "account"    // its own account
	AgentAskCard      = "card"       // its own card
	AgentAskPay       = "pay"        // to pay up to UpToMinor of Currency on its own; above it, a person is asked
	AgentAskReadChats = "read_chats" // to read the chats its owner adds it to
)

// AgentNeverGets is what a connected agent never gets, as the sheet lists it.
var AgentNeverGets = []string{"balance", "other_agents", "face_id"}

// AgentBuilderSees is what the agent's builder learns of the owner when they take its key (TakeAgentConnectKey), as
// the sheet lists it before the owner signs.
var AgentBuilderSees = []string{"account_name"}

var (
	// ErrAgentConnectInvalid is a code that is not a connect request its builder signed.
	ErrAgentConnectInvalid = errors.New("economy: this is not an agent's code, or its builder did not sign it")
	// ErrAgentConnectAsks is a request asking for more than an agent may ask for, or naming anything else: refused whole.
	ErrAgentConnectAsks = errors.New("economy: an agent may ask only for its own account, its own card, to pay up to an amount on its own and to read the chats it is added to")
	// ErrAgentConnectExpired is a code past its ten minutes.
	ErrAgentConnectExpired = errors.New("economy: this code has expired: ask the agent for a new one")
	// ErrAgentConnectUsed is a code already connected.
	ErrAgentConnectUsed = errors.New("economy: this code has already connected its agent; a code works once")
	// ErrAgentConnectUnsigned is a connect without the owner's signature.
	ErrAgentConnectUnsigned = errors.New("economy: connecting an agent is signed with your passkey or your phone: sign this request's challenge")
	// ErrAgentConnectNoKey is a workspace with no passkey or device key to sign a connect with.
	ErrAgentConnectNoKey = errors.New("economy: connecting an agent is signed with your passkey or your phone: add one first")
	// ErrAgentConnectWaiting is the builder asking for a key its agent has not been connected for yet.
	ErrAgentConnectWaiting = errors.New("economy: the agent is not connected yet")
	// ErrAgentConnectKeyGone is the builder asking for a key that was already taken, or too late.
	ErrAgentConnectKeyGone = errors.New("economy: the agent's key was taken once already, or not within ten minutes of connecting: its owner can make a new one")
)

// AgentAsk is one thing an agent asks for. Currency and UpToMinor belong to pay alone.
type AgentAsk struct {
	Kind      string `json:"kind"`
	Currency  string `json:"currency,omitempty"`
	UpToMinor int64  `json:"up_to_minor,omitempty"`
}

// AgentConnectRequest is what a connect code holds, signed by Key.
type AgentConnectRequest struct {
	Key      string     `json:"key"` // the builder's Ed25519 public key, base64url
	Name     string     `json:"name"`
	BuiltBy  string     `json:"built_by"`
	RunsOn   string     `json:"runs_on"`
	Asks     []AgentAsk `json:"asks"`
	Nonce    string     `json:"nonce"`
	IssuedAt time.Time  `json:"issued_at"`
}

// AgentConnectView is what the owner is shown before they sign, and the challenge their signature answers.
type AgentConnectView struct {
	Request          string     `json:"request"`
	Name             string     `json:"name"`
	Label            string     `json:"label"`
	BuiltBy          string     `json:"built_by"`
	RunsOn           string     `json:"runs_on"`
	Asks             []AgentAsk `json:"asks"`
	NeverGets        []string   `json:"never_gets"`
	BuilderSees      []string   `json:"builder_sees"`
	ExpiresAt        time.Time  `json:"expires_at"`
	Challenge        string     `json:"challenge"`
	AllowCredentials []string   `json:"allow_credentials"`
}

// AgentConnected is the agent a code connected, with the rules it was given and its card when it asked for one.
type AgentConnected struct {
	Request    string        `json:"request"`
	Agent      Agent         `json:"agent"`
	Label      string        `json:"label"`
	BuiltBy    string        `json:"built_by"`
	RunsOn     string        `json:"runs_on"`
	Asks       []AgentAsk    `json:"asks"`
	Rules      AgentRules    `json:"rules"`
	Card       *ReusableCard `json:"card,omitempty"`
	CardDetail string        `json:"card_detail,omitempty"` // why the card it asked for is not issued yet
}

// AgentConnectMessage is what a builder signs: the code's prefix and the request's exact bytes.
func AgentConnectMessage(request []byte) []byte {
	return append([]byte(AgentConnectCodePrefix), request...)
}

// AgentConnectKeyMessage is what a builder signs to take request's agent key, at at (RFC 3339).
func AgentConnectKeyMessage(request, at string) []byte {
	return []byte("talyvor-agent-key-v1:" + request + ":" + at)
}

// agentConnectID names a request by the hash of its exact bytes.
func agentConnectID(request []byte) string {
	sum := sha256.Sum256(request)
	return "acr_" + hex.EncodeToString(sum[:16])
}

func agentConnectPurpose(id string) string { return "agent-connect:" + id }

// connectText is s trimmed, checked to be 1 to most characters with no control characters.
func connectText(s string, most int) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > most || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", false
	}
	return s, true
}

// ParseAgentConnectCode reads code at now: its request, checked, its builder's key and its id.
func ParseAgentConnectCode(code string, now time.Time) (AgentConnectRequest, ed25519.PublicKey, string, error) {
	var r AgentConnectRequest
	body, ok := strings.CutPrefix(strings.TrimSpace(code), AgentConnectCodePrefix)
	if !ok || len(body) > 8<<10 {
		return r, nil, "", ErrAgentConnectInvalid
	}
	reqB64, sigB64, ok := strings.Cut(body, ".")
	if !ok {
		return r, nil, "", ErrAgentConnectInvalid
	}
	raw, err1 := base64.RawURLEncoding.DecodeString(reqB64)
	sig, err2 := base64.RawURLEncoding.DecodeString(sigB64)
	if err1 != nil || err2 != nil || len(sig) != ed25519.SignatureSize {
		return r, nil, "", ErrAgentConnectInvalid
	}
	// The key is read first, alone, so nothing the request asks for is judged before its builder's signature is.
	var head struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return r, nil, "", ErrAgentConnectInvalid
	}
	key, err := base64.RawURLEncoding.DecodeString(head.Key)
	if err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, AgentConnectMessage(raw), sig) {
		return r, nil, "", ErrAgentConnectInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // anything it names beyond these is asking for more
	if err := dec.Decode(&r); err != nil {
		return r, nil, "", fmt.Errorf("%w: %v", ErrAgentConnectAsks, err)
	}
	var okName, okBuilt, okRuns bool
	r.Name, okName = connectText(r.Name, 60)
	r.BuiltBy, okBuilt = connectText(r.BuiltBy, 80)
	r.RunsOn, okRuns = connectText(r.RunsOn, 80)
	switch {
	case !okName || !okBuilt || !okRuns:
		return r, nil, "", fmt.Errorf("%w: a request names the agent, who built it and what runs it", ErrAgentConnectInvalid)
	case len(r.Nonce) < 16 || len(r.Nonce) > 100:
		return r, nil, "", fmt.Errorf("%w: a request carries a nonce of 16 to 100 characters", ErrAgentConnectInvalid)
	case r.IssuedAt.IsZero() || r.IssuedAt.After(now.Add(agentConnectSkew)):
		return r, nil, "", fmt.Errorf("%w: a request carries the time it was issued", ErrAgentConnectInvalid)
	case !now.Before(r.IssuedAt.Add(agentConnectTTL)):
		return r, nil, "", ErrAgentConnectExpired
	}
	if err := checkAgentAsks(r.Asks); err != nil {
		return r, nil, "", err
	}
	return r, key, agentConnectID(raw), nil
}

// checkAgentAsks refuses asks that name a kind an agent may not ask for, name one twice, or leave out its own account
// or the amount it may pay on its own.
func checkAgentAsks(asks []AgentAsk) error {
	seen := map[string]bool{}
	for _, a := range asks {
		if seen[a.Kind] {
			return fmt.Errorf("%w: it asks for %q twice", ErrAgentConnectAsks, a.Kind)
		}
		seen[a.Kind] = true
		switch a.Kind {
		case AgentAskAccount, AgentAskCard, AgentAskReadChats:
			if a.Currency != "" || a.UpToMinor != 0 {
				return fmt.Errorf("%w: only pay names a currency and an amount", ErrAgentConnectAsks)
			}
		case AgentAskPay:
			if a.Currency != CurrencyGBP && a.Currency != CurrencyEUR && a.Currency != CurrencyUSD {
				return fmt.Errorf("%w: it pays in GBP, EUR or USD, not %q", ErrAgentConnectAsks, a.Currency)
			}
			if a.UpToMinor <= 0 || a.UpToMinor > 1<<40 {
				return fmt.Errorf("%w: up_to_minor is a positive number of pence or cents", ErrAgentConnectAsks)
			}
		default:
			return fmt.Errorf("%w: not %q", ErrAgentConnectAsks, a.Kind)
		}
	}
	if !seen[AgentAskAccount] || !seen[AgentAskPay] {
		return fmt.Errorf("%w: it asks for its own account and the amount it may pay on its own", ErrAgentConnectAsks)
	}
	return nil
}

func agentAsk(asks []AgentAsk, kind string) (AgentAsk, bool) {
	i := slices.IndexFunc(asks, func(a AgentAsk) bool { return a.Kind == kind })
	if i < 0 {
		return AgentAsk{}, false
	}
	return asks[i], true
}

// agentConnectUsed is whether the code id has connected an agent.
func agentConnectUsed(ctx context.Context, q pgxDB, id string) error {
	var used bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_connects WHERE id = $1)`, id).Scan(&used); err != nil {
		return fmt.Errorf("economy: agent connect: %w", err)
	}
	if used {
		return ErrAgentConnectUsed
	}
	return nil
}

// ReadAgentConnect checks code for workspaceID's owner and answers what to show them, and the challenge their passkey
// or phone signs to connect it. Nothing is created.
func (s *DualTokenStore) ReadAgentConnect(ctx context.Context, workspaceID, code string) (AgentConnectView, error) {
	r, _, id, err := ParseAgentConnectCode(code, time.Now())
	if err != nil {
		return AgentConnectView{}, err
	}
	if err := agentConnectUsed(ctx, s.pool, id); err != nil {
		return AgentConnectView{}, err
	}
	keys, err := s.ListPasskeys(ctx, workspaceID)
	if err != nil {
		return AgentConnectView{}, err
	}
	var devices int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM workspace_device_keys WHERE workspace_id = $1 AND revoked_at IS NULL`,
		workspaceID).Scan(&devices); err != nil {
		return AgentConnectView{}, fmt.Errorf("economy: agent connect: %w", err)
	}
	v := AgentConnectView{Request: id, Name: r.Name, Label: ChatAgentLabel, BuiltBy: r.BuiltBy, RunsOn: r.RunsOn, Asks: r.Asks,
		NeverGets: AgentNeverGets, BuilderSees: AgentBuilderSees, ExpiresAt: r.IssuedAt.Add(agentConnectTTL), AllowCredentials: []string{}}
	for _, k := range keys {
		if k.RevokedAt == nil {
			v.AllowCredentials = append(v.AllowCredentials, k.CredentialID)
		}
	}
	if len(v.AllowCredentials) == 0 && devices == 0 {
		return AgentConnectView{}, ErrAgentConnectNoKey
	}
	v.Challenge, err = s.newChallenge(ctx, workspaceID, agentConnectPurpose(id))
	return v, err
}

// ConnectAgent connects code's agent in workspaceID, owned by ownerUserID, with a's assertion by one of the
// workspace's passkeys or device keys over ReadAgentConnect's challenge for it: the agent, with exactly the asked
// rules, and its card when it asked for one.
func (s *DualTokenStore) ConnectAgent(ctx context.Context, workspaceID, ownerUserID, code string, a *passkey.Assertion) (AgentConnected, error) {
	r, key, id, err := ParseAgentConnectCode(code, time.Now())
	if err != nil {
		return AgentConnected{}, err
	}
	if a == nil {
		return AgentConnected{}, ErrAgentConnectUnsigned
	}
	if ownerUserID == "" {
		return AgentConnected{}, ErrAgentOwnerless
	}
	pay, _ := agentAsk(r.Asks, AgentAskPay)
	wsKind, err := workspaceMoneyKind(ctx, s.pool, workspaceID)
	if err != nil {
		return AgentConnected{}, err
	}
	kind := agentKindOf(wsKind)
	fiat, err := checkWalletKind(kind, pay.Currency)
	if err != nil {
		return AgentConnected{}, err
	}
	asks, err := json.Marshal(r.Asks)
	if err != nil {
		return AgentConnected{}, err
	}
	_, readChats := agentAsk(r.Asks, AgentAskReadChats)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return AgentConnected{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockWorkspaceAgents(ctx, tx, workspaceID); err != nil {
		return AgentConnected{}, err
	}
	if err := agentConnectUsed(ctx, tx, id); err != nil {
		return AgentConnected{}, err
	}
	// Signed always, whatever the workspace holds: a workspace with no key has nothing to connect with.
	if err := looserLiveKeyFirst(ctx, tx, workspaceID); err != nil {
		return AgentConnected{}, err
	}
	if err := s.spendAssertion(ctx, tx, workspaceID, agentConnectPurpose(id), *a); err != nil {
		return AgentConnected{}, err
	}
	agent, err := createAgentTx(ctx, tx, workspaceID, r.Name, ownerUserID, kind, fiat, AgentLook{})
	if err != nil {
		return AgentConnected{}, err
	}
	rules, err := s.setAgentRulesTx(WithRulesChange(ctx, ownerUserID, "connected by scanning its code"), tx, workspaceID, agent.ID,
		AgentRules{Currency: pay.Currency, ApprovalAboveMinor: pay.UpToMinor})
	if err != nil {
		return AgentConnected{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO agent_connects (id, workspace_id, agent_id, builder_key, built_by, runs_on, asks, read_chats, connected_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, workspaceID, agent.ID, []byte(key), r.BuiltBy, r.RunsOn, string(asks), readChats, ownerUserID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // connected at the same moment elsewhere
			return AgentConnected{}, ErrAgentConnectUsed
		}
		return AgentConnected{}, fmt.Errorf("economy: agent connect: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentConnected{}, err
	}
	s.openNewAgentWallet(ctx, workspaceID, agent.ID, kind, fiat)
	out := AgentConnected{Request: id, Agent: agent, Label: ChatAgentLabel, BuiltBy: r.BuiltBy, RunsOn: r.RunsOn, Asks: r.Asks, Rules: rules}
	if _, ok := agentAsk(r.Asks, AgentAskCard); ok {
		card, err := s.IssueReusableCard(ctx, workspaceID, ReusableCard{AgentID: agent.ID, Currency: pay.Currency,
			IdempotencyKey: agentConnectPurpose(id), PerPaymentLimitMinor: pay.UpToMinor, DailyLimitMinor: pay.UpToMinor})
		if err != nil {
			slog.Warn("agent connect: card not issued", "workspace_id", workspaceID, "agent_id", agent.ID, "error", err)
			out.CardDetail = "Its card is not issued yet: issue it from the agent's page."
		} else {
			out.Card = &card
		}
	}
	return out, nil
}

// TakeAgentConnectKey is the builder of request's agent taking its key, once, with a signature by the key that signed
// the request over AgentConnectKeyMessage(request, at), at within agentConnectSkew of now. It answers the agent's
// workspace, the account's name, and the agent's id and name; the caller mints the key. The code is a bearer until it
// connects — whoever scans it first connects it — so the builder is told whose account it joined, to check before use;
// the owner was shown that (AgentBuilderSees) before they signed.
func (s *DualTokenStore) TakeAgentConnectKey(ctx context.Context, request, at, signature string) (workspaceID, account, agentID, name string, err error) {
	when, err := time.Parse(time.RFC3339, at)
	sig, sigErr := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || sigErr != nil || time.Since(when).Abs() > agentConnectSkew {
		return "", "", "", "", fmt.Errorf("%w: sign the request's id and the time now (RFC 3339), within a minute", ErrAgentConnectInvalid)
	}
	var key []byte
	var connectedAt time.Time
	var given *time.Time
	err = s.pool.QueryRow(ctx, `SELECT c.workspace_id, COALESCE(w.name, ''), c.agent_id, a.name, c.builder_key, c.connected_at, c.key_given_at
		FROM agent_connects c JOIN agent_accounts a ON a.id = c.agent_id LEFT JOIN workspaces w ON w.id = c.workspace_id WHERE c.id = $1`, request).
		Scan(&workspaceID, &account, &agentID, &name, &key, &connectedAt, &given)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", "", ErrAgentConnectWaiting
	}
	if err != nil {
		return "", "", "", "", fmt.Errorf("economy: agent connect: %w", err)
	}
	if !ed25519.Verify(key, AgentConnectKeyMessage(request, at), sig) {
		return "", "", "", "", ErrAgentConnectInvalid
	}
	if given != nil || time.Since(connectedAt) > agentConnectTTL {
		return "", "", "", "", ErrAgentConnectKeyGone
	}
	tag, err := s.pool.Exec(ctx, `UPDATE agent_connects SET key_given_at = now() WHERE id = $1 AND key_given_at IS NULL`, request)
	if err != nil {
		return "", "", "", "", fmt.Errorf("economy: agent connect: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", "", "", "", ErrAgentConnectKeyGone
	}
	return workspaceID, account, agentID, name, nil
}

// agentReadsChats refuses adding agentID to a chat when it was connected by a code that did not ask to read chats.
func agentReadsChats(ctx context.Context, tx pgx.Tx, agentID string) error {
	var reads bool
	err := tx.QueryRow(ctx, `SELECT read_chats FROM agent_connects WHERE agent_id = $1`, agentID).Scan(&reads)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && reads) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	return ErrChatAgentNoChats
}

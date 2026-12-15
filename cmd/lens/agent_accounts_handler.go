package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/market"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/holdings"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/storedanswers"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B19.1 — AGENT ACCOUNTS: every agent has its own balance (internal/economy/agent_accounts.go).
//
//	GET  /v1/workspaces/{wsID}/agents                        the agents, their balances, reconciled with the workspace
//	POST /v1/workspaces/{wsID}/agents             {"name"}   create an agent
//	POST /v1/workspaces/{wsID}/agents/{id}/keys   {"name"}   issue the agent a proxy key of its own
//	POST /v1/workspaces/{wsID}/agents/{id}/fund     {"amount_ulxc"}   move the workspace's LXC to the agent
//	POST /v1/workspaces/{wsID}/agents/{id}/withdraw {"amount_ulxc"}   take it back
//
// B57.12 — one agent's page in one read:
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/summary   owner only: the agent, its safe to spend, month, approvals waiting,
//	                                                  newest statement lines, rules version, card and currency accounts,
//	                                                  every figure from one snapshot, with as_of
//
// B19.2 — each agent's spending rules, and the approvals its rules ask a person for:
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/rules              the agent's rules
//	PUT  /v1/workspaces/{wsID}/agents/{id}/rules   {rules}    replace them (economy.AgentRules)
//	POST /v1/workspaces/{wsID}/agents/{id}/rules/simulate {"amount_ulxc", "model"?, "provider"?, "payee"?, "licence"?, "at"?}
//	                                                           B28.306: would the rules let it through? allowed,
//	                                                           refused or approval_required, and why; moves nothing
//	GET  /v1/workspaces/{wsID}/agents/{id}/rules/history      B28.307: every version of the rules, newest first,
//	                                                           with who changed them and how
//	POST /v1/workspaces/{wsID}/agents/{id}/rules/rollback {"version"}   put the rules back exactly as they were
//	                                                           then; the rollback is a new version
//	GET  /v1/workspaces/{wsID}/agents/{id}/rules/boosts       B28.308: the limits raised for now, and until when
//	POST /v1/workspaces/{wsID}/agents/{id}/rules/boosts {"rule", "value", "until"}   raise a limit until a time,
//	                                                           after which it is the rules' again by itself
//	DELETE /v1/workspaces/{wsID}/agents/{id}/rules/boosts/{rule}   end a boost before its time
//	POST /v1/workspaces/{wsID}/agents/{id}/rules/challenge {"rules"}|{"rollback_to"}|{"template"}|{"boost"}
//	                                                           B55.13: {looser, changes, challenge, allow_credentials};
//	                                                           a looser save, rollback, template or boost then carries
//	                                                           {"assertion"} over the challenge once the workspace has a key
//	GET  /v1/workspaces/{wsID}/agents/approvals                requests that needed approval, newest first;
//	                                                           a payment's names its payee and memo (B23.5);
//	                                                           B28.476: an agent's own key gets only its own agent's,
//	                                                           and those of the agent it approves for (B45.28)
//	POST /v1/workspaces/{wsID}/agents/approvals/{id}/approve   let that request through, once; with
//	                                                           {"always_allow": {"amount_ulxc", "per": "day"|"month"}} (B41.104)
//	                                                           also let the agent pay that payee up to it without approval
//	POST /v1/workspaces/{wsID}/agents/approvals/{id}/deny      refuse it; {"reason"} (up to 200 characters, B55.18) is
//	                                                           told to the agent, whose identical request is refused
//	                                                           without asking again for the approval life (24 hours)
//	                                                           B59.22: a 3-D Secure challenge (kind card_challenge) is
//	                                                           decided only with {"assertion"}, whatever the workspace's keys,
//	                                                           and the answer goes back to the card's issuer
//
// B19.3 — one company's agents pay each other, inside the closed loop:
//
//	POST /v1/workspaces/{wsID}/agents/{id}/pay  {"to_agent_id", "amount_ulxc", "memo"}   by the paying agent's own key, or the owner
//	                                            (to another company's agent: through the marketplace, on the monthly bill — B19.15)
//	GET  /v1/workspaces/{wsID}/agents/{id}/statement?limit=   the agent's account, newest first (default and at most 1000)
//
// B19.5 — statements an enterprise can audit (internal/economy/agent_statements.go), for the period
// [from, to), as JSON, CSV, (B28.328) a PDF to download or (B28.329) a double-entry journal for an accounting package:
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/statement?from=&to=&format=json|csv|pdf|journal   one agent's account
//	GET  /v1/workspaces/{wsID}/agents/statement?from=&to=&format=json|csv|pdf|journal        every agent wallet in the workspace
//
// from and to are RFC 3339 times or YYYY-MM-DD dates (midnight UTC); from defaults to the start of the
// current month and to to now, so September is from=2026-09-01&to=2026-10-01. On an agent's route any of
// the three, group or cursor asks for the period statement; with none it is the newest-first list above.
// B57.13: group=day makes each model's questions on a day one line, its fees the line under it (the agent's
// rules' time zone, else UTC; the workspace's, UTC), and limit= and cursor= page the lines newest first. Pass the
// first page's to with every cursor. The CSV, the PDF and the journal are always one row per posting.
//
// B28.326 — one agent's spend by day, model and destination (internal/economy/agent_analytics.go), for the same
// [from, to) as its statement; days are its rules' time zone's, else UTC's:
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/analytics?from=&to=   buckets whose out_ulxc sum to the statement's
//
// B19.6 — unusual spend is flagged, an agent can be paused, and the month-end is forecast
// (internal/economy/agent_alerts.go states the rule):
//
//	GET  /v1/workspaces/{wsID}/agents/alerts                 unusual-spend alerts, newest first
//	GET  /v1/workspaces/{wsID}/agents/forecast?at=           each agent's and the workspace's month-end spend
//	                                                          B50.24: an agent's own key gets only its own entry, here, on
//	                                                          …/alerts and on the book (GET …/agents)
//	GET  /v1/workspaces/{wsID}/agents/safe-to-spend?at=      B41.105: each agent's and the company's safe to spend
//	                                                          this month, per currency (internal/economy/safe_to_spend.go)
//	                                                          B50.23: an agent's own key gets only its own entry
//	GET  /v1/workspaces/{wsID}/agents/briefing?at=           B41.106: the owner's daily briefing — approvals waiting, what is
//	                                                          blocked, bills due this week, yesterday's spend (internal/economy/briefing.go)
//	POST /v1/workspaces/{wsID}/agents/{id}/pause  {"reason"}  refuse its every movement until resumed
//	POST /v1/workspaces/{wsID}/agents/{id}/resume
//
// B19.7 — one switch pauses every agent, effective on each one's next request, buffered or streamed:
//
//	POST /v1/workspaces/{wsID}/agents/pause-all  {"reason"}   every agent, those created later included
//	POST /v1/workspaces/{wsID}/agents/resume-all              lifts it; an agent paused on its own stays paused
//	POST /v1/workspaces/{wsID}/agents/{agentID}/resume/challenge, …/agents/resume-all/challenge
//	                                                           B41.108: once the workspace has a passkey or device key,
//	                                                           resume and resume-all take {"assertion"} over this challenge
//
// B28.337 — a ceiling on what all the agents together spend in a month (UTC); the movement that would pass it is
// refused and writes nothing, and every agent is paused (the reason names the ceiling) until resume-all:
//
//	GET  /v1/workspaces/{wsID}/agents/fleet-ceiling             {"monthly_ceiling_ulxc" (0: none), "spent_ulxc", "month_from", "reached", "all_paused", "all_paused_reason"}
//	PUT  /v1/workspaces/{wsID}/agents/fleet-ceiling             {"monthly_ceiling_ulxc", "assertion"}: setting or lowering it is instant;
//	                                                           raising or clearing (0) it takes {"assertion"} over …/challenge's challenge
//	POST /v1/workspaces/{wsID}/agents/fleet-ceiling/challenge   {"monthly_ceiling_ulxc"} → {"looser", "challenge", "allow_credentials"}
//
// B19.8 — scheduled payments and automatic top-ups (internal/economy/agent_schedules.go), run every minute:
//
//	POST   /v1/workspaces/{wsID}/agents/{id}/schedules  {"to_agent_id", "amount_ulxc", "memo", "every", "first_run_at"}
//	       — or a standing order to a saved outside payee (B30.18): {"to_payee_id", "amount_minor", "currency", "end_at"}
//	GET    /v1/workspaces/{wsID}/agents/schedules                  the workspace's schedules
//	GET    /v1/workspaces/{wsID}/agents/schedules/{sid}/runs       each tick, paid, refused or skipped, newest first
//	POST   /v1/workspaces/{wsID}/agents/schedules/{sid}/skip       skip its next tick
//	PATCH  /v1/workspaces/{wsID}/agents/schedules/{sid}  {"to_agent_id" | "to_payee_id", "amount_ulxc" | "amount_minor", "memo",
//	       "every", "next_run_at", "end_at"}   B28.347: edit it; an absent field is kept, the next tick never moved into the past
//	POST   /v1/workspaces/{wsID}/agents/schedules/{sid}/pause      B28.347: no tick runs, nothing is paid, until it is resumed
//	POST   /v1/workspaces/{wsID}/agents/schedules/{sid}/resume     from its next tick still to come; the ones missed are not paid
//	POST   /v1/workspaces/{wsID}/agents/{id}/schedules/challenge   B28.477: once the workspace has a passkey or device key,
//	POST   /v1/workspaces/{wsID}/agents/schedules/{sid}/challenge  creating a schedule, an edit that lets it pay more
//	POST   /v1/workspaces/{wsID}/agents/schedules/{sid}/resume/challenge   (another payee, a bigger amount, a faster
//	       cadence, a later end) and resuming one take {"assertion"} over the challenge for that same body
//	DELETE /v1/workspaces/{wsID}/agents/schedules/{sid}            stop it
//	PUT    /v1/workspaces/{wsID}/agents/{id}/topup  {"below_ulxc", "to_ulxc"}   below one, back up to the other
//	GET    /v1/workspaces/{wsID}/agents/{id}/topup
//	DELETE /v1/workspaces/{wsID}/agents/{id}/topup
//
// B19.16 — approvals signed with a passkey, and a web push when one is filed (economy/agent_approval_auth.go).
// Once a workspace has a passkey, approve and deny take {"assertion": {credential_id, client_data_json,
// authenticator_data, signature}} over the approval's challenge; all four are base64url.
//
//	POST   /v1/workspaces/{wsID}/agents/passkeys/challenge           a registration challenge and the RP ID
//	POST   /v1/workspaces/{wsID}/agents/passkeys   {credential_id, name, public_key (SPKI), client_data_json, authenticator_data}
//	GET    /v1/workspaces/{wsID}/agents/passkeys
//	DELETE /v1/workspaces/{wsID}/agents/passkeys/{credentialID}      B55.15: removed at once, unless it is the last key or owns an agent's account (409)
//	GET    /v1/workspaces/{wsID}/agents/keys                         B55.15: every active passkey and phone key
//	POST   /v1/workspaces/{wsID}/agents/approvals/{id}/challenge     the challenge an approval's decision is signed over, and the approval
//	POST   /v1/workspaces/{wsID}/agents/approvals/challenge  {approval_ids, decision}   B41.204: one challenge for several
//	POST   /v1/workspaces/{wsID}/agents/approvals/decide  {approval_ids, decision, assertion, reason?}   decides them all, or
//	                                                       none; a decline's reason as on .../deny (B55.18)
//	GET    /v1/workspaces/{wsID}/agents/push/public-key              the VAPID key a browser subscribes with
//	POST   /v1/workspaces/{wsID}/agents/push/subscriptions  {endpoint, keys: {p256dh, auth}}   a device to tell
//	DELETE /v1/workspaces/{wsID}/agents/push/subscriptions  {endpoint}
//
// B19.11 — every agent is owned by the person who created it (its record's owner_user_id; an admin names
// one). An agent with no owner — made before owners were recorded — cannot be funded, topped up or paid
// until a person claims it; each agent's "verified" follows its owner's workspace's verification.
//
//	POST /v1/workspaces/{wsID}/agents/{id}/claim             the signed-in person becomes its owner
//
// B28.29 — rule templates a new agent can start from (internal/economy/agent_rule_templates.go). Each names
// every rule, so applying one replaces the agent's rules whole and it then holds exactly the template:
//
//	GET  /v1/workspaces/{wsID}/agents/rule-templates                 support-bot, researcher, coder
//	POST /v1/workspaces/{wsID}/agents/{id}/rules/template {"template"}   apply one; returns the rules
//	POST /v1/workspaces/{wsID}/agents  {"name", "template"}          create an agent that starts from one
//
// B46.4 — every agent has its own USDC wallet on the money layer (internal/economy/agent_wallets.go):
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/wallet   its balance and the address that pays into it; mode TEST and a
//	                                                notice while the sandbox made the address up
//
// B48.1 — an agent is fiat, crypto or both, and owns one wallet of each kind it is (agent_wallet_kinds.go):
//
//	POST /v1/workspaces/{wsID}/agents  {"name", "wallet_kind"?: "fiat"|"crypto"|"both", "fiat_currency"?: "GBP"|"EUR"|"USD"}
//	                                                     create an agent of a kind (default the workspace's, B59.6;
//	                                                     fiat wallet in EUR); 409 wrong_money_kind outside it
//	GET  /v1/workspaces/{wsID}/agents/{id}/wallets       its wallets, their balances and how to pay into each
//	PUT  /v1/workspaces/{wsID}/agents/{id}/wallet-kind  {"wallet_kind", "fiat_currency"?}   add or remove a kind:
//	                                                     409 while a wallet it would close holds money
//	GET  /v1/workspaces/{wsID}/agents/owner-wallets      the owner's wallet in each asset their agents use
//
// B48.2 — a crypto agent's wallet is its own smart account, owned by the person (agent_smart_accounts.go):
//
//	POST /v1/workspaces/{wsID}/agents/{id}/smart-account/challenge  {"credential_id"|"device_id", "recovery_address"?}
//	                                                     B50.25: the challenge that passkey or device key signs
//	POST /v1/workspaces/{wsID}/agents/{id}/smart-account  {"credential_id"|"device_id", "recovery_address"?, "assertion"}
//	                                                     make it, owned by that passkey or device key, the agent's key
//	                                                     made in the provider's enclave; 503 until a provider holds keys;
//	                                                     403 without that key's signature over the challenge
//	GET  /v1/workspaces/{wsID}/agents/{id}/smart-account  its address (the same on every chain), its owners, and its
//	                                                     Solana wallet, held for the agent by the same provider
//
// B48.3 — the owner's limits on what a crypto agent's key may pay, and an instant freeze (agent_spend_permissions.go):
//
//	POST /v1/workspaces/{wsID}/agents/{id}/spend-permission/prepare  {permission}  its canonical JSON and the challenge
//	                                                     the passkey that owns the agent's account signs
//	PUT  /v1/workspaces/{wsID}/agents/{id}/spend-permission  {"canonical", "assertion"}  keep it, signed; changing it is
//	                                                     signing the next one, revoking it signing one with no tokens
//	GET  /v1/workspaces/{wsID}/agents/{id}/spend-permission  the permission in force, and whether the agent is frozen
//	POST /v1/workspaces/{wsID}/agents/{id}/freeze        the gate refuses everything for the agent at once; answers the
//	                                                     call the person's passkey signs to take its key off chain
//
// B48.4 — the networks and tokens a full wallet holds (agent_crypto_balances.go, internal/money/holdings):
//
//	GET  /v1/workspaces/{wsID}/agents/{id}/crypto-balances?currency=GBP|EUR|USD   its balances per token on Base,
//	                                                     Ethereum, Arbitrum, Optimism, Polygon and Solana, valued in
//	                                                     the owner's currency; tokens off the verified list under
//	                                                     Other, spam hidden, tokens their country bars not offered
//
// B48.15 — recovery, rotation, lockdown and sweep (agent_recovery.go); each change answers the account's call that
// makes it on chain:
//
//	POST /v1/workspaces/{wsID}/agents/{id}/recovery-signer/challenge  {"recovery_address"}  the challenge the passkey
//	                                                     that owns the account signs to add a recovery signer
//	PUT  /v1/workspaces/{wsID}/agents/{id}/recovery-signer  {"recovery_address", "assertion"}  add it
//	POST /v1/workspaces/{wsID}/agents/{id}/recover/challenge  {"credential_id" | "device_id"}  the message, naming the
//	                                                     account and that passkey, the recovery signer signs to put it
//	                                                     in the lost one's place, and its challenge
//	POST /v1/workspaces/{wsID}/agents/{id}/recover       {"credential_id" | "device_id", "challenge", "signature"}
//	POST /v1/workspaces/{wsID}/agents/{id}/rotate-signer the provider's next key signs for the agent from now on
//	POST /v1/workspaces/{wsID}/agents/lockdown           freeze every agent at once; the calls each agent's key signs; 207 names any it could not
//	POST /v1/workspaces/{wsID}/agents/{id}/sweep         {"network", "to"}  the call that pays everything the account
//	                                                     holds there to the person's own wallet, for their passkey
//
// B48.5 — agents never need the network's coin: a paymaster pays their network fees within the workspace's budget
// for them on each chain (internal/economy/gas_budgets.go):
//
//	GET  /v1/workspaces/{wsID}/agents/gas-budget?chain_id=8453   the budget, what is held and charged, what is left,
//	                                                     and whether the owner was asked to top it up; a chain no
//	                                                     paymaster serves is 400
//	POST /v1/workspaces/{wsID}/agents/gas-budget/top-up  {"chain_id", "wei"}   Talyvor's admin adds to it: Talyvor
//	                                                     pays what it sponsors, so an owner cannot until a top-up
//	                                                     is paid for (403)
//
// B48.8 — topping up and cashing out an agent's wallet (agent_wallet_moves.go); each is quoted — rate, the partner's
// fee and what it buys — then confirmed once, and shows in both wallets' history:
//
//	POST /v1/workspaces/{wsID}/agents/{id}/wallet-moves/quote  {"route": "wallet"|"card"|"bank_transfer"|"convert"|"cash_out",
//	                                                     "amount_minor", "currency", "from_agent_id"?, "payee_id"?, "to_currency"?}
//	POST /v1/workspaces/{wsID}/agents/{id}/wallet-moves/{moveID}/challenge B48.42: what a cash-out's or convert's
//	                                                     confirm is signed over, by a passkey or the phone's key
//	POST /v1/workspaces/{wsID}/agents/{id}/wallet-moves/{moveID}/confirm   {"assertion"?} make it, once; 409 when expired
//	                                                     or refused; a cash-out or convert 403 unsigned once the
//	                                                     workspace has a passkey or device key.
//	                                                     Once money has left, a refusal holds it (status held), and
//	                                                     confirming again carries it on to its end
//	POST /v1/workspaces/{wsID}/agents/{id}/wallet-moves/{moveID}/return    a held move's money, given back by the ramp
//	                                                     that has not executed it; 409 when it cannot be
//	GET  /v1/workspaces/{wsID}/agents/{id}/wallet-moves     its top-ups, cash-outs and moves to the owner's other agents
//	GET  /v1/workspaces/{wsID}/agents/owner-wallets/moves   what left the owner's own wallets
//
// B28.298 — an agent's lifecycle (internal/economy/agent_lifecycle.go):
//
//	PATCH /v1/workspaces/{wsID}/agents/{id}   {"name"?, "description"?, "colour"?, "face"?, "picture"?, "role"?,
//	                                          "role_word"?}   rename it, describe it, change its face (B57.10), its
//	                                          picture or what it does (B61.35); "ends_at" sets its end date, null
//	                                          clears it (B28.311): at it the agent is paused and its whole balance
//	                                          goes back to the workspace in one withdraw entry; returns the agent.
//	                                          A later date or none takes {"assertion"} over …/end-date/challenge
//	POST  /v1/workspaces/{wsID}/agents/{id}/end-date/challenge   {"ends_at": "<RFC 3339 time>" or null} — the
//	                                          challenge giving it exactly that later end date, or none, is signed over
//	POST  /v1/workspaces/{wsID}/agents/{id}/archive   retire it: its whole balance back to the workspace in one
//	                                                  withdraw entry, its keys revoked, its top-up and schedules
//	                                                  stopped; it is listed with archived_at from then on
//
// Mounted in the authed group, so {wsID} is bound to the caller's credential. Moving money, creating
// agents and issuing keys take the workspace's owner or an admin; reading takes any of its credentials.

type agentBank interface {
	CreateAgentOfKind(ctx context.Context, workspaceID, name, ownerUserID, kind, fiat string, look economy.AgentLook) (economy.Agent, error)
	AgentWallets(ctx context.Context, workspaceID, agentID string) (economy.AgentWallets, error)
	SetAgentWalletKind(ctx context.Context, workspaceID, agentID, kind, fiat string) (economy.AgentWallets, error)
	OwnerWallets(ctx context.Context, workspaceID string) (economy.AgentWallets, error)
	SmartAccountChallenge(ctx context.Context, workspaceID, agentID string, r economy.SmartAccountOwnerRequest) (challenge string, credentialIDs []string, err error)
	CreateAgentSmartAccount(ctx context.Context, workspaceID, agentID string, r economy.SmartAccountOwnerRequest) (economy.AgentSmartAccount, error)
	AgentSmartAccount(ctx context.Context, workspaceID, agentID string) (economy.AgentSmartAccount, error)
	PrepareSpendPermission(ctx context.Context, workspaceID, agentID string, p smartaccount.Permission) (string, string, error)
	SetSpendPermission(ctx context.Context, workspaceID, agentID, by, canonical string, a *passkey.Assertion) (economy.SpendPermission, error)
	AgentSpendPermission(ctx context.Context, workspaceID, agentID string) (economy.SpendPermission, error)
	FreezeAgent(ctx context.Context, workspaceID, agentID, by string) (economy.AgentFreeze, error)
	RecoverySignerChallenge(ctx context.Context, workspaceID, agentID, recovery string) (string, []string, error)
	AddRecoverySigner(ctx context.Context, workspaceID, agentID, by, recovery string, a *passkey.Assertion) (economy.OwnerChange, error)
	RecoveryChallenge(ctx context.Context, workspaceID, agentID string, r economy.SmartAccountOwnerRequest) (string, string, error)
	RecoverAgentOwner(ctx context.Context, workspaceID, agentID, by string, r economy.SmartAccountOwnerRequest, challenge, signature string) (economy.OwnerChange, error)
	RotateAgentSigner(ctx context.Context, workspaceID, agentID, by string) (economy.OwnerChange, error)
	LockdownAgents(ctx context.Context, workspaceID, by string) (economy.Lockdown, error)
	AgentSweepCall(ctx context.Context, workspaceID, agentID, network, to string) (economy.AgentSweep, error)
	AgentCryptoBalances(ctx context.Context, workspaceID, agentID, currency string) (holdings.Statement, error)
	WalletStatement(ctx context.Context, workspaceID, agentID string, from, to time.Time) (economy.WalletStatement, error)
	WalletActivity(ctx context.Context, workspaceID, agentID string, limit int) ([]economy.WalletLine, error)
	WalletTaxExport(ctx context.Context, workspaceID string, from, to time.Time) (economy.TaxExport, error)
	WorkspaceGasBudget(ctx context.Context, workspaceID string, chainID int64) (economy.GasBudget, error)
	TopUpGasBudget(ctx context.Context, workspaceID string, chainID, wei int64, userID string) (economy.GasBudget, error)
	QuoteWalletMove(ctx context.Context, workspaceID, agentID string, r economy.WalletMoveRequest, by string, workspaceOwner bool) (economy.WalletMove, error)
	WalletMoveChallenge(ctx context.Context, workspaceID, agentID, id, by string, workspaceOwner bool) (string, []string, error)
	ConfirmWalletMove(ctx context.Context, workspaceID, agentID, id, by string, workspaceOwner bool, a *passkey.Assertion) (economy.WalletMove, error)
	ReturnWalletMove(ctx context.Context, workspaceID, agentID, id, by string, workspaceOwner bool) (economy.WalletMove, error)
	WalletMoves(ctx context.Context, workspaceID, agentID string) ([]economy.WalletMove, error)
	WalletMove(ctx context.Context, workspaceID, agentID, id, by string) (economy.WalletMove, error)
	UpdateAgent(ctx context.Context, workspaceID, agentID string, c economy.AgentChange) (economy.Agent, error)
	ArchiveAgent(ctx context.Context, workspaceID, agentID string) (economy.AgentArchive, error)
	ClaimAgent(ctx context.Context, workspaceID, agentID, userID string) error
	AttachAgentKey(ctx context.Context, workspaceID, agentID, scopedKeyID string) error
	FundAgent(ctx context.Context, workspaceID, agentID string, amount int64) (int64, error)
	WithdrawAgent(ctx context.Context, workspaceID, agentID string, amount int64) (int64, error)
	AgentBook(ctx context.Context, workspaceID string) (economy.AgentBook, error)
	ConnectLive(ctx context.Context, workspaceID, agentID, userID, clientID string, issuedAt time.Time) error
	SetAgentRules(ctx context.Context, workspaceID, agentID string, r economy.AgentRules) (economy.AgentRules, error)
	GetAgentRules(ctx context.Context, workspaceID, agentID string) (economy.AgentRules, error)
	AgentWallet(ctx context.Context, workspaceID, agentID string) (economy.AgentWallet, error)
	SimulateAgentRules(ctx context.Context, workspaceID, agentID string, in economy.SimulatedRequest) (economy.RuleSimulation, error)
	AgentRulesHistory(ctx context.Context, workspaceID, agentID string) ([]economy.AgentRulesVersion, error)
	RollbackAgentRules(ctx context.Context, workspaceID, agentID string, version int) (economy.AgentRules, error)
	AgentBoosts(ctx context.Context, workspaceID, agentID string) ([]economy.AgentRuleBoost, error)
	BoostAgentRule(ctx context.Context, workspaceID, agentID string, b economy.AgentRuleBoost) (economy.AgentRuleBoost, error)
	RulesChallenge(ctx context.Context, workspaceID, agentID string, p economy.RulesProposal) (economy.RulesJudgement, error)
	ChangeAgentRules(ctx context.Context, workspaceID, agentID string, p economy.RulesProposal, a *passkey.Assertion) (economy.AgentRules, error)
	ProposeAgentRules(ctx context.Context, workspaceID, agentID string, rules economy.AgentRules) (economy.FiledRules, error)
	RulesProposalChallenge(ctx context.Context, workspaceID, agentID, proposalID string) (economy.RulesJudgement, economy.AgentRules, error)
	ApproveRulesProposal(ctx context.Context, workspaceID, agentID, proposalID string, a *passkey.Assertion) (economy.AgentRules, error)
	RulesProposals(ctx context.Context, workspaceID, agentID string) ([]economy.FiledRules, error)
	DeclineRulesProposal(ctx context.Context, workspaceID, agentID, proposalID string) error
	BoostAgentRuleSigned(ctx context.Context, workspaceID, agentID string, b economy.AgentRuleBoost, a *passkey.Assertion) (economy.AgentRuleBoost, error)
	EndAgentBoost(ctx context.Context, workspaceID, agentID, rule string) error
	ListAgentApprovals(ctx context.Context, workspaceID string) ([]economy.AgentApproval, error)
	DecideAgentApproval(ctx context.Context, workspaceID, approvalID string, approve bool) (economy.AgentApproval, error)
	DecideAgentApprovalSigned(ctx context.Context, workspaceID, approvalID string, approve bool, allow *economy.PayeeAllowance, a passkey.Assertion) (economy.AgentApproval, error)
	DecideCardChallenge(ctx context.Context, workspaceID, approvalID string, approve bool, a *passkey.Assertion) (economy.AgentApproval, error)
	AllowPayee(ctx context.Context, workspaceID, approvalID string, a economy.PayeeAllowance) (economy.AgentRules, error)
	PayAgent(ctx context.Context, workspaceID, fromAgentID, toAgentID string, amount int64, memo string) (economy.AgentPayment, error)
	PayAgentMoney(ctx context.Context, workspaceID, fromAgentID string, in economy.AgentMoneyPayment) (economy.AgentMoneyPayment, error)
	AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error)
	AgentStatement(ctx context.Context, workspaceID, agentID string, limit int) ([]economy.AgentStatementLine, error)
	AgentPeriodStatement(ctx context.Context, workspaceID, agentID string, from, to time.Time) (economy.Statement, error)
	WorkspaceAgentStatement(ctx context.Context, workspaceID string, from, to time.Time) (economy.Statement, error)
	AgentSpendAnalytics(ctx context.Context, workspaceID, agentID string, from, to time.Time, zone *time.Location) (economy.SpendAnalytics, error)
	PauseAgent(ctx context.Context, workspaceID, agentID, reason string) error
	PauseAllAgents(ctx context.Context, workspaceID, reason string) error
	ResumeAllAgents(ctx context.Context, workspaceID string) error
	GetFleetCeiling(ctx context.Context, workspaceID string) (economy.FleetCeiling, error)
	FleetCeilingChallenge(ctx context.Context, workspaceID string, ceiling int64) (economy.FleetCeilingJudgement, error)
	SetFleetCeiling(ctx context.Context, workspaceID string, ceiling int64, a *passkey.Assertion) (economy.FleetCeiling, error)
	CreateAgentSchedule(ctx context.Context, workspaceID, fromAgentID, toAgentID string, amount int64, memo, every string, firstRunAt time.Time) (economy.AgentSchedule, error)
	CreateAgentListingSchedule(ctx context.Context, workspaceID, fromAgentID, listingID string, amount int64, memo, every string, firstRunAt time.Time) (economy.AgentSchedule, error)
	CreateStandingOrder(ctx context.Context, workspaceID, fromAgentID, payeeID string, amountMinor int64, currency, memo, every string, firstRunAt time.Time, endAt *time.Time) (economy.AgentSchedule, error)
	CreateCryptoStandingOrder(ctx context.Context, workspaceID, fromAgentID, to, network string, amountMinor int64, memo, every string, firstRunAt time.Time, endAt *time.Time) (economy.AgentSchedule, error)
	SkipAgentScheduleTick(ctx context.Context, workspaceID, scheduleID string) (economy.AgentSchedule, error)
	EditAgentSchedule(ctx context.Context, workspaceID, scheduleID string, e economy.ScheduleEdit, now time.Time, a *passkey.Assertion) (economy.AgentSchedule, error)
	PauseAgentSchedule(ctx context.Context, workspaceID, scheduleID string) (economy.AgentSchedule, error)
	ResumeAgentSchedule(ctx context.Context, workspaceID, scheduleID string, now time.Time, a *passkey.Assertion) (economy.AgentSchedule, error)
	// B28.477: creating a schedule, an edit that lets it pay more and resuming one are signed once the workspace has a key.
	AuthorizeScheduleCreate(ctx context.Context, workspaceID, fromAgentID string, in economy.ScheduleCreate, a *passkey.Assertion) error
	ScheduleCreateChallenge(ctx context.Context, workspaceID, fromAgentID string, in economy.ScheduleCreate) (challenge string, credentialIDs []string, err error)
	ScheduleEditChallenge(ctx context.Context, workspaceID, scheduleID string, e economy.ScheduleEdit) (challenge string, credentialIDs []string, err error)
	ScheduleResumeChallenge(ctx context.Context, workspaceID, scheduleID string) (challenge string, credentialIDs []string, err error)
	ListAgentSchedules(ctx context.Context, workspaceID string) ([]economy.AgentSchedule, error)
	ListAgentScheduleRuns(ctx context.Context, workspaceID, scheduleID string) ([]economy.AgentScheduleRun, error)
	CancelAgentSchedule(ctx context.Context, workspaceID, scheduleID string) error
	CreatePromptSchedule(ctx context.Context, workspaceID, agentID, prompt, provider, model, every string, firstRunAt time.Time) (economy.PromptSchedule, error)
	AgentKey(ctx context.Context, workspaceID, agentID string) (string, error)
	ListPromptSchedules(ctx context.Context, workspaceID string) ([]economy.PromptSchedule, error)
	StopPromptSchedule(ctx context.Context, workspaceID, scheduleID string) error
	AgentMayRun(ctx context.Context, workspaceID, agentID string) error
	SetAgentTopUp(ctx context.Context, workspaceID, agentID string, belowULXC, toULXC int64) (economy.AgentTopUp, error)
	GetAgentTopUp(ctx context.Context, workspaceID, agentID string) (economy.AgentTopUp, bool, error)
	RemoveAgentTopUp(ctx context.Context, workspaceID, agentID string) error
	AuthorizeApprovalDecision(ctx context.Context, workspaceID, approvalID string, allow *economy.PayeeAllowance, a *passkey.Assertion) error
	PasskeyRegistrationChallenge(ctx context.Context, workspaceID string) (challenge, rpID string, err error)
	RegisterPasskey(ctx context.Context, workspaceID, name string, r passkey.Registration, a *passkey.Assertion) (economy.Passkey, error)
	ListPasskeys(ctx context.Context, workspaceID string) ([]economy.Passkey, error)
	RemovePasskey(ctx context.Context, workspaceID, credentialID, by string) error
	ListKeys(ctx context.Context, workspaceID string) ([]economy.Key, error)
	ApprovalChallenge(ctx context.Context, workspaceID, approvalID string, allow *economy.PayeeAllowance) (challenge string, credentialIDs []string, err error)
	GetAgentApproval(ctx context.Context, workspaceID, approvalID string) (economy.AgentApproval, error)
	GetAgentApprover(ctx context.Context, workspaceID, agentID string) (economy.AgentApprover, error) // B28.476
	BatchApprovalChallenge(ctx context.Context, workspaceID string, ids []string, approve bool) (challenge string, credentialIDs []string, err error)
	DecideAgentApprovals(ctx context.Context, workspaceID string, ids []string, approve bool, a *passkey.Assertion) ([]economy.AgentApproval, error)
	PushPublicKey() (string, bool)
	SavePushSubscription(ctx context.Context, workspaceID, endpoint, p256dh, auth string) error
	DeletePushSubscription(ctx context.Context, workspaceID, endpoint string) error
	ResumeAgent(ctx context.Context, workspaceID, agentID string) error
	ResumeChallenge(ctx context.Context, workspaceID, agentID string) (challenge string, credentialIDs []string, err error)
	AuthorizeResume(ctx context.Context, workspaceID, agentID string, a *passkey.Assertion) error
	EndDateChallenge(ctx context.Context, workspaceID, agentID string, endsAt *time.Time) (challenge string, credentialIDs []string, err error)
	ListAgentSpendAlerts(ctx context.Context, workspaceID string) ([]economy.AgentSpendAlert, error)
	AgentSpendForecast(ctx context.Context, workspaceID string, at time.Time) (economy.SpendForecast, error)
	SafeToSpend(ctx context.Context, workspaceID string, at time.Time) (economy.SafeToSpend, error)
	AgentSummary(ctx context.Context, workspaceID, agentID string) (economy.AgentSummary, error)
	DailyBriefing(ctx context.Context, workspaceID string, at time.Time) (economy.Briefing, error)
}

type agentKeyIssuer interface {
	CreateAPIKey(ctx context.Context, workspaceID, name string, scopes []string, expiresAt *time.Time) (string, *tenant.WorkspaceAPIKey, error)
}

func mountAgentAccountRoutes(r chi.Router, bank agentBank, keys agentKeyIssuer) {
	r = r.With(moneyBody) // B50.65: a money route's body is small
	mountWalletStatementRoutes(r, bank)
	r.Get("/v1/workspaces/{wsID}/agents", func(w http.ResponseWriter, req *http.Request) {
		book, err := bank.AgentBook(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		agents := []economy.Agent{}
		for _, a := range book.Agents {
			if own == "" || a.ID == own {
				agents = append(agents, a)
			}
		}
		book.Agents = agents
		if own != "" {
			book.WorkspaceBalanceULXC, book.AllocatedULXC, book.UnallocatedULXC, book.SpentULXC = 0, 0, 0, 0
		}
		writeJSONOK(w, http.StatusOK, book)
	})
	r.Post("/v1/workspaces/{wsID}/agents", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Name  string `json:"name"`
			Owner string `json:"owner_user_id"` // an admin credential names the person; anyone else owns what they create
			// B28.29: the rule template it starts from; the agent is created with exactly its rules.
			Template string `json:"template"`
			// B48.1: fiat, crypto or both, and the currency of its fiat wallet; left out, the kind the workspace's
			// kind of money gives a new agent (B59.6).
			WalletKind   string `json:"wallet_kind"`
			FiatCurrency string `json:"fiat_currency"`
			// B57.10: its face; Lens picks whichever is left out.
			Colour string `json:"colour"`
			Face   string `json:"face"`
			// B61.35: its picture, which sets its colour, and what it does — one of the six, or other in role_word.
			Picture  string `json:"picture"`
			Role     string `json:"role"`
			RoleWord string `json:"role_word"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Name == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"name": "<agent name>"}`)
			return
		}
		tmpl, ok := economy.RuleTemplateByID(in.Template)
		if in.Template != "" && !ok {
			writeJSONErr(w, http.StatusBadRequest, unknownRuleTemplate(in.Template))
			return
		}
		owner := ""
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			owner = actx.UserID
			if actx.IsAdmin && in.Owner != "" {
				owner = in.Owner
			}
		}
		a, err := bank.CreateAgentOfKind(req.Context(), chi.URLParam(req, "wsID"), in.Name, owner, in.WalletKind, in.FiatCurrency,
			economy.AgentLook{Colour: in.Colour, Face: in.Face, Picture: in.Picture, Role: in.Role, RoleWord: in.RoleWord})
		if writeMoneyKindRefusal(w, err) { // B59.6: a kind the workspace's kind of money does not allow
			return
		}
		if errors.Is(err, economy.ErrWalletKind) || errors.Is(err, economy.ErrAgentDetails) {
			writeJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, economy.ErrAgentOwnerless) {
			writeJSONErr(w, http.StatusBadRequest, "an agent needs an owner: create it signed in as the person who will own it")
			return
		}
		if writePlanRefusal(w, err) { // B32.12: past the agents the plan allows
			return
		}
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if in.Template == "" {
			writeJSONOK(w, http.StatusCreated, a)
			return
		}
		rules, err := bank.SetAgentRules(rulesChange(req, "template "+tmpl.ID), chi.URLParam(req, "wsID"), a.ID, tmpl.Rules)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, fmt.Sprintf("agent %s was created, but the %s template's rules were not saved: %v", a.ID, tmpl.ID, err))
			return
		}
		writeJSONOK(w, http.StatusCreated, struct {
			economy.Agent
			Template string             `json:"template"`
			Rules    economy.AgentRules `json:"rules"`
		}{a, tmpl.ID, rules})
	}, adminRoles...))
	r.Get("/v1/workspaces/{wsID}/agents/rule-templates", func(w http.ResponseWriter, req *http.Request) {
		writeJSONOK(w, http.StatusOK, map[string]any{"templates": economy.RuleTemplates()})
	})
	r.Patch("/v1/workspaces/{wsID}/agents/{agentID}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Name        *string `json:"name"`
			Description *string `json:"description"`
			Colour      *string `json:"colour"`
			Face        *string `json:"face"`
			Picture     *string `json:"picture"`
			Role        *string `json:"role"`
			RoleWord    *string `json:"role_word"`
			// B28.311: an RFC 3339 time sets the agent's end date, null clears it.
			EndsAt json.RawMessage `json:"ends_at"`
			// A later end date, or none, carries the owner's signature over …/end-date/challenge.
			Assertion *passkey.Assertion `json:"assertion"`
		}
		const usage = `body must be {"name": "<new name>", "description": "<what it is for>", "colour": "<colour>", "face": "<face>", "picture": "<picture>", "role": "<what it does>", "role_word": "<its own word, with role other>", "ends_at": "<RFC 3339 time>" or null}, any of them; a later ends_at or null with its "assertion"`
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || (in.Name == nil && in.Description == nil && in.Colour == nil && in.Face == nil &&
			in.Picture == nil && in.Role == nil && in.RoleWord == nil && in.EndsAt == nil) {
			writeJSONErr(w, http.StatusBadRequest, usage)
			return
		}
		change := economy.AgentChange{
			Name: in.Name, Description: in.Description, Colour: in.Colour, Face: in.Face, Picture: in.Picture, Role: in.Role, RoleWord: in.RoleWord}
		if in.EndsAt != nil {
			change.SetEndsAt, change.Assertion = true, in.Assertion
			if err := json.Unmarshal(in.EndsAt, &change.EndsAt); err != nil {
				writeJSONErr(w, http.StatusBadRequest, usage)
				return
			}
		}
		a, err := bank.UpdateAgent(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), change)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentDetails):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrLockedDown), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, a)
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/end-date/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			EndsAt *time.Time `json:"ends_at"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"ends_at": "<RFC 3339 time>" or null}`)
			return
		}
		c, creds, err := bank.EndDateChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.EndsAt)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/archive", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.ArchiveAgent(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentArchived), errors.Is(err, economy.ErrAgentPotsHeld), errors.Is(err, economy.ErrAgentWalletHeld):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/keys", keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		var in struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if in.Name == "" {
			in.Name = agentID
		}
		raw, key, status, err := mintAgentKey(req.Context(), bank, keys, wsID, agentID, in.Name)
		if err != nil {
			writeJSONErr(w, status, err.Error())
			return
		}
		writeJSONOK(w, http.StatusCreated, map[string]any{
			"agent_id": agentID, "key": raw, "id": key.ID, "prefix": key.KeyPrefix,
			"warning": "Store this key securely. It will not be shown again.",
		})
	}))
	move := func(fn func(ctx context.Context, workspaceID, agentID string, amount int64) (int64, error)) http.HandlerFunc {
		return ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
			var in struct {
				AmountULXC int64 `json:"amount_ulxc"`
			}
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.AmountULXC <= 0 {
				writeJSONErr(w, http.StatusBadRequest, `body must be {"amount_ulxc": <positive µLXC>}`)
				return
			}
			// B17.26: a move sent again with the same Idempotency-Key lands once.
			key := req.Header.Get("Idempotency-Key")
			if len(key) > 128 {
				writeJSONErr(w, http.StatusBadRequest, "the Idempotency-Key must be at most 128 characters")
				return
			}
			agentID := chi.URLParam(req, "agentID")
			bal, err := fn(economy.WithMoveKey(req.Context(), key), chi.URLParam(req, "wsID"), agentID, in.AmountULXC)
			switch {
			case errors.Is(err, economy.ErrAgentNotFound):
				writeJSONErr(w, http.StatusNotFound, err.Error())
			case errors.Is(err, economy.ErrAgentFunds), errors.Is(err, economy.ErrAgentOwnerless), errors.Is(err, economy.ErrAgentArchived),
				errors.Is(err, economy.ErrIdempotencyKeyReused):
				writeJSONErr(w, http.StatusConflict, err.Error())
			case err != nil:
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
			default:
				writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": agentID, "balance_ulxc": bal})
			}
		}, moneyRoles...)
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/fund", move(bank.FundAgent))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/withdraw", move(bank.WithdrawAgent))

	writeRules := func(w http.ResponseWriter, rules economy.AgentRules, err error) {
		switch {
		case writeRoomPlanLimit(w, err): // B32.32: a room wallet's monthly limit past its owner's plan
		case errors.Is(err, economy.ErrRulesUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B55.13, B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrRulesVersionNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, rules)
		}
	}
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/rules", func(w http.ResponseWriter, req *http.Request) {
		rules, err := bank.GetAgentRules(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeRules(w, rules, err)
	})
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/summary", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		sum, err := bank.AgentSummary(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, sum)
		}
	}, workspace.Roles...))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/wallet", func(w http.ResponseWriter, req *http.Request) {
		wallet, err := bank.AgentWallet(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentWalletsOff):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, money.ErrPartnerDown):
			writeJSONErr(w, http.StatusBadGateway, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, wallet)
		}
	})
	writeWallets := func(w http.ResponseWriter, out economy.AgentWallets, err error) {
		switch {
		case writeMoneyKindRefusal(w, err): // B59.6
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrWalletKind):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrWalletNotEmpty), errors.Is(err, economy.ErrAgentArchived):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrAgentWalletsOff):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, money.ErrPartnerDown):
			writeJSONErr(w, http.StatusBadGateway, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/wallets", func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.AgentWallets(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeWallets(w, out, err)
	})
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/wallet-kind", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			WalletKind   string `json:"wallet_kind"`
			FiatCurrency string `json:"fiat_currency"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.WalletKind == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"wallet_kind": "fiat"|"crypto"|"both", "fiat_currency"?: "GBP"|"EUR"|"USD"}`)
			return
		}
		out, err := bank.SetAgentWalletKind(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.WalletKind, in.FiatCurrency)
		writeWallets(w, out, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/owner-wallets", func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.OwnerWallets(req.Context(), chi.URLParam(req, "wsID"))
		writeWallets(w, out, err)
	})
	writeSmartAccount := func(w http.ResponseWriter, out economy.AgentSmartAccount, err error) {
		switch {
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrSmartAccountNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrWalletKind), errors.Is(err, economy.ErrOwnerSigner), errors.Is(err, smartaccount.ErrInvalid):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrSmartAccountExists), errors.Is(err, economy.ErrAgentArchived):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrSmartAccountsOff):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, money.ErrPartnerDown):
			writeJSONErr(w, http.StatusBadGateway, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/smart-account/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.SmartAccountOwnerRequest
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"credential_id"|"device_id": "<the owner's passkey>", "recovery_address"?: "0x…"}`)
			return
		}
		c, creds, err := bank.SmartAccountChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		if err != nil {
			writeSmartAccount(w, economy.AgentSmartAccount{}, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/smart-account", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.SmartAccountOwnerRequest
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"credential_id"|"device_id": "<the owner's passkey>", "recovery_address"?: "0x…"}`)
			return
		}
		out, err := bank.CreateAgentSmartAccount(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		writeSmartAccount(w, out, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/smart-account", func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.AgentSmartAccount(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeSmartAccount(w, out, err)
	})
	writeSpend := func(w http.ResponseWriter, out any, err error) {
		switch {
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrSmartAccountNotFound), errors.Is(err, economy.ErrNoSpendPermission):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, passkey.ErrInvalid):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrSpendPermission), errors.Is(err, smartaccount.ErrInvalid):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
	actor := func(req *http.Request) string {
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			return actx.UserID
		}
		return ""
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/spend-permission/prepare", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in smartaccount.Permission
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"tokens": [{"token", "allowance", "period", "per_payment"}], "allowed"?, "blocked"?, "expires"}`)
			return
		}
		canonical, challenge, err := bank.PrepareSpendPermission(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		writeSpend(w, map[string]string{"canonical": canonical, "challenge": challenge}, err)
	}))
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/spend-permission", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Canonical string             `json:"canonical"`
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Canonical == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"canonical": "<as prepare answered it>", "assertion": {…}}`)
			return
		}
		out, err := bank.SetSpendPermission(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), actor(req), in.Canonical, in.Assertion)
		writeSpend(w, out, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/spend-permission", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.AgentSpendPermission(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeSpend(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/freeze", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.FreezeAgent(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), actor(req))
		writeSpend(w, out, err)
	}))
	writeOwners := func(w http.ResponseWriter, out any, err error) {
		switch {
		case errors.Is(err, economy.ErrOwnerSigner), errors.Is(err, economy.ErrRecoverySigner):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrPasskeyRequired):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, smartaccount.ErrFrozen), errors.Is(err, economy.ErrSmartAccountExists):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrSmartAccountsOff):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeSpend(w, out, err)
		}
	}
	var owners struct {
		economy.SmartAccountOwnerRequest
		Challenge string `json:"challenge"`
		Signature string `json:"signature"`
	}
	decode := func(w http.ResponseWriter, req *http.Request, in any, usage string) bool {
		if err := json.NewDecoder(req.Body).Decode(in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be "+usage)
			return false
		}
		return true
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/recovery-signer/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		in := owners
		if !decode(w, req, &in, `{"recovery_address"}`) {
			return
		}
		c, ids, err := bank.RecoverySignerChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.Recovery)
		writeOwners(w, map[string]any{"challenge": c, "credential_ids": ids}, err)
	}))
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/recovery-signer", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		in := owners
		if !decode(w, req, &in, `{"recovery_address", "assertion"}`) {
			return
		}
		out, err := bank.AddRecoverySigner(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), actor(req), in.Recovery, in.Assertion)
		writeOwners(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/recover/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		in := owners
		if !decode(w, req, &in, `{"credential_id" | "device_id"}`) {
			return
		}
		c, msg, err := bank.RecoveryChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.SmartAccountOwnerRequest)
		writeOwners(w, map[string]string{"challenge": c, "message": msg}, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/recover", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		in := owners
		if !decode(w, req, &in, `{"credential_id" | "device_id", "challenge", "signature"}`) {
			return
		}
		out, err := bank.RecoverAgentOwner(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), actor(req),
			in.SmartAccountOwnerRequest, in.Challenge, in.Signature)
		writeOwners(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rotate-signer", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.RotateAgentSigner(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), actor(req))
		writeOwners(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/lockdown", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.LockdownAgents(req.Context(), chi.URLParam(req, "wsID"), actor(req))
		// Some agents frozen, some not, or frozen with revoke calls that could not be built (B54.25): the app shows both,
		// and a retry freezes the rest.
		if err == nil && (len(out.Failed) > 0 || out.RevokeCallsOutstanding()) {
			writeJSONOK(w, http.StatusMultiStatus, out)
			return
		}
		writeOwners(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/sweep", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct{ Network, To string }
		if !decode(w, req, &in, `{"network", "to"}`) {
			return
		}
		out, err := bank.AgentSweepCall(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.Network, in.To)
		writeOwners(w, out, err)
	}))
	// The owner's view: one agent's key never reads another agent's balances.
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/crypto-balances", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.AgentCryptoBalances(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), req.URL.Query().Get("currency"))
		if errors.Is(err, holdings.ErrCurrency) {
			writeJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err != nil {
			writeSmartAccount(w, economy.AgentSmartAccount{}, err)
			return
		}
		writeJSONOK(w, http.StatusOK, out)
	}))
	writeGasBudget := func(w http.ResponseWriter, b economy.GasBudget, err error) {
		switch {
		case errors.Is(err, economy.ErrGasTopUp), errors.Is(err, economy.ErrGasChain):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, b)
		}
	}
	r.Get("/v1/workspaces/{wsID}/agents/gas-budget", func(w http.ResponseWriter, req *http.Request) {
		chainID, err := strconv.ParseInt(req.URL.Query().Get("chain_id"), 10, 64)
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "chain_id must be the chain's id, such as 8453 for Base")
			return
		}
		b, err := bank.WorkspaceGasBudget(req.Context(), chi.URLParam(req, "wsID"), chainID)
		writeGasBudget(w, b, err)
	})
	r.Post("/v1/workspaces/{wsID}/agents/gas-budget/top-up", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			ChainID int64 `json:"chain_id"`
			Wei     int64 `json:"wei"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"chain_id": 8453, "wei": <amount>}`)
			return
		}
		actx := auth.GetAuthContext(req.Context())
		if actx == nil || !actx.IsAdmin {
			writeJSONErr(w, http.StatusForbidden, "Talyvor tops up the budget for network fees: ask us to")
			return
		}
		b, err := bank.TopUpGasBudget(req.Context(), chi.URLParam(req, "wsID"), in.ChainID, in.Wei, actx.UserID)
		writeGasBudget(w, b, err)
	}))
	// B48.8: top an agent's wallet up, or cash it out — quoted first, confirmed once.
	writeMove := func(w http.ResponseWriter, out any, err error) {
		var refusal *economy.CapabilityRefusal
		switch {
		case errors.Is(err, economy.ErrWalletMove), errors.Is(err, economy.ErrWalletKind):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrWalletMoveNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrWalletMoveExpired), errors.Is(err, money.ErrRefused), errors.Is(err, money.ErrInsufficientFunds):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.As(err, &refusal), errors.As(err, new(*screening.Refusal)), errors.Is(err, economy.ErrWalletMoveUnsigned),
			errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.3
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrAgentWalletsOff), errors.Is(err, economy.ErrNoRampPartner), errors.Is(err, partners.ErrScreeningUnavailable):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, money.ErrPartnerDown):
			writeJSONErr(w, http.StatusBadGateway, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
	// The workspace's owner is the person whose provisioned session carries the keys scope (storedanswers.OwnerOrAdmin);
	// an admin key, or the operator, is not.
	wsOwner := func(req *http.Request) bool {
		actx := auth.GetAuthContext(req.Context())
		return actx != nil && !actx.IsAdmin && actx.HasScope(auth.ScopeKeys)
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves/quote", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.WalletMoveRequest
		if !decode(w, req, &in, `{"route", "amount_minor", "currency", "from_agent_id"?, "payee_id"?, "to_currency"?}`) {
			return
		}
		out, err := bank.QuoteWalletMove(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in, actor(req), wsOwner(req))
		writeMove(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves/{moveID}/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		c, creds, err := bank.WalletMoveChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "moveID"),
			actor(req), wsOwner(req))
		writeMove(w, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"}, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves/{moveID}/confirm", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			writeJSONErr(w, http.StatusBadRequest, `body must be empty or {"assertion": {…}}`)
			return
		}
		out, err := bank.ConfirmWalletMove(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "moveID"),
			actor(req), wsOwner(req), in.Assertion)
		writeMove(w, out, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves/{moveID}/return", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.ReturnWalletMove(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "moveID"),
			actor(req), wsOwner(req))
		writeMove(w, out, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.WalletMoves(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeMove(w, out, err)
	}))
	// B48.43: one move by id, a quote nothing of which has started included: what a wallet_topup_link asks the owner.
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/wallet-moves/{moveID}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.WalletMove(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "moveID"), actor(req))
		writeMove(w, out, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/owner-wallets/moves", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.WalletMoves(req.Context(), chi.URLParam(req, "wsID"), "")
		writeMove(w, out, err)
	}))
	// B55.13: the body is the rules, or {"rules", "assertion"} when the change loosens them (…/rules/challenge).
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/rules", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be the agent's rules: "+err.Error())
			return
		}
		var signed struct {
			Rules     json.RawMessage    `json:"rules"`
			Assertion *passkey.Assertion `json:"assertion"`
		}
		wrapped := json.NewDecoder(bytes.NewReader(body))
		wrapped.DisallowUnknownFields()
		if wrapped.Decode(&signed) != nil || signed.Rules == nil {
			signed.Rules, signed.Assertion = body, nil
		}
		var in economy.AgentRules
		dec := json.NewDecoder(bytes.NewReader(signed.Rules))
		dec.DisallowUnknownFields() // a misspelt rule must not be silently no rule
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be the agent's rules: "+err.Error())
			return
		}
		rules, err := bank.ChangeAgentRules(rulesChange(req, "set"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			economy.RulesProposal{Rules: &in}, signed.Assertion)
		writeRules(w, rules, err)
	}, adminRoles...))
	// B55.13: what a change would do to the rules — looser or not, in words — and the challenge a looser one is signed over.
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/challenge", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		var in economy.RulesProposal
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		named := 0
		if err := dec.Decode(&in); err == nil {
			for _, set := range []bool{in.Rules != nil, in.RollbackTo > 0, in.Template != "", in.Boost != nil} {
				if set {
					named++
				}
			}
		}
		if named != 1 {
			writeJSONErr(w, http.StatusBadRequest, `body must be one of {"rules"}, {"rollback_to"}, {"template"} or {"boost": {"rule", "value", "until"}}`)
			return
		}
		if in.Template != "" {
			if _, ok := economy.RuleTemplateByID(in.Template); !ok {
				writeJSONErr(w, http.StatusBadRequest, unknownRuleTemplate(in.Template))
				return
			}
		}
		j, err := bank.RulesChallenge(rulesChange(req, "set"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		switch {
		case writeRoomPlanLimit(w, err):
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrRulesVersionNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"looser": j.Looser, "changes": j.Changes, "challenge": j.Challenge,
				"allow_credentials": j.AllowCredentials, "user_verification": "required"})
		}
	}, adminRoles...))
	// B52.41: rules filed for the owner's passkey. A raise is kept and applies nothing until …/approve carries an
	// assertion over …/challenge; rules that only tighten apply at once.
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/proposals", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Rules json.RawMessage `json:"rules"`
		}
		var rules economy.AgentRules
		wrapped := json.NewDecoder(req.Body)
		wrapped.DisallowUnknownFields()
		err := wrapped.Decode(&in)
		if err == nil && in.Rules != nil {
			dec := json.NewDecoder(bytes.NewReader(in.Rules))
			dec.DisallowUnknownFields() // a misspelt rule must not be silently no rule
			err = dec.Decode(&rules)
		}
		if err != nil || in.Rules == nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"rules": <the agent's rules>}`)
			return
		}
		f, err := bank.ProposeAgentRules(rulesChange(req, "set"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), rules)
		if err != nil {
			writeRules(w, f.Rules, err)
			return
		}
		code := http.StatusOK
		if f.Status == "pending" {
			code = http.StatusCreated
		}
		writeJSONOK(w, code, f)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/proposals/{proposalID}/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		j, rules, err := bank.RulesProposalChallenge(rulesChange(req, "set"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			chi.URLParam(req, "proposalID"))
		switch {
		case errors.Is(err, economy.ErrRulesProposalNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeRules(w, rules, err)
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"rules": rules, "looser": j.Looser, "changes": j.Changes, "challenge": j.Challenge,
				"allow_credentials": j.AllowCredentials, "user_verification": "required"})
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/proposals/{proposalID}/approve", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Assertion *passkey.Assertion `json:"assertion"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		rules, err := bank.ApproveRulesProposal(rulesChange(req, "set"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			chi.URLParam(req, "proposalID"), in.Assertion)
		if errors.Is(err, economy.ErrRulesProposalNotFound) {
			writeJSONErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeRules(w, rules, err)
	}))
	// B28.319: the proposals waiting for a person — an agent's own request for a higher daily limit among them, with its
	// reason — newest first; ?agent_id= names one agent's.
	r.Get("/v1/workspaces/{wsID}/agents/rules-proposals", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.RulesProposals(req.Context(), chi.URLParam(req, "wsID"), req.URL.Query().Get("agent_id"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"proposals": out})
	}))
	// B28.319: a person declines a proposal: it never applies, and the agent may ask again.
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/proposals/{proposalID}/decline", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		err := bank.DeclineRulesProposal(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "proposalID"))
		switch {
		case errors.Is(err, economy.ErrRulesProposalNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"id": chi.URLParam(req, "proposalID"), "status": "declined"})
		}
	}))
	// B28.306: simulating moves nothing, so any of the workspace's credentials may ask, as any may read the rules.
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/simulate", func(w http.ResponseWriter, req *http.Request) {
		var in economy.SimulatedRequest
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"amount_ulxc", "model"?, "provider"?, "payee"?: {"kind", "id"}, "at"?}: `+err.Error())
			return
		}
		sim, err := bank.SimulateAgentRules(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrBadSimulation):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, sim)
		}
	})
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/template", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Template  string             `json:"template"`
			Assertion *passkey.Assertion `json:"assertion"` // B55.13: a template that loosens the rules is signed
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Template == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"template": "<template id>"}`)
			return
		}
		tmpl, ok := economy.RuleTemplateByID(in.Template)
		if !ok {
			writeJSONErr(w, http.StatusBadRequest, unknownRuleTemplate(in.Template))
			return
		}
		rules, err := bank.ChangeAgentRules(rulesChange(req, "template "+tmpl.ID), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			economy.RulesProposal{Template: tmpl.ID}, in.Assertion)
		writeRules(w, rules, err)
	}))
	// B28.307: every change to an agent's rules is a version; any credential may read them, as any may read the rules.
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/rules/history", func(w http.ResponseWriter, req *http.Request) {
		versions, err := bank.AgentRulesHistory(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"versions": versions})
		}
	})
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/rollback", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Version   int                `json:"version"`
			Assertion *passkey.Assertion `json:"assertion"` // B55.13: a rollback that loosens the rules is signed
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Version <= 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"version": <the version to roll back to>}`)
			return
		}
		rules, err := bank.ChangeAgentRules(rulesChange(req, ""), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			economy.RulesProposal{RollbackTo: in.Version}, in.Assertion)
		writeRules(w, rules, err)
	}))
	// B28.308: a boost raises a limit until a time; the rules judge it at each request's time, so it reverts by itself.
	writeBoosts := func(w http.ResponseWriter, status int, body any, err error) {
		switch {
		case writeRoomPlanLimit(w, err): // B32.32: a room wallet's monthly limit past its owner's plan
		case errors.Is(err, economy.ErrRulesUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B55.13, B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrBoostNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		case body == nil:
			w.WriteHeader(status)
		default:
			writeJSONOK(w, status, body)
		}
	}
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/rules/boosts", func(w http.ResponseWriter, req *http.Request) {
		boosts, err := bank.AgentBoosts(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		writeBoosts(w, http.StatusOK, map[string]any{"boosts": boosts}, err)
	})
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/rules/boosts", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Rule      string             `json:"rule"`
			Value     int64              `json:"value"`
			Until     time.Time          `json:"until"`
			Assertion *passkey.Assertion `json:"assertion"` // B55.13: a boost loosens the rules, so it is signed
		}
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || in.Rule == "" || in.Until.IsZero() {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"rule": <the limit, e.g. daily_limit_ulxc>, "value": <raised to>, "until": <RFC 3339 time>}`)
			return
		}
		b, err := bank.BoostAgentRuleSigned(rulesChange(req, "boost"), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			economy.AgentRuleBoost{Rule: in.Rule, Value: in.Value, Until: in.Until}, in.Assertion)
		writeBoosts(w, http.StatusCreated, b, err)
	}))
	r.Delete("/v1/workspaces/{wsID}/agents/{agentID}/rules/boosts/{rule}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		err := bank.EndAgentBoost(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "rule"))
		writeBoosts(w, http.StatusNoContent, nil, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/approvals", func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListAgentApprovals(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		readable, err := approvalsReadable(req, bank, chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		own := make([]economy.AgentApproval, 0, len(list))
		for _, a := range list {
			if ok, err := readable(a); err != nil {
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
				return
			} else if ok {
				own = append(own, decisionRecordFor(req, a))
			}
		}
		list = own
		if wantsCSV(req) {
			writeListCSV(w, "approvals", list)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"approvals": list})
	})
	// B62.9: one approval, with why a payment it approved was stopped; another workspace's is 404.
	r.Get("/v1/workspaces/{wsID}/agents/approvals/{approvalID}", func(w http.ResponseWriter, req *http.Request) {
		a, err := bank.GetAgentApproval(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "approvalID"))
		if err == nil { // B28.476: another agent's approval is not found by an agent's own key
			err = refuseUnreadableApproval(req, bank, chi.URLParam(req, "wsID"), a)
		}
		switch {
		case errors.Is(err, economy.ErrApprovalNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, decisionRecordFor(req, a))
		}
	})
	decide := func(approve bool) http.HandlerFunc {
		return ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
			wsID, approvalID := chi.URLParam(req, "wsID"), chi.URLParam(req, "approvalID")
			// B19.16: once the workspace has a passkey, the decision carries an assertion over this approval's challenge.
			var in struct {
				Assertion   *passkey.Assertion      `json:"assertion"`
				AlwaysAllow *economy.PayeeAllowance `json:"always_allow"` // B41.104: approve, and make it a rule
				Reason      string                  `json:"reason"`       // B55.18: why the owner declined; the agent is told
				Note        string                  `json:"note"`         // B28.317: for the record, with either decision; never told to the agent
			}
			_ = json.NewDecoder(req.Body).Decode(&in)
			if !mayAlwaysAllow(w, req, in.AlwaysAllow) {
				return
			}
			ctx, ok := declineReason(w, req, in.Reason, in.Note, approve)
			if !ok {
				return
			}
			if in.AlwaysAllow != nil && (!approve || in.AlwaysAllow.Minor <= 0 && in.AlwaysAllow.ULXC <= 0 || in.AlwaysAllow.Minor < 0 ||
				in.AlwaysAllow.ULXC < 0 || (in.AlwaysAllow.Per != "day" && in.AlwaysAllow.Per != "month")) {
				writeJSONErr(w, http.StatusBadRequest, `always_allow goes with approve, as {"amount_minor": <above 0, in the rules' currency>, "per": "day" | "month"}`)
				return
			}
			// B59.22: a 3-D Secure challenge is the owner's signed answer to the card's issuer, decided alone and never a rule.
			a, err := bank.DecideCardChallenge(ctx, wsID, approvalID, approve, in.Assertion)
			switch {
			case !errors.Is(err, economy.ErrNotCardChallenge):
				in.AlwaysAllow = nil
			case in.Assertion != nil:
				// B45.28: checked and spent in the same transaction that keeps a signed approval as the owner's AP2 v0.2
				// closed Payment Mandate, so a mandate never carries a signature Lens did not verify.
				a, err = bank.DecideAgentApprovalSigned(ctx, wsID, approvalID, approve, in.AlwaysAllow, *in.Assertion)
			default:
				if err = bank.AuthorizeApprovalDecision(req.Context(), wsID, approvalID, in.AlwaysAllow, nil); err == nil {
					a, err = bank.DecideAgentApproval(ctx, wsID, approvalID, approve)
				}
			}
			switch {
			case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrCardChallengeUnsigned), errors.Is(err, economy.ErrKeyBeforeLivePayment):
				writeJSONErr(w, http.StatusForbidden, err.Error())
			case errors.Is(err, economy.ErrApprovalNotFound):
				writeJSONErr(w, http.StatusNotFound, err.Error())
			case errors.Is(err, economy.ErrSameApprover), errors.Is(err, economy.ErrSecondApproverNeeded), errors.Is(err, economy.ErrApproverUnknown):
				writeSecondApproval(w, err)
			case err != nil:
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
			case in.AlwaysAllow != nil && a.WaitingForSecondApprover:
				// Over the second-approver line the rule waits too: it is made with the approval that approves the payment.
				writeJSONOK(w, http.StatusOK, a)
			case in.AlwaysAllow != nil:
				// After the decision, so a refused signature saves no rule; the approval stands either way.
				rules, err := bank.AllowPayee(rulesChange(req, "always allow"), wsID, approvalID, *in.AlwaysAllow)
				if errors.Is(err, economy.ErrAgentRule) {
					writeJSONErr(w, http.StatusConflict, "approved once, but not made a rule: "+err.Error())
					return
				}
				if err != nil {
					writeJSONErr(w, http.StatusInternalServerError, "approved once, but not made a rule: "+err.Error())
					return
				}
				writeJSONOK(w, http.StatusOK, struct {
					economy.AgentApproval
					Rules economy.AgentRules `json:"rules"`
				}{a, rules})
			default:
				writeJSONOK(w, http.StatusOK, a)
			}
		}, approvalRoles...)
	}
	r.Post("/v1/workspaces/{wsID}/agents/approvals/{approvalID}/approve", decide(true))
	r.Post("/v1/workspaces/{wsID}/agents/approvals/{approvalID}/deny", decide(false))

	r.Get("/v1/workspaces/{wsID}/agents/statement", func(w http.ResponseWriter, req *http.Request) {
		from, to, format, err := statementPeriod(req, time.Now())
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		st, err := bank.WorkspaceAgentStatement(req.Context(), chi.URLParam(req, "wsID"), from, to)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// A workspace's agents may keep different zones: its days are UTC's.
		writeStatementView(w, req, st, format, func() (*time.Location, error) { return time.UTC, nil }, statementWho(req, bank, st.WorkspaceID))
	})
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/statement", func(w http.ResponseWriter, req *http.Request) {
		if q := req.URL.Query(); q.Has("from") || q.Has("to") || q.Has("format") || q.Has("group") || q.Has("cursor") || q.Has("kind") || q.Has("q") {
			from, to, format, err := statementPeriod(req, time.Now())
			if err != nil {
				writeJSONErr(w, http.StatusBadRequest, err.Error())
				return
			}
			st, err := bank.AgentPeriodStatement(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), from, to)
			switch {
			case errors.Is(err, economy.ErrAgentNotFound):
				writeJSONErr(w, http.StatusNotFound, err.Error())
			case err != nil:
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
			default:
				// B57.13: an agent's days are its rules' time zone's, else UTC's.
				writeStatementView(w, req, st, format, func() (*time.Location, error) {
					rules, err := bank.GetAgentRules(req.Context(), st.WorkspaceID, st.AgentID)
					if err != nil {
						return nil, err
					}
					return time.LoadLocation(rules.Timezone)
				}, statementWho(req, bank, st.WorkspaceID))
			}
			return
		}
		// B17.118: unasked, a read returns as many lines as it may. Every request writes a hold, a settle and its
		// fee, so 60 requests in a minute are 180 lines, and a page of 100 showed barely half of their holds.
		limit := 1000
		if q := req.URL.Query().Get("limit"); q != "" {
			n, err := strconv.Atoi(q)
			if err != nil || n < 1 || n > 1000 {
				writeJSONErr(w, http.StatusBadRequest, "limit must be between 1 and 1000")
				return
			}
			limit = n
		}
		lines, err := bank.AgentStatement(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), limit)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": chi.URLParam(req, "agentID"), "lines": lines})
		}
	})
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/analytics", func(w http.ResponseWriter, req *http.Request) {
		from, to, format, err := statementPeriod(req, time.Now())
		if err == nil && format != "json" {
			err = errors.New("analytics are JSON only")
		}
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		zone := time.UTC
		rules, err := bank.GetAgentRules(req.Context(), wsID, agentID)
		if err == nil {
			zone, err = time.LoadLocation(rules.Timezone)
		}
		var a economy.SpendAnalytics
		if err == nil {
			a, err = bank.AgentSpendAnalytics(req.Context(), wsID, agentID, from, to, zone)
		}
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, a)
		}
	})
	r.Get("/v1/workspaces/{wsID}/agents/alerts", func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListAgentSpendAlerts(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" {
			mine := []economy.AgentSpendAlert{}
			for _, a := range list {
				if a.AgentID == own {
					mine = append(mine, a)
				}
			}
			list = mine
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"alerts": list, "rule": economy.UnusualSpendRule})
	})
	r.Get("/v1/workspaces/{wsID}/agents/forecast", func(w http.ResponseWriter, req *http.Request) {
		at := time.Now()
		if v := req.URL.Query().Get("at"); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				writeJSONErr(w, http.StatusBadRequest, "at must be an RFC 3339 instant")
				return
			}
			at = t
		}
		f, err := bank.AgentSpendForecast(req.Context(), chi.URLParam(req, "wsID"), at)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" {
			mine := []economy.AgentForecast{}
			for _, a := range f.Agents {
				if a.AgentID == own {
					mine = append(mine, a)
				}
			}
			f.Agents, f.SpentULXC, f.ForecastULXC = mine, 0, 0
		}
		writeJSONOK(w, http.StatusOK, f)
	})
	r.Get("/v1/workspaces/{wsID}/agents/safe-to-spend", func(w http.ResponseWriter, req *http.Request) {
		at := time.Now()
		if v := req.URL.Query().Get("at"); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				writeJSONErr(w, http.StatusBadRequest, "at must be an RFC 3339 instant")
				return
			}
			at = t
		}
		out, err := bank.SafeToSpend(req.Context(), chi.URLParam(req, "wsID"), at)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// B50.23: an agent's own key reads only its own entry — never another agent's, the company's or its bills.
		if actx := auth.GetAuthContext(req.Context()); actx != nil && actx.APIKeyID != "" {
			if keyAgent, _, kerr := bank.AgentOfKey(req.Context(), actx.APIKeyID); kerr == nil {
				own := []economy.AgentSafeToSpend{}
				for _, a := range out.Agents {
					if a.AgentID == keyAgent {
						own = append(own, a)
					}
				}
				out.Company, out.Agents = []economy.SafeToSpendFigure{}, own
			} else if !errors.Is(kerr, economy.ErrAgentNotFound) {
				writeJSONErr(w, http.StatusInternalServerError, kerr.Error())
				return
			}
		}
		writeJSONOK(w, http.StatusOK, out)
	})
	// It names bills and who is paid, so it is the owner's or an admin's, as the bills are (money_bills_handler.go).
	r.Get("/v1/workspaces/{wsID}/agents/briefing", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		at := time.Now()
		if v := req.URL.Query().Get("at"); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				writeJSONErr(w, http.StatusBadRequest, "at must be an RFC 3339 instant")
				return
			}
			at = t
		}
		b, err := bank.DailyBriefing(req.Context(), chi.URLParam(req, "wsID"), at)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, b)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/pause", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		agentID := chi.URLParam(req, "agentID")
		writePaused(w, agentID, true, bank.PauseAgent(req.Context(), chi.URLParam(req, "wsID"), agentID, in.Reason))
	}, adminRoles...))
	// B41.108: once the workspace has a passkey or device key, resuming carries {"assertion"} over its challenge.
	resumeChallenge := func(w http.ResponseWriter, req *http.Request, agentID string) {
		c, creds, err := bank.ResumeChallenge(req.Context(), chi.URLParam(req, "wsID"), agentID)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
		}
	}
	authorizeResume := func(w http.ResponseWriter, req *http.Request, agentID string) bool {
		var in struct {
			Assertion *passkey.Assertion `json:"assertion"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		err := bank.AuthorizeResume(req.Context(), chi.URLParam(req, "wsID"), agentID, in.Assertion)
		switch {
		case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrLockedDown), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		}
		return err == nil
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/resume/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		resumeChallenge(w, req, chi.URLParam(req, "agentID"))
	}))
	r.Post("/v1/workspaces/{wsID}/agents/resume-all/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		resumeChallenge(w, req, "")
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/resume", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		agentID := chi.URLParam(req, "agentID")
		if !authorizeResume(w, req, agentID) {
			return
		}
		writePaused(w, agentID, false, bank.ResumeAgent(req.Context(), chi.URLParam(req, "wsID"), agentID))
	}))
	r.Post("/v1/workspaces/{wsID}/agents/pause-all", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if err := bank.PauseAllAgents(req.Context(), chi.URLParam(req, "wsID"), in.Reason); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"all_paused": true})
	}))
	writeFleetCeiling := func(w http.ResponseWriter, f economy.FleetCeiling, err error) {
		switch {
		case errors.Is(err, economy.ErrFleetCeilingUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrLockedDown),
			errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, f)
		}
	}
	r.Get("/v1/workspaces/{wsID}/agents/fleet-ceiling", func(w http.ResponseWriter, req *http.Request) {
		f, err := bank.GetFleetCeiling(req.Context(), chi.URLParam(req, "wsID"))
		writeFleetCeiling(w, f, err)
	})
	r.Put("/v1/workspaces/{wsID}/agents/fleet-ceiling", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			MonthlyCeilingULXC *int64             `json:"monthly_ceiling_ulxc"`
			Assertion          *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.MonthlyCeilingULXC == nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"monthly_ceiling_ulxc": <µLXC, 0 for none>, "assertion"}`)
			return
		}
		f, err := bank.SetFleetCeiling(req.Context(), chi.URLParam(req, "wsID"), *in.MonthlyCeilingULXC, in.Assertion)
		writeFleetCeiling(w, f, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/fleet-ceiling/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			MonthlyCeilingULXC *int64 `json:"monthly_ceiling_ulxc"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.MonthlyCeilingULXC == nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"monthly_ceiling_ulxc": <µLXC, 0 for none>}`)
			return
		}
		j, err := bank.FleetCeilingChallenge(req.Context(), chi.URLParam(req, "wsID"), *in.MonthlyCeilingULXC)
		switch {
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"looser": j.Looser, "challenge": j.Challenge,
				"allow_credentials": j.AllowCredentials, "user_verification": "required"})
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/resume-all", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		if !authorizeResume(w, req, "") {
			return
		}
		if err := bank.ResumeAllAgents(req.Context(), chi.URLParam(req, "wsID")); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"all_paused": false})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/schedules", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		// B19.17: to_listing_id pays a marketplace listing instead of another agent — each tick one use, on the
		// company's monthly marketplace bill; amount_ulxc is then the most a tick pays (0: the price now).
		// B30.18: to_payee_id is a standing order to a saved outside payee, amount_minor of currency a tick until end_at.
		// B28.477: once the workspace has a key, {"assertion"} over …/schedules/challenge's challenge for this same body.
		// B48.13: to_crypto with network is a standing order of amount_minor USDC out of the agent's crypto wallet, each
		// tick inside its spend permission; one outside it waits for the owner.
		var in struct {
			economy.ScheduleCreate
			Assertion *passkey.Assertion `json:"assertion"`
		}
		err := json.NewDecoder(req.Body).Decode(&in)
		payees := 0
		for _, id := range []string{in.ToAgentID, in.ToListingID, in.ToPayeeID, in.ToCrypto} {
			if id != "" {
				payees++
			}
		}
		if err != nil || payees != 1 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"to_agent_id", "to_listing_id", "to_payee_id" (with "amount_minor" and "currency") or "to_crypto" (with "network" and "amount_minor" of USDC), "amount_ulxc", "memo", "every": "hour|day|week|month", "first_run_at": "<RFC 3339, default now>", "end_at"}`)
			return
		}
		first := time.Now()
		if in.FirstRunAt != nil {
			first = *in.FirstRunAt
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		ctx, ok := keyedMove(w, req) // B28.72: a schedule to an agent or a payee is made once per Idempotency-Key
		if !ok {
			return
		}
		if err := bank.AuthorizeScheduleCreate(ctx, wsID, agentID, in.ScheduleCreate, in.Assertion); err != nil {
			writeScheduleUnsigned(w, err)
			return
		}
		var sc economy.AgentSchedule
		switch {
		case in.ToCrypto != "":
			sc, err = bank.CreateCryptoStandingOrder(ctx, wsID, agentID, in.ToCrypto, in.Network, in.AmountMinor, in.Memo, in.Every, first, in.EndAt)
		case in.ToPayeeID != "":
			sc, err = bank.CreateStandingOrder(ctx, wsID, agentID, in.ToPayeeID, in.AmountMinor, in.Currency, in.Memo, in.Every, first, in.EndAt)
		case in.ToListingID != "":
			sc, err = bank.CreateAgentListingSchedule(req.Context(), wsID, agentID, in.ToListingID, in.AmountULXC, in.Memo, in.Every, first)
		default:
			sc, err = bank.CreateAgentSchedule(ctx, wsID, agentID, in.ToAgentID, in.AmountULXC, in.Memo, in.Every, first)
		}
		switch {
		case errors.Is(err, economy.ErrIdempotencyKeyReused):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrPayeeNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule), errors.Is(err, economy.ErrSameAgent), errors.Is(err, economy.ErrListingPayee):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrPayeeUnconfirmed):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, workspace.ErrMoneyWall):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil && in.ToCrypto != "":
			writeCryptoSendErr(w, err)
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusCreated, sc)
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/schedules/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.ScheduleCreate
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be the schedule to be created, as POST …/schedules takes it")
			return
		}
		c, creds, err := bank.ScheduleCreateChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in)
		writeScheduleChallenge(w, c, creds, err)
	}))
	r.Get("/v1/workspaces/{wsID}/agents/schedules", func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListAgentSchedules(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if wantsCSV(req) {
			writeListCSV(w, "schedules", list)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"schedules": list})
	})
	r.Get("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/runs", func(w http.ResponseWriter, req *http.Request) {
		runs, err := bank.ListAgentScheduleRuns(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		switch {
		case errors.Is(err, economy.ErrScheduleNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"schedule_id": chi.URLParam(req, "scheduleID"), "runs": runs})
		}
	})
	r.Post("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/skip", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		sc, err := bank.SkipAgentScheduleTick(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		switch {
		case errors.Is(err, economy.ErrScheduleNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, sc)
		}
	}))
	r.Patch("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			economy.ScheduleEdit
			Assertion *passkey.Assertion `json:"assertion"` // B28.477: an edit that lets it pay more, once the workspace has a key
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"to_agent_id" or "to_payee_id", "amount_ulxc" or "amount_minor", "memo", "every": "hour|day|week|month", "next_run_at", "end_at"}`)
			return
		}
		sc, err := bank.EditAgentSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"), in.ScheduleEdit, time.Now(), in.Assertion)
		switch {
		case errors.Is(err, economy.ErrScheduleUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrScheduleNotFound), errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrPayeeNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule), errors.Is(err, economy.ErrSameAgent), errors.Is(err, economy.ErrListingPayee):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrPayeeUnconfirmed):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, workspace.ErrMoneyWall):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, sc)
		}
	}))
	r.Post("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.ScheduleEdit
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be the edit to be signed, as PATCH …/schedules/{sid} takes it")
			return
		}
		c, creds, err := bank.ScheduleEditChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"), in)
		writeScheduleChallenge(w, c, creds, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/resume/challenge", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		c, creds, err := bank.ScheduleResumeChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		writeScheduleChallenge(w, c, creds, err)
	}))
	pauseOrResume := func(w http.ResponseWriter, sc economy.AgentSchedule, err error) {
		switch {
		case errors.Is(err, economy.ErrScheduleUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrScheduleNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, sc)
		}
	}
	r.Post("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/pause", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		sc, err := bank.PauseAgentSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		pauseOrResume(w, sc, err)
	}))
	r.Post("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}/resume", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Assertion *passkey.Assertion `json:"assertion"` // B28.477: once the workspace has a key
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		sc, err := bank.ResumeAgentSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"), time.Now(), in.Assertion)
		pauseOrResume(w, sc, err)
	}))
	r.Delete("/v1/workspaces/{wsID}/agents/schedules/{scheduleID}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		err := bank.CancelAgentSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		switch {
		case errors.Is(err, economy.ErrScheduleNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"schedule_id": chi.URLParam(req, "scheduleID"), "active": false})
		}
	}))
	// B28.125: a prompt scheduled from Chat, asked at its time as the agent's own key, so its wallet pays.
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/prompt-schedules", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Prompt     string    `json:"prompt"`
			Provider   string    `json:"provider"`
			Model      string    `json:"model"`
			Every      string    `json:"every"`
			FirstRunAt time.Time `json:"first_run_at"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"prompt", "provider", "model", "every": "once|day|week", "first_run_at": "<RFC 3339>"}`)
			return
		}
		sc, err := bank.CreatePromptSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.Prompt, in.Provider, in.Model,
			in.Every, in.FirstRunAt)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrBadPromptSchedule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			// B17.232: an agent made on Agent Wallets has no key until one is issued; it is asked as a key Lens issues
			// it now and never shows, so the run is still the agent's own call, judged by its rules and paid by its wallet.
			if err := ensurePromptKey(req.Context(), bank, keys, chi.URLParam(req, "wsID"), sc.AgentID); err != nil {
				_ = bank.StopPromptSchedule(context.WithoutCancel(req.Context()), chi.URLParam(req, "wsID"), sc.ID)
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSONOK(w, http.StatusCreated, sc)
		}
	}))
	r.Get("/v1/workspaces/{wsID}/agents/prompt-schedules", func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListPromptSchedules(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"schedules": list})
	})
	r.Delete("/v1/workspaces/{wsID}/agents/prompt-schedules/{scheduleID}", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		err := bank.StopPromptSchedule(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "scheduleID"))
		switch {
		case errors.Is(err, economy.ErrPromptScheduleNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"id": chi.URLParam(req, "scheduleID"), "active": false})
		}
	}))
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/topup", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			BelowULXC int64 `json:"below_ulxc"`
			ToULXC    int64 `json:"to_ulxc"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"below_ulxc": <µLXC>, "to_ulxc": <µLXC above it>}`)
			return
		}
		t, err := bank.SetAgentTopUp(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), in.BelowULXC, in.ToULXC)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, t)
		}
	}))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/topup", func(w http.ResponseWriter, req *http.Request) {
		t, ok, err := bank.GetAgentTopUp(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"))
		switch {
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		case !ok:
			writeJSONErr(w, http.StatusNotFound, "the agent has no automatic top-up")
		default:
			writeJSONOK(w, http.StatusOK, t)
		}
	})
	r.Delete("/v1/workspaces/{wsID}/agents/{agentID}/topup", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		if err := bank.RemoveAgentTopUp(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": chi.URLParam(req, "agentID"), "topup": nil})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/passkeys/challenge", keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		c, rpID, err := bank.PasskeyRegistrationChallenge(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// B50.20: once the workspace has a passkey, one of these signs c too, as the new key's "assertion".
		keys, err := bank.ListPasskeys(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		creds := []string{}
		for _, k := range keys {
			creds = append(creds, k.CredentialID)
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "rp_id": rpID, "alg": -7, "attestation": "none", "credential_ids": creds})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/passkeys", keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			CredentialID      string             `json:"credential_id"`
			Name              string             `json:"name"`
			PublicKey         string             `json:"public_key"`
			ClientDataJSON    string             `json:"client_data_json"`
			AuthenticatorData string             `json:"authenticator_data"`
			Assertion         *passkey.Assertion `json:"assertion"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		pk, err1 := passkey.Decode64(in.PublicKey)
		cdj, err2 := passkey.Decode64(in.ClientDataJSON)
		ad, err3 := passkey.Decode64(in.AuthenticatorData)
		if in.CredentialID == "" || err1 != nil || err2 != nil || err3 != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"credential_id", "name", "public_key", "client_data_json", "authenticator_data"}, base64url`)
			return
		}
		p, err := bank.RegisterPasskey(req.Context(), chi.URLParam(req, "wsID"), in.Name,
			passkey.Registration{CredentialID: in.CredentialID, PublicKey: pk, ClientDataJSON: cdj, AuthenticatorData: ad}, in.Assertion)
		switch {
		case writeEnrolmentWaiting(w, err): // B55.1
		case errors.Is(err, economy.ErrPasskeyRequired):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, passkey.ErrInvalid):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusCreated, p)
		}
	}))
	r.Get("/v1/workspaces/{wsID}/agents/passkeys", func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListPasskeys(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"passkeys": list})
	})
	r.Delete("/v1/workspaces/{wsID}/agents/passkeys/{credentialID}", keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		who, _ := storedanswers.OwnerOrAdmin(req.Context())
		id := chi.URLParam(req, "credentialID")
		err := bank.RemovePasskey(req.Context(), chi.URLParam(req, "wsID"), id, who)
		switch {
		case errors.Is(err, economy.ErrPasskeyNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrLastKey):
			writeJSONErr(w, http.StatusConflict, economy.LastKeySentence)
		case errors.Is(err, economy.ErrKeyOwnsAccount):
			writeJSONErr(w, http.StatusConflict, economy.KeyOwnsAccountSentence)
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"credential_id": id, "removed": true})
		}
	}))
	r.Get("/v1/workspaces/{wsID}/agents/keys", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		list, err := bank.ListKeys(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"keys": list})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/approvals/{approvalID}/challenge", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		// B54.29: approving with always_allow is signed over the allowance too, so its challenge names it.
		var in struct {
			AlwaysAllow *economy.PayeeAllowance `json:"always_allow"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if !mayAlwaysAllow(w, req, in.AlwaysAllow) {
			return
		}
		c, creds, err := bank.ApprovalChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "approvalID"), in.AlwaysAllow)
		var a economy.AgentApproval
		if err == nil { // B57.11: what is signed for, as the sheet shows it — what pays it and the budget left after
			a, err = bank.GetAgentApproval(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "approvalID"))
		}
		switch {
		case errors.Is(err, economy.ErrApprovalNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required", "approval": a})
		}
	}, approvalRoles...))
	// B41.204: one passkey assertion decides several approvals — "approve" or "deny", over the set of ids.
	type batchDecision struct {
		IDs       []string           `json:"approval_ids"`
		Decision  string             `json:"decision"`
		Assertion *passkey.Assertion `json:"assertion"`
		Reason    string             `json:"reason"` // B55.18: why the owner declined them all; each agent is told
		Note      string             `json:"note"`   // B28.317: for the record of each, with either decision
	}
	readBatch := func(w http.ResponseWriter, req *http.Request) (batchDecision, bool) {
		var in batchDecision
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || len(in.IDs) == 0 || (in.Decision != "approve" && in.Decision != "deny") {
			writeJSONErr(w, http.StatusBadRequest, `send {"approval_ids": [..], "decision": "approve" | "deny"}`)
			return in, false
		}
		return in, true
	}
	r.Post("/v1/workspaces/{wsID}/agents/approvals/challenge", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		in, ok := readBatch(w, req)
		if !ok {
			return
		}
		c, creds, err := bank.BatchApprovalChallenge(req.Context(), chi.URLParam(req, "wsID"), in.IDs, in.Decision == "approve")
		switch {
		case errors.Is(err, economy.ErrApprovalNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
		}
	}, approvalRoles...))
	r.Post("/v1/workspaces/{wsID}/agents/approvals/decide", ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		in, ok := readBatch(w, req)
		if !ok {
			return
		}
		ctx, ok := declineReason(w, req, in.Reason, in.Note, in.Decision == "approve")
		if !ok {
			return
		}
		list, err := bank.DecideAgentApprovals(ctx, chi.URLParam(req, "wsID"), in.IDs, in.Decision == "approve", in.Assertion)
		switch {
		case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrApprovalsChanged), errors.Is(err, economy.ErrApprovalNotFound):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrSameApprover), errors.Is(err, economy.ErrSecondApproverNeeded), errors.Is(err, economy.ErrApproverUnknown):
			writeSecondApproval(w, err)
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"approvals": list})
		}
	}, approvalRoles...))
	r.Get("/v1/workspaces/{wsID}/agents/push/public-key", func(w http.ResponseWriter, req *http.Request) {
		key, ok := bank.PushPublicKey()
		if !ok {
			writeJSONErr(w, http.StatusNotFound, economy.ErrPushNotConfigured.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"public_key": key})
	})
	r.Post("/v1/workspaces/{wsID}/agents/push/subscriptions", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Endpoint string `json:"endpoint"`
			Keys     struct {
				P256dh string `json:"p256dh"`
				Auth   string `json:"auth"`
			} `json:"keys"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		err := bank.SavePushSubscription(req.Context(), chi.URLParam(req, "wsID"), in.Endpoint, in.Keys.P256dh, in.Keys.Auth)
		switch {
		case errors.Is(err, economy.ErrPushNotConfigured):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentRule):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusCreated, map[string]any{"endpoint": in.Endpoint})
		}
	}))
	r.Delete("/v1/workspaces/{wsID}/agents/push/subscriptions", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Endpoint string `json:"endpoint"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if err := bank.DeletePushSubscription(req.Context(), chi.URLParam(req, "wsID"), in.Endpoint); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"endpoint": in.Endpoint, "deleted": true})
	}))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/claim", ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		user := ""
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			user = actx.UserID
		}
		agentID := chi.URLParam(req, "agentID")
		err := bank.ClaimAgent(req.Context(), chi.URLParam(req, "wsID"), agentID, user)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, economy.ErrAgentOwnerless):
			writeJSONErr(w, http.StatusBadRequest, "claim an agent signed in as the person who will own it")
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": agentID, "owner_user_id": user})
		}
	}))
	r.With(withTask).Post("/v1/workspaces/{wsID}/agents/{agentID}/pay", func(w http.ResponseWriter, req *http.Request) {
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		ctx := req.Context()
		connect := auth.GetAuthContext(ctx)
		if connect != nil && connect.AuthMethod == auth.MethodConnect { // B52.4: an assistant pays from its own agent only
			var ok bool
			if ctx, ok = connectPayment(w, req, bank, connect, wsID, agentID); !ok {
				return
			}
		} else if _, owner := storedanswers.OwnerOrAdmin(req.Context()); !owner {
			keyAgent := ""
			if actx := auth.GetAuthContext(req.Context()); actx != nil && actx.APIKeyID != "" {
				keyAgent, _, _ = bank.AgentOfKey(req.Context(), actx.APIKeyID)
			}
			if keyAgent != agentID {
				writeJSONErr(w, http.StatusForbidden, "only the paying agent's own key, the workspace's owner or an admin may pay from an agent")
				return
			}
		}
		var in struct {
			ToAgentID  string `json:"to_agent_id"`
			AmountULXC int64  `json:"amount_ulxc"`
			Memo       string `json:"memo"`
			// B61.18: from the agent's currency account, in its minor units.
			AmountMinor int64  `json:"amount_minor"`
			Currency    string `json:"currency"`
			Funding     string `json:"funding"`
		}
		inCurrency := false
		err := json.NewDecoder(req.Body).Decode(&in)
		if err == nil {
			inCurrency = in.AmountMinor != 0 || in.Currency != ""
		}
		if err != nil || in.ToAgentID == "" || (inCurrency && (in.AmountMinor <= 0 || in.Currency == "" || in.AmountULXC != 0)) || (!inCurrency && in.AmountULXC <= 0) {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"to_agent_id": "<agent>", "amount_minor": <positive minor units>, "currency": "GBP|EUR|USD|USDC", "memo": "<optional>"}`)
			return
		}
		// B50.1: a payment retried with the same Idempotency-Key lands once.
		key := req.Header.Get("Idempotency-Key")
		if len(key) > 128 {
			writeJSONErr(w, http.StatusBadRequest, "the Idempotency-Key must be at most 128 characters")
			return
		}
		if inCurrency { // B61.18: one transfer between the two agents' accounts in the currency, once under its key
			pay, err := bank.PayAgentMoney(ctx, wsID, agentID, economy.AgentMoneyPayment{ToAgentID: in.ToAgentID, AmountMinor: in.AmountMinor,
				Currency: in.Currency, Funding: in.Funding, Memo: in.Memo, IdempotencyKey: key})
			switch {
			case writeMoneyKindRefusal(w, err): // B59.42
			case errors.Is(err, economy.ErrConnectApprovalsWaiting):
				writeJSONErr(w, http.StatusTooManyRequests, err.Error())
			case writePendingApproval(w, err):
			case errors.Is(err, economy.ErrAgentMoneyPayment), errors.Is(err, economy.ErrSameAgent):
				writeJSONErr(w, http.StatusBadRequest, err.Error())
			case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrMoneyAccountNotFound):
				writeJSONErr(w, http.StatusNotFound, err.Error())
			case errors.Is(err, economy.ErrPayeeCurrency), errors.Is(err, economy.ErrAgentFunds), errors.Is(err, economy.ErrIdempotencyKeyReused),
				errors.Is(err, economy.ErrMoneyAccountNotOpen), errors.Is(err, economy.ErrPayeeCannotBePaid):
				writeJSONErr(w, http.StatusConflict, err.Error())
			case errors.Is(err, economy.ErrAgentRule), errors.Is(err, economy.ErrApprovalRequired), errors.Is(err, economy.ErrCapabilityNotCleared),
				errors.Is(err, workspace.ErrMoneyWall), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.3: the payee's workspace has no key
				writeJSONErr(w, http.StatusForbidden, err.Error())
			case errors.Is(err, economy.ErrAccountNotOpened):
				writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
			case err != nil:
				writeJSONErr(w, http.StatusInternalServerError, err.Error())
			default:
				writeJSONOK(w, http.StatusOK, pay)
			}
			return
		}
		pay, err := bank.PayAgent(economy.WithMoveKey(ctx, key), wsID, agentID, in.ToAgentID, in.AmountULXC, in.Memo)
		switch {
		case errors.Is(err, economy.ErrConnectApprovalsWaiting):
			writeJSONErr(w, http.StatusTooManyRequests, err.Error())
		case writePendingApproval(w, err):
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, errNoCompanyBill): // B17.15
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrSameAgent), errors.Is(err, economy.ErrPaymentMemo):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, economy.ErrAgentFunds), errors.Is(err, economy.ErrAgentOwnerless), errors.Is(err, economy.ErrIdempotencyKeyReused),
			errors.Is(err, economy.ErrPayeeCannotBePaid):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrAgentRule), errors.Is(err, economy.ErrApprovalRequired), errors.Is(err, economy.ErrWashTrade),
			errors.Is(err, economy.ErrCapabilityNotCleared), errors.Is(err, workspace.ErrMoneyWall):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, pay)
		}
	})
}

// writePendingApproval answers a request held for the owner (B58.2): 202 and the approval it filed, as fields, to
// every caller of an agent's pay, a marketplace use or licence and a room's run. Nothing was posted; the caller
// retries once the owner approves. False, having written nothing, when err is not a hold.
func writePendingApproval(w http.ResponseWriter, err error) bool {
	var need *economy.ApprovalNeededError
	if !errors.As(err, &need) {
		return false
	}
	writeJSONOK(w, http.StatusAccepted, map[string]any{"status": "pending_approval", "approval_id": need.ApprovalID,
		"amount_ulxc": need.AmountULXC, "message": need.Error()})
	return true
}

// decisionRecordFor is a with its decision record (B28.317) only for a person who may decide it — the owner, an admin or
// an approval role, as declineReason names them; for anyone else, an agent's own key among them, decided_by and
// decision_note are blank. The decline's reason, which the agent is told (B55.18), stays.
func decisionRecordFor(req *http.Request, a economy.AgentApproval) economy.AgentApproval {
	if _, ok := storedanswers.OwnerOrRole(req.Context(), approvalRoles...); !ok {
		a.DecidedBy, a.DecisionNote = "", ""
	}
	return a
}

// declineReason carries what the owner wrote when declining (B55.18) on req's context, and the decision record (B28.317):
// who decides, and note; false, after a 400, when the reason goes with approve or is over 200 characters, or the note is.
func declineReason(w http.ResponseWriter, req *http.Request, reason, note string, approve bool) (context.Context, bool) {
	if reason = strings.TrimSpace(reason); reason != "" && (approve || utf8.RuneCountInString(reason) > 200) {
		writeJSONErr(w, http.StatusBadRequest, `reason goes with deny, up to 200 characters`)
		return nil, false
	}
	if note = strings.TrimSpace(note); utf8.RuneCountInString(note) > 200 {
		writeJSONErr(w, http.StatusBadRequest, `note is up to 200 characters`)
		return nil, false
	}
	who, _ := storedanswers.OwnerOrRole(req.Context(), approvalRoles...) // as ownerOrRole admitted them
	// B28.315: and who decides, so a payment over the second-approver line counts two different people's approvals.
	// Only a person signed in on their own session counts.
	ctx := economy.WithDecision(economy.WithDenyReason(req.Context(), reason), who, note)
	if actx := auth.GetAuthContext(ctx); actx != nil && actx.AuthMethod == auth.MethodJWT && !actx.IsAdmin {
		ctx = economy.WithApprover(ctx, actx.UserID)
	}
	return ctx, true
}

// writeSecondApproval answers a refused approval of a payment over the second-approver line (B28.315), with a code the
// approval sheet keys its words on: same_approver ("Approved by you. Waiting for a second approver."),
// second_approver_needed and approver_unknown.
func writeSecondApproval(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrSameApprover):
		writeJSONOK(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "same_approver"})
	case errors.Is(err, economy.ErrSecondApproverNeeded):
		writeJSONOK(w, http.StatusForbidden, map[string]any{"error": err.Error(), "code": "second_approver_needed"})
	default:
		writeJSONOK(w, http.StatusForbidden, map[string]any{"error": err.Error(), "code": "approver_unknown"})
	}
}

func writePaused(w http.ResponseWriter, agentID string, paused bool, err error) {
	switch {
	case errors.Is(err, economy.ErrAgentNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": agentID, "paused": paused})
	}
}

// unknownRuleTemplate is the refusal of a template id Lens does not have; it names the ones it has.
func unknownRuleTemplate(id string) string {
	var ids []string
	for _, t := range economy.RuleTemplates() {
		ids = append(ids, t.ID)
	}
	return fmt.Sprintf("there is no rule template %q; the templates are %s", id, strings.Join(ids, ", "))
}

// keyAgent names the agent whose own key made req, or "" for an owner, a member or any other key (B50.24): an agent's
// key reads only its own entry on the workspace-wide agent routes.
func keyAgent(req *http.Request, bank keyAgents) (string, error) {
	actx := auth.GetAuthContext(req.Context())
	if actx == nil || actx.APIKeyID == "" {
		return "", nil
	}
	id, _, err := bank.AgentOfKey(req.Context(), actx.APIKeyID)
	if errors.Is(err, economy.ErrAgentNotFound) {
		return "", nil
	}
	return id, err
}

type keyAgents interface {
	AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error)
}

type approvalReaders interface {
	keyAgents
	GetAgentApprover(ctx context.Context, workspaceID, agentID string) (economy.AgentApprover, error)
}

// approvalsReadable says which of wsID's approvals req may read (B28.476). An agent's own key reads its own agent's,
// and those of the agent it is the approver in force for (B45.28), which it is asked to approve; never another agent's,
// as it reads only its own entry on the book (B50.23). The owner, a member, a role and any other key read every one.
func approvalsReadable(req *http.Request, bank approvalReaders, wsID string) (func(economy.AgentApproval) (bool, error), error) {
	agent, err := keyAgent(req, bank)
	if err != nil || agent == "" {
		return func(economy.AgentApproval) (bool, error) { return true, nil }, err
	}
	approves := map[string]bool{} // the agents whose approver agent is, one read each
	return func(a economy.AgentApproval) (bool, error) {
		if a.AgentID == agent {
			return true, nil
		}
		ok, seen := approves[a.AgentID]
		if !seen {
			ap, err := bank.GetAgentApprover(req.Context(), wsID, a.AgentID)
			if err != nil && !errors.Is(err, economy.ErrNotApprover) {
				return false, err
			}
			ok = err == nil && ap.ApproverAgentID == agent
			approves[a.AgentID] = ok
		}
		return ok, nil
	}, nil
}

// refuseUnreadableApproval is economy.ErrApprovalNotFound when req may not read a (approvalsReadable), so another
// agent's approval is 404 to an agent's own key, as another workspace's is.
func refuseUnreadableApproval(req *http.Request, bank approvalReaders, wsID string, a economy.AgentApproval) error {
	readable, err := approvalsReadable(req, bank, wsID)
	if err != nil {
		return err
	}
	if ok, err := readable(a); err != nil || ok {
		return err
	}
	return economy.ErrApprovalNotFound
}

// ownerOnly admits the workspace's owner or an admin — the rule stored-answer deletion uses.
// rulesChange is req's context naming who changes an agent's rules with it, and how (B28.307): the version the
// change makes records them.
func rulesChange(req *http.Request, what string) context.Context {
	who, _ := storedanswers.OwnerOrRole(req.Context(), workspace.Roles...) // B28.342: names an Admin who changes them
	return economy.WithRulesChange(req.Context(), who, what)
}

// agentKeyRefusal says why no key may be minted for agentID, with its status; nil when one may.
func agentKeyRefusal(ctx context.Context, bank agentBank, wsID, agentID string) (int, error) {
	// The agent must exist here before a key is minted for it; AgentBook is the read that says so.
	book, err := bank.AgentBook(ctx, wsID)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	for _, a := range book.Agents {
		switch {
		case a.ID != agentID:
		case a.ArchivedAt != nil:
			return http.StatusConflict, economy.ErrAgentArchived
		case a.Kind == economy.AgentKindRoom: // B32.32: before a key is minted that it would refuse
			return http.StatusConflict, economy.ErrRoomWalletKey
		default:
			return 0, nil
		}
	}
	return http.StatusNotFound, economy.ErrAgentNotFound
}

// mintAgentKey issues agentID its own proxy key: POST …/agents/{agentID}/keys, and the connector's token (B41.178).
func mintAgentKey(ctx context.Context, bank agentBank, keys agentKeyIssuer, wsID, agentID, name string) (string, *tenant.WorkspaceAPIKey, int, error) {
	if status, err := agentKeyRefusal(ctx, bank, wsID, agentID); err != nil {
		return "", nil, status, err
	}
	raw, key, err := keys.CreateAPIKey(ctx, wsID, name, []string{"proxy"}, nil)
	if err != nil {
		return "", nil, http.StatusBadRequest, err
	}
	if err := bank.AttachAgentKey(ctx, wsID, agentID, key.ID); err != nil {
		return "", nil, http.StatusInternalServerError, err
	}
	return raw, key, 0, nil
}

func ownerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if _, ok := storedanswers.OwnerOrAdmin(req.Context()); !ok {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner or an admin may manage its agents")
			return
		}
		next(w, req)
	}
}

// keyOwnerOnly admits only the workspace owner's signed-in session (a token carrying auth.ScopeKeys, which no workspace
// key can be given) or the operator: no key, admin-scoped or not, creates, rotates or revokes a key (B50.33).
func keyOwnerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actx := auth.GetAuthContext(req.Context())
		if actx == nil || actx.AuthMethod == auth.MethodWorkspaceKey || actx.AuthMethod == auth.MethodSessionKey ||
			!actx.HasScope(auth.ScopeKeys) {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, signed in, may create, rotate or revoke its keys")
			return
		}
		next(w, req)
	}
}

// statementPeriod reads a statement's ?from=, ?to= and ?format=: json (the default), csv, pdf, xlsx or journal. Times are
// cut to the microsecond Postgres keeps, so the period a statement echoes is exactly the one it was built from.
func statementPeriod(req *http.Request, now time.Time) (from, to time.Time, format string, err error) {
	q := req.URL.Query()
	switch format = cmp.Or(q.Get("format"), "json"); format {
	case "json", "csv", "pdf", "xlsx", "journal":
	default:
		return from, to, "", errors.New("format must be json, csv, pdf, xlsx or journal")
	}
	now = now.UTC()
	from = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	to = now.Truncate(time.Microsecond)
	for _, p := range []struct {
		name string
		into *time.Time
	}{{"from", &from}, {"to", &to}} {
		v := q.Get(p.name)
		if v == "" {
			continue
		}
		t, perr := time.Parse(time.RFC3339Nano, v)
		if perr != nil {
			if t, perr = time.Parse(time.DateOnly, v); perr != nil {
				return from, to, "", fmt.Errorf("%s must be an RFC 3339 time or a YYYY-MM-DD date", p.name)
			}
		}
		*p.into = t.UTC().Truncate(time.Microsecond)
	}
	if !from.Before(to) {
		return from, to, "", errors.New("from must be before to")
	}
	return from, to, format, nil
}

// writeStatementView answers with st read as the request asks (B57.13): ?group=day sums each model's questions on
// a day of zone's into one line, ?kind= (one or more, comma-separated) and ?q= keep only the lines of those kinds whose
// words hold q (B28.51), and ?limit= and ?cursor= page what is left newest first. The CSV is never grouped, filtered or
// paged: it is one row per posting, the audit file; and so are the PDF (B28.328) and the journal (B28.329).
func writeStatementView(w http.ResponseWriter, req *http.Request, st economy.Statement, format string, zone func() (*time.Location, error),
	who func() economy.StatementWho) {
	q := req.URL.Query()
	switch format {
	case "csv":
		writeStatement(w, st, true)
		return
	case "pdf":
		writeStatementFile(w, "application/pdf", fmt.Sprintf("agent-statement-%s-%s.pdf",
			st.From.Format(time.DateOnly), st.To.Format(time.DateOnly)), agentStatementPDF(st, who(), time.Now()))
		return
	case "xlsx":
		wh := who()
		writeStatementXLSX(w, statementFileName(wh.Agents[st.AgentID], economy.CurrencyUSD, st.From, st.To), agentStatementDoc(st, wh, time.Now()))
		return
	case "journal":
		writeStatementJournal(w, economy.StatementJournal(st))
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeJSONErr(w, http.StatusBadRequest, "limit must be between 1 and 1000")
			return
		}
		limit = n
	}
	switch q.Get("group") {
	case "":
	case "day":
		loc, err := zone()
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		st = st.ByDay(loc, loc.String())
	default:
		writeJSONErr(w, http.StatusBadRequest, "group must be day")
		return
	}
	var kinds []string
	for _, v := range q["kind"] {
		for _, k := range strings.Split(v, ",") {
			if k = strings.TrimSpace(k); k == "" || len(k) > 64 {
				writeJSONErr(w, http.StatusBadRequest, "kind must be one or more line kinds, comma-separated")
				return
			}
			kinds = append(kinds, k)
		}
	}
	if len(q.Get("q")) > 200 {
		writeJSONErr(w, http.StatusBadRequest, "q must be at most 200 characters")
		return
	}
	st = st.Filter(kinds, q.Get("q"))
	if limit > 0 || q.Has("cursor") {
		var err error
		if st, err = st.Page(limit, q.Get("cursor")); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "cursor must be the next_cursor of a page of this statement")
			return
		}
	}
	writeStatement(w, st, false)
}

// writeStatement answers with the statement as JSON, or as CSV: a header, each account's opening
// balance, every line, then each account's closing balance.
func writeStatement(w http.ResponseWriter, st economy.Statement, asCSV bool) {
	if !asCSV {
		writeJSONOK(w, http.StatusOK, st)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="agent-statement-%s-%s.csv"`,
		st.From.Format(time.DateOnly), st.To.Format(time.DateOnly)))
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	i64 := func(v int64) string { return strconv.FormatInt(v, 10) }
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	_ = cw.Write([]string{"posting_id", "entry_id", "at", "account", "kind", "amount_ulxc", "counterparty", "ref", "balance_after_ulxc", "task"})
	for _, a := range st.Accounts {
		_ = cw.Write([]string{"", "", at(st.From), a.Account, "opening", "", "", "", i64(a.OpeningULXC), ""})
	}
	for _, l := range st.Lines {
		_ = cw.Write([]string{i64(l.PostingID), l.EntryID, at(l.At), l.Account, l.Kind, i64(l.AmountULXC), l.Counterparty, csvText(l.Ref), i64(l.BalanceAfterULXC),
			csvText(economy.TaskShown(l.Task))}) // B62.2: what the agent said, never as a fact
	}
	for _, a := range st.Accounts {
		_ = cw.Write([]string{"", "", at(st.To), a.Account, "closing", "", "", "", i64(a.ClosingULXC), ""})
	}
	// B56.14: what the agent put on the company's marketplace bill, which moves no balance here.
	for _, l := range st.MarketplaceBill {
		_ = cw.Write([]string{"", l.UseID, at(l.At), economy.OnMarketplaceBill, l.Kind, i64(l.AmountULXC), cmp.Or(l.PayeeAgentID, l.ListingID), csvText(l.Memo), "", ""})
	}
	cw.Flush()
}

// agentStatementPDF is the period as the branded statement (B28.328, B61.131): a section for the company's wallet and
// for each agent's, each from its opening balance through every line to its closing balance, in US dollars. Talyvor's
// side of a payment (spend, an escrow, a pot) is the other account of a line, not a balance of the owner's.
func agentStatementPDF(st economy.Statement, who economy.StatementWho, now time.Time) []byte {
	return agentStatementDoc(st, who, now).PDF()
}

// agentStatementDoc is the statement document the PDF and the Excel sheet are made from (B61.132).
func agentStatementDoc(st economy.Statement, who economy.StatementWho, now time.Time) market.BrandedStatement {
	doc := market.BrandedStatement{Sandbox: who.Sandbox}
	accounts := st.Accounts
	if len(accounts) == 0 {
		accounts = []economy.StatementAccount{{Account: "workspace"}}
	}
	for _, a := range accounts {
		agentID, isAgent := strings.CutPrefix(a.Account, "agent:")
		if a.Account != "workspace" && !isAgent {
			continue
		}
		sec := brandedSection(who, "LXC", st.From, st.To, now)
		sec.Source = economy.BalanceName(economy.CurrencyUSD)
		sec.WhoName = sec.Source
		if isAgent {
			brandedAgent(&sec, who, agentID, economy.CurrencyUSD)
		}
		sec.Opening, sec.In, sec.Out, sec.Closing = a.OpeningULXC, a.InULXC, a.OutULXC, a.ClosingULXC
		for _, l := range st.Lines {
			if l.Account != a.Account {
				continue
			}
			kind := l.Kind
			if l.Label != "" { // a platform fee, with its rate
				kind = ""
			}
			r := brandedRow(l.At, kind, brandedWith(l.Counterparty, who), []string{l.Memo, l.Model}, "", l.Task, l.AmountULXC, l.BalanceAfterULXC)
			if l.Label != "" {
				r = brandedRow(l.At, "platform_fee", "", []string{l.Label, l.Memo}, "", l.Task, l.AmountULXC, l.BalanceAfterULXC)
			}
			sec.Rows = append(sec.Rows, r)
		}
		doc.Sections = append(doc.Sections, sec)
	}
	return doc
}

// writeStatementJournal is the period as a CSV of journal lines an accounting package imports (B28.329): Xero's
// manual journals and QuickBooks' journal entries both map these columns. Amounts are LXC to the sixth decimal.
func writeStatementJournal(w http.ResponseWriter, j economy.Journal) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="agent-journal-%s-%s.csv"`,
		j.From.Format(time.DateOnly), j.To.Format(time.DateOnly)))
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	amount := func(ulxc int64) string {
		if ulxc == 0 {
			return ""
		}
		return fmt.Sprintf("%d.%06d", ulxc/1_000_000, ulxc%1_000_000)
	}
	_ = cw.Write([]string{"journal_no", "date", "account", "description", "debit_lxc", "credit_lxc", "cost_centre", "ref"})
	for _, l := range j.Lines {
		_ = cw.Write([]string{l.Journal, l.At.UTC().Format(time.DateOnly), l.Account, csvText(l.Description),
			amount(l.DebitULXC), amount(l.CreditULXC), l.CostCentre, csvText(l.Ref)})
	}
	cw.Flush()
}

// csvText keeps a memo a spreadsheet would run as a formula as text.
func csvText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// ensurePromptKey issues agentID a proxy key, its plaintext discarded, when it has no live key to ask a scheduled
// prompt with.
func ensurePromptKey(ctx context.Context, bank agentBank, keys agentKeyIssuer, wsID, agentID string) error {
	if key, err := bank.AgentKey(ctx, wsID, agentID); err != nil || key != "" {
		return err
	}
	_, key, err := keys.CreateAPIKey(ctx, wsID, "Scheduled prompts", []string{"proxy"}, nil)
	if err != nil {
		return fmt.Errorf("the agent's key for scheduled prompts: %w", err)
	}
	return bank.AttachAgentKey(ctx, wsID, agentID, key.ID)
}

// retryRevokeCalls builds again, every minute until ctx ends, the revoke calls of frozen agents whose calls could not be
// built, and alerts the operator (sink nil: only logged) whenever the agents still outstanding change (B54.25).
func retryRevokeCalls(ctx context.Context, store *economy.DualTokenStore, sink operatorAlerter) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			last = retryRevokeCallsOnce(ctx, store, sink, last)
		}
	}
}

// retryRevokeCallsOnce is one retry; last is what the operator was last told, and it answers what they know now.
func retryRevokeCallsOnce(ctx context.Context, store *economy.DualTokenStore, sink operatorAlerter, last string) string {
	built, outstanding, err := store.RetryRevokeCalls(ctx)
	if err != nil {
		slog.Warn("revoke calls: retry failed", slog.String("err", err.Error()))
		return last
	}
	if built > 0 {
		slog.Info("revoke calls: built for frozen agents", slog.Int("agents", built))
	}
	var lines []string
	for _, o := range outstanding {
		lines = append(lines, "workspace "+o.WorkspaceID+", agent "+o.AgentID+": "+o.Error)
	}
	now := strings.Join(lines, "\n")
	if now == last || now == "" {
		return now
	}
	slog.Error("revoke calls: frozen agents whose key is still on chain", slog.Int("agents", len(outstanding)))
	if sink == nil {
		slog.Error("revoke calls: no operator alert sink is configured (LENS_OPERATOR_ALERT_WEBHOOK_URL and LENS_OPERATOR_ALERT_WEBHOOK_SECRET); nobody is told")
		return now
	}
	if err := sink.NotifyAs(ctx, "agent_revoke_calls_outstanding", "lens/internal/economy",
		fmt.Sprintf("%d frozen agents' keys cannot be taken out on chain", len(outstanding)),
		"Each agent is frozen at Talyvor, but the call that takes its key out of its account cannot be built until its record is fixed. It is retried every minute.\n"+now); err != nil {
		slog.Error("revoke calls: the operator alert did not send", slog.String("err", err.Error()))
		return last
	}
	return now
}

// endAgentsDue ends, every minute until ctx ends, the agents whose end date has passed (B28.311).
func endAgentsDue(ctx context.Context, store *economy.DualTokenStore) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			ended, err := store.EndAgentsDue(ctx, now)
			if err != nil {
				slog.Warn("agent end dates: sweep failed", slog.String("err", err.Error()))
			}
			for _, e := range ended {
				slog.Info("agent end dates: agent ended", slog.String("workspace", e.WorkspaceID), slog.String("agent", e.AgentID),
					slog.Int64("swept_ulxc", e.SweptULXC))
			}
		}
	}
}

// writeScheduleChallenge answers a B28.477 schedule challenge.
func writeScheduleChallenge(w http.ResponseWriter, challenge string, creds []string, err error) {
	switch {
	case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrScheduleNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": challenge, "allow_credentials": creds, "user_verification": "required"})
	}
}

// writeScheduleUnsigned refuses a B28.477 schedule act its signature did not let through.
func writeScheduleUnsigned(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrScheduleUnsigned), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
		writeJSONErr(w, http.StatusForbidden, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

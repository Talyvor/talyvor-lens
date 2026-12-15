// Package tenantdata declares, in one place, every table that holds a customer's data and what
// must happen to it when that customer leaves.
//
// WHY THIS EXISTS WITHOUT A DELETION ENDPOINT. Deletion is done by hand today, and the policy says
// so. This is what makes a by-hand deletion possible at all: `workspace_id` has NO foreign key
// anywhere in the schema (`REFERENCES workspaces` appears zero times across 111 migrations), so
// there is no ON DELETE CASCADE to lean on. Removing a customer means an explicit DELETE against
// every table carrying the column — and the only way to know that list is to write it down and
// keep it honest.
//
// THE GUARD IS THE POINT, not the list. manifest_test.go reads the LIVE SCHEMA and fails when a
// tenant-keyed table is not classified here. Without it this file decays the moment someone adds a
// migration, and a by-hand deletion silently misses a table — which is worse than having no
// procedure, because it produces a confident claim that someone's data is gone.
//
// ⚠ W6.26 — AND THE GUARD'S POPULATION WAS THE THING THAT WAS WRONG. It asked the schema for
// tables with a column named exactly `workspace_id`. 58 of the 99 tables answer to that. But the
// tenant key is spelled SIX other ways in this schema — measured, not guessed:
//
//	workspace_id              58   owner_workspace_id      2
//	contributor_workspace_id   8   attester_workspace_id   1
//	requester_workspace_id     5   author_workspace_id     1
//	                               source_workspace        1
//
// ⚠ Those are TABLE counts, and the first draft of this comment had 9 and 6 rather than 8 and 5
// because it counted two VIEWS — distill_royalty_margin and pool_royalty_margin — as tables. The
// widened guard listed them as unclassified tenant tables too, which would have been a false
// finding of exactly the flattering kind: a view holds no rows and a DELETE against one fails.
// TestPopulationExcludesViews is that mistake, kept.
//
// Twelve tables carry one of the other six and NO bare workspace_id, so the guard could not see
// them, so nobody classified them, so a by-hand erasure misses them. A thirteenth — workspace_configs
// — is keyed by `id` like `workspaces` is, and the guard hand-exempted `workspaces` by name rather
// than admitting the category existed.
//
// ⚠ THE SHAPE OF THE MISS IS WORTH MORE THAN THE COUNT. tenant.Store owns exactly two tables and
// says so in its own comment: `workspace_configs` and `workspace_api_keys`. One of them was
// classified and one was not, and the only difference between them is how the column is spelled.
// A population boundary drawn on a NAME will always cut somewhere the data does not.
//
// The population is now: relkind r/p (not views — see the control in manifest_test.go), not a
// partition, and either a column matching %workspace% or membership of MappingTables below.
package tenantdata

// MappingTables are the tables whose PRIMARY KEY *is* the workspace id, so no column matching
// %workspace% exists to discover them by. The schema cannot tell us that `id` means a workspace
// here and a row id elsewhere, so this is declared — but it is declared, checked (every name must
// exist and must be classified), and no longer a silent exemption inside a test.
//
// ⚠ `workspaces` was already exempt, by name, in the staleness check. `workspace_configs` was not,
// and that is the whole finding: the exemption named one member of a category instead of naming
// the category.
var MappingTables = []string{"workspaces", "workspace_configs"}

// Disposition is what happens to a table's rows when a customer leaves.
type Disposition int

const (
	// Delete — rows are removed. This is the default for customer data and covers the bulk of
	// what is actually sensitive: cached answers, embeddings, prompts, keys, sessions, config.
	Delete Disposition = iota

	// Retain — rows stay, with a legal reason recorded below. These are audit-guarded: migration
	// 0055's audit_block_mutation raises on UPDATE **and** DELETE, so they can be neither removed
	// nor rewritten. That is deliberate and this manifest does not propose changing it.
	Retain

	// NotTenantScoped — the table carries a workspace_id column but holds no customer content:
	// operational bookkeeping that references a workspace without describing anybody. Classified
	// explicitly so the guard cannot be satisfied by silence.
	NotTenantScoped
)

// String names the disposition. Without it the guards' failure messages print the raw iota —
// "classified 0" — which reads as a missing value rather than as Delete. Control T5 produced
// exactly that message and it was the message that was wrong, not the guard.
func (d Disposition) String() string {
	switch d {
	case Delete:
		return "Delete"
	case Retain:
		return "Retain"
	case NotTenantScoped:
		return "NotTenantScoped"
	}
	return "Disposition(unknown)"
}

// Entry is one table's classification and the reason for it.
type Entry struct {
	Disposition Disposition
	// Why is required for Retain and NotTenantScoped: a classification without a reason is an
	// assertion, and the next person cannot tell a decision from an oversight.
	Why string
}

// Manifest maps table name → disposition. Partitioned tables appear ONCE, under the parent:
// a DELETE against the parent reaches every partition, and listing the eight children of each
// would be noise that rots the moment the partition count changes.
var Manifest = map[string]Entry{
	// ─── RETAIN: audit-guarded (migration 0055). Cannot be deleted OR updated. ────────────────
	//
	// These are the financial and provenance record. UK GDPR erasure is not absolute — it yields
	// to legal obligation and to the establishment or defence of legal claims, and accounting
	// records are the standard example. Deleting audit_block_mutation to satisfy an erasure
	// request would trade a working integrity control for the appearance of compliance, and would
	// leave us unable to prove what we charged anyone.
	//
	// ⚠ Note these cannot be ANONYMISED either: the trigger blocks UPDATE, so the workspace_id
	// column cannot be rewritten. Unlinkability comes from deleting the MAPPING instead — the
	// workspace row, its keys and its sessions — after which these rows reference a derived id
	// (u + base32(sha256(issuer‖sub))) that resolves to nobody. That is pseudonymisation, not
	// anonymisation, and the distinction is a lawyer's to draw.
	"lens_token_ledger":   {Retain, "audit-guarded (0055): LENS mint/spend record; financial-record retention"},
	"lxc_ledger":          {Retain, "audit-guarded (0055): LXC money ledger; financial-record retention"},
	"request_attribution": {Retain, "audit-guarded (0055): provenance of what was served and to whom"},
	"povi_receipts":       {Retain, "audit-guarded (0055): signed compute receipts; tamper-evidence record"},
	// B21.3 (0138): who asked for a deletion and what was deleted — the record that it was done. No
	// question or answer is held in either.
	"deletion_requests":         {Retain, "B21.3: the record that erasure was requested and completed"},
	"workspace_requests":        {Retain, "B59.27: the record that support, a complaint, closing the account, an export or a deletion was asked for and how Talyvor answered, as B21.3 keeps deletion_requests"},
	"account_deletions":         {Retain, "B52.37: the record that the person deleted their account, and when; the workspace's tokens issued before it are refused against it"},
	"stored_answer_deletions":   {Retain, "B21.3: the audit log of each deletion of stored answers"},
	"answer_removals":           {Retain, "B23.1: who marked a served answer wrong, and what was removed; holds no question or answer"},
	"agent_postings":            {Retain, "B19.1: audit-guarded (0140, append-only): the agents' double-entry LXC ledger; financial-record retention"},
	"agent_card_authorizations": {Retain, "B19.12: audit-guarded (0156, append-only): every agent card authorisation, approved or declined, and the LXC it debited; financial-record retention"},
	"agent_payee_payments":      {Retain, "B28.304: audit-guarded (0191, append-only): every payment an agent's rules let through and whom it paid, which its per-payee daily caps count; financial-record retention"},
	"agent_rule_spends":         {Retain, "B61.41: audit-guarded (2611160734b, append-only): what each movement rules in pounds or euros let through was worth in their currency then, which their period limits count; financial-record retention"},
	"payment_proofs":            {Retain, "B62.1: audit-guarded (2611162348b, append-only): for each payment an agent's rules let through, what the owner was shown and signed, the rule and rules version, and what was sent; financial-record retention"},
	"stopped_payments":          {Retain, "B62.9: audit-guarded (2611230421a, append-only): each payment stopped because it was not the one its approval showed, what was shown and would have been sent, and what differed; financial-record retention"},
	"agent_card_settlements":    {Retain, "B19.25: audit-guarded (0157, append-only): each capture, release and refund that settled an agent card authorisation, and the LXC it moved; financial-record retention"},
	"agent_transfers":           {Retain, "B22.3: keys `from_workspace_id`+`to_workspace_id`; audit-guarded (0159, append-only): each transfer of credits between two agents and its postings; financial-record retention"},
	"agent_tool_calls":          {Retain, "B19.9: audit-guarded (0145, append-only): every call an agent made to its wallet tools; the record of what it asked and was refused"},
	"market_earnings":           {Retain, "B20.2: audit-guarded (0149, append-only): a seller's share of each cleared use — money owed to them, paid out by B20.5"},
	"market_receipts":           {Retain, "B32.40: audit-guarded (0225, append-only): Talyvor's VAT receipt for each paid marketplace bill — a tax document kept as issued"},
	"market_self_bills":         {Retain, "B32.43: audit-guarded (0228, append-only): the self-billed invoice for each weekly payout, from the seller to Talyvor — a tax document kept as issued"},
	"market_refunds":            {Retain, "B20.4: audit-guarded (0152, append-only but for its Stripe credit): each refunded use of a taken-down listing — money given back to its buyer and taken from its seller"},
	"market_licences":           {Retain, "B32.19: audit-guarded (0202, only status, ends_at and auto_renew change): keys `buyer_workspace_id`: each licence a workspace bought, rented or subscribed to — what its billed purchase on market_uses paid for"},
	"test_crossing_reversals":   {Retain, "B26.15: keys `from_workspace_id`+`to_workspace_id`; audit-guarded (0177, append-only): each crossing between a test workspace and a real one that the operator reversed, naming the original row; financial-record retention"},
	"market_payouts":            {Retain, "B20.5: audit-guarded (0153, append-only but for its Stripe transfer): each payout of a seller's earnings, in money through Stripe or in credits"},
	"money_entries":             {Retain, "B30.2: audit-guarded (0221, append-only): every movement of money in pounds, euros, dollars and USDC, by idempotency key; its money_postings are append-only too; financial-record retention"},
	"compliance_cases":          {Retain, "B30.6: each sanctions match screening found on the workspace's payees and outside payments — the name screened, what it matched, the amount — and the operator's decision on it; B30.7: the workspace's transaction-monitoring cases; compliance record retention"},
	"compliance_alerts":         {Retain, "B30.7: each pattern transaction monitoring found in the workspace's payments — the rule, the payments, why — on its compliance case; compliance record retention"},
	"partner_calls":             {Retain, "B37.5: audit-guarded (0238, append-only): each call made to a money partner for the workspace — service, method, the caller's id, outcome and duration, never a reference, name or account number; the audit of what was asked of a partner"},
	"compliance_freezes":        {Retain, "B30.8: the operator's freeze on the workspace's money capabilities, while it stands — the case it is on, why, who and when; a deletion request does not lift a freeze, and the audit trail keeps its history"},
	"workspace_verifications":   {Retain, "B30.4: audit-guarded (0230, append-only): each verification check — level, method, status, date and the provider's evidence reference, never a document; customer due-diligence record retention"},
	"money_accounts":            {Retain, "B30.2: each account in pounds, euros, dollars or USDC; the append-only money_postings reference it by foreign key, so an account with money moved is closed, never deleted; financial-record retention"},
	"money_invoices":            {Retain, "B30.20: each invoice an agent's account issued — the customer, the lines and VAT, the pay link's token; its money_invoice_payments name the money_entries that paid it, and its money_invoice_reminders what was sent; financial-record retention"},
	"money_mandates":            {Retain, "B30.19: keys `workspace_id`+`payee_workspace_id`: each mandate an agent's account granted a payee — the limits, the expiry, the revocation, and an outside business's key only as its SHA-256; its money_mandate_pulls name the money_entries each pull posted; financial-record retention"},
	"permission_mandates":       {Retain, "B40.2: each permission mandate the person signed — what an assistant or an agent may prepare and pay, as the signed JSON with its passkey assertion, and its revocation; evidence of what the person allowed"},
	"negotiation_mandates":      {Retain, "B52.10: each negotiation mandate the owner signed for Counter — the task, target, walk-away, counterparties, channels and authority, as the signed JSON with its passkey assertion; evidence of what the owner allowed"},
	"negotiation_domains":       {Delete, "B54.7: the domains a workspace trades as in Counter's negotiations, who claimed each and when its own agent verified it"},
	"negotiation_signers":       {Delete, "B54.16: the agents that proved a workspace's negotiation domain — each one's signing domain and key thumbprint, so a confirmation from them is the workspace's own"},
	"negotiation_terms":         {Delete, "B52.10: the term sheet per counterparty — each offer and counter-offer's price, term, renewal, payment terms, SLA and extras, and the message sent with ours"},
	"negotiation_messages":      {Delete, "B52.12: the deal's timeline — each message Counter sent a counterparty (to a verified agent or for a web form) and each reply, with the agent's id or form URL it went to"},
	"negotiation_playbook_runs": {Delete, "B52.16: the marketplace playbook each negotiation runs, the use that billed it and the playbook's settings"},
	"payment_requests":          {Retain, "B40.3: each payment request an assistant or an agent prepared — the frozen payload and its hash, the client, the Idempotency-Key, and its payment_request_items: each payee, amount, reference and how it was judged against the mandates; evidence of what was asked for"},
	"payments_pool_measures":    {Retain, "B63.1: audit-guarded (2611170253b, append-only): the payments pool's measure of each settled Sandbox payment — the paying account, the payee as a hash of its details, what kind of payment it was and the assumed figures; no amount, name or detail of the payee"},
	"recurring_payment_plans":   {Retain, "B45.13: each list of recurring payments an assistant prepared — the Idempotency-Key, the mandate draft drawn up for the owner to sign, and who prepared it; its standing orders are agent_payment_schedules; evidence of what was asked for"},
	"assistant_limits":          {Delete, "B41.114: the daily limit the person set on what each assistant or key may prepare in payment requests, in each currency"},
	"payment_request_approvals": {Retain, "B40.5: each approval the person signed for a payment request — the statement shown (payload hash, payees, amounts, totals, expiry) and its passkey or device signature; evidence of what was authorised"},
	"audit_chain":               {Retain, "B40.5: the append-only, hash-chained record of each payment request — the request, each decision, the statement shown, the signature, and each payment provider call and its answer; evidence of every step"},
	"money_payment_quotes":      {Delete, "B30.22: each quote for an international payment — the account, the payee, the amount, the fee, the rate and what would arrive — kept so a payment can be made at it; a payment keeps the figures it was made at"},
	"instant_transfer_quotes":   {Delete, "B59.14: each Instant transfer quote — what is sent, the fee, the rate, what the beneficiary gets, when it arrives and the conversion quotes it locked for 30 seconds — kept so a transfer can be sent at it; a transfer keeps the figures it was sent at"},
	"instant_transfers":         {Retain, "B59.15: each Instant transfer an agent sent to a Talyvor account (B59.16: or to a saved payee's outside wallet, at the network and address it was paid at; B59.17: or to a saved payee's bank account, with the payout's entry and references and the rail's time) — the quote it was sent at, the accounts, what was sent, the fee and what arrived, where it stands, each leg's money entry and partner reference, and any reversal; it explains money_entries; financial-record retention"},
	"instant_transfer_legs":     {Retain, "B59.14: each leg of an Instant transfer as it ended — the conversion, the on-chain move or the bank payout, its partner's reference, its amount and its outcome; it explains the transfer; financial-record retention"},
	"money_conversions":         {Retain, "B56.23: each quote to convert between an agent's currency accounts, or (B59.51) the company's two sides — the accounts, the amount, the margin, the rate and what it buys — and the conversion made at it under its key; it explains money_entries; financial-record retention"},
	"plan_allowance_uses":       {Retain, "B61.58: each conversion, Instant transfer or payment out that used the account's monthly free allowance — which allowance, the currency, how much, the month and when it was given back; it explains a fee that was or was not taken; financial-record retention"},
	"included_answer_calls":     {Retain, "B68.100: each model call a reply turn made on one of its plan's included answers — the answer, the agent key, the call's request id, its bound and what it cost Talyvor; it explains a call the agent was not charged for; financial-record retention"},
	"money_payments":            {Retain, "B30.17: each payment out to a payee outside Talyvor — amount, reference, the payee's name as paid, and where it stood with the partner; it explains money_entries; financial-record retention"},
	"money_bank_topups":         {Retain, "B30.26: each top-up of credits by a payment from the customer's own bank — the amount, the credits it buys, the partner's reference, where it stands and the money entry it settled as; it explains money_entries; financial-record retention"},
	"money_payout_batches":      {Retain, "B30.21: each bulk payout uploaded — every row as validated, with why it was refused or the money_payments row it became and where that stood when sent; who approved it and when; financial-record retention"},
	"money_card_batches":        {Retain, "B46.10: each batch of single-use cards an agent asked for — purpose, merchants' caps, who approved it and when; it explains money_entries; financial-record retention"},
	"money_card_disputes":       {Retain, "B59.24: each dispute an owner opened on a card payment — the reason, where it stands with the issuer, and what a won dispute credited; it explains money_entries; financial-record retention"},
	"money_card_refunds":        {Retain, "B59.24: each merchant's refund of a card payment the issuer reported, and what it credited; it explains money_entries; financial-record retention"},
	"money_card_challenges":     {Retain, "B59.22: each 3-D Secure challenge an issuer sent on an agent's card — merchant, amount, the owner's approval it waited for, the answer and whether the issuer was told; financial-record retention"},
	"service_bookings":          {Retain, "B69.6: each booking an agent asked for — the plan item, the service, the amount, the approval it waited for and the service's reference; it explains money_entries; financial-record retention"},
	"money_card_spends":         {Retain, "B59.21: each card payment an agent asked for before paying on a preapproved card programme — merchant, amount, the approval it waited for, the one-time card or standing card raise it became; it explains money_entries; financial-record retention"},
	"money_physical_cards":      {Retain, "B53.19: the owner's physical cards — name on the card, delivery address and status, the issuer's reference and last four, which card replaced which; financial-record retention"},
	"money_cards":               {Retain, "B46.10: each single-use card — the merchant it was locked to, its cap, the issuer's reference and what it spent; it explains money_entries; financial-record retention"},
	"money_reusable_cards":      {Retain, "B53.2: each reusable card the owner issued, on their own wallet or an agent's — its limits, merchant categories, frozen or not and the issuer's reference; it explains money_entries; financial-record retention"},
	"money_card_authorizations": {Retain, "B46.10: each charge an issuer asked about on a card and Lens's answer, append-only; financial-record retention"},
	"money_payout_details":      {Delete, "B46.11: where the workspace is paid — an IBAN or a USDC address and its holder — and the partner's verification reference; nothing to keep once the workspace is gone"},
	"chain_movements":           {Retain, "B48.6: each transfer of a verified token into or out of an agent's crypto wallet as the chain shows it — transaction, counterparty address, amount, confirmations, its value when it moved (B48.28) — and the money_entries that posted or reversed it; it explains money_entries; financial-record retention"},
	"chain_reconciliations":     {Retain, "B48.6: each night's comparison of an agent's crypto wallet on the chain with the ledger — the balances and any difference; financial-record retention"},
	"travel_rule_transfers":     {Retain, "B48.7: the identity data — the payer's and the payee's names, wallets and addresses, and the payee's provider — that travelled with each payment to an address at another regulated provider; the Travel Rule's record (Regulation 2023/1113 Art. 26)"},
	"agent_crypto_sends":        {Retain, "B48.9: keys `workspace_id`+`to_workspace_id`: each USDC send from an agent's smart account — the address paid, amount, network, who asked and approved it, and its transaction; it explains chain_movements; financial-record retention"},
	"agent_crypto_batches":      {Retain, "B48.13: keyed by `workspace_id`: a batch of USDC sends the owner signed once — its agent, network and idempotency key; its lines are agent_crypto_sends; financial-record retention"},
	"agent_crypto_batch_lines":  {Retain, "B48.13: keyed by `workspace_id`: each line of a batch as asked, and why a line that never became a send failed; financial-record retention"},
	"crypto_address_proofs":     {Delete, "B48.7: each self-hosted address the owner proved they hold the key of, with the signed message; nothing to keep once the workspace is gone"},
	"money_allowances":          {Retain, "B30.27: each agent's monthly allowance in a currency — amount, day, sweep-back; its money_allowance_runs name the money_entries each month posted; financial-record retention"},
	"money_task_budgets":        {Retain, "B28.310: each agent's budget for one task — amount, end, what was spent and returned; it names the money_entries that funded and returned it; financial-record retention"},
	"wallet_moves":              {Retain, "B48.8: each top-up or cash-out of an agent's wallet — route, what it sold, the partner's fee, the rate, what it bought, the bank account it paid — and the money_entries row it posted; it explains money_entries; financial-record retention"},
	"money_earnings_payouts":    {Retain, "B46.11: keys `workspace_id`+`recipient_workspace_id`: each payout of earnings — a sale, a Room's split or a royalty — its source, agreement, amount and where it stood with the partner; it explains money_entries; financial-record retention"},

	// B48.7: its key is longer than the rest, so it stands apart rather than realign them.
	"money_quarantined_deposits": {Retain, "B48.7: each payment in from a flagged payer held for an operator — who it was from, how much, its partner's reference and case — and when it posted once released; it explains money_entries; financial-record retention"},

	// B59.30 (0379): their keys are longer than the rest, so they stand apart rather than realign them.
	"workspace_business_details": {Delete, "B59.30: a Business workspace's company name and who last saved it; its number and country are on workspaces"},
	"workspace_business_people":  {Delete, "B59.30: the company's people with control — each one's name, role and share; deleting the details row deletes these too (ON DELETE CASCADE)"},

	// B48.10: their keys are longer than the rest, so they stand apart rather than realign them.
	"crypto_payment_requests":         {Retain, "B48.10: each request to be paid into an agent's crypto wallet — amount, network, the wallet, memo, expiry, the payer's address when named and the owner's decision on an overpayment; it explains why money arrived; financial-record retention"},
	"crypto_payment_request_payments": {Retain, "B48.10: which chain_movements deposit paid which request, how much and whether it came late; financial-record retention"},

	// B30.9: its key is longer than the rest, so it stands apart rather than realign them.
	"capability_terms_acceptances": {Retain, "B30.9: audit-guarded (0235, append-only): each acceptance of a capability's terms — the version, the person, when, and an HMAC of the address it came from, never the address; evidence of what the customer agreed to"},

	// token_events is audit-guarded TOO, but migration 0055's trigger carries a sanctioned
	// exception: DELETE is permitted while the retention-bypass session flag is set — the flag the
	// retention sweeper already uses. So it is deletable through a path that exists and is already
	// trusted, and it matters most, because under a `full` logging policy this is the table that
	// holds prompt text.
	//
	// ⚠ The flag is NOT named here on purpose. internal/audit's integrity guard asserts it appears
	// in exactly one non-test file — internal/audit/retention.go — because every extra reference is
	// another place that can delete audit rows. That guard caught this comment, which is the guard
	// working; see retention.go for the flag itself and the by-hand procedure for how to set it.
	"token_events": {Delete, "audit-guarded; deletable only with the retention-bypass flag set (see internal/audit/retention.go)"},

	// ─── NOT TENANT-SCOPED: carries workspace_id, holds no customer content ───────────────────
	"mint_idempotency": {NotTenantScoped, "idempotency keys; operational replay-protection, describes nobody"},

	// ─── W6.26: THE THIRTEEN THE OLD POPULATION COULD NOT SEE ────────────────────────────────
	//
	// ⚠ THE RULE THAT DECIDES THESE IS THE MANIFEST'S OWN, NOT A NEW ONE. Retain here is reserved
	// for rows migration 0055's audit_block_mutation makes UNDELETABLE — that is the whole
	// argument for the four Retain entries above. NONE of the thirteen below carries that trigger
	// (measured against pg_trigger on the migrated schema: only lens_token_ledger, lxc_ledger,
	// povi_receipts, request_attribution, token_events and reputation_events do). So the existing
	// rule classifies every one of them Delete, and the precedent is concrete rather than
	// analogical: `lens_shadow_mints`, `traffic_mint_holds` and `pattern_mine_credits` are mint
	// tables already classified Delete above.
	//
	// ⚠ NICOLAI, THE ONE THING TO CONFIRM. Six of these are *_mints — a financial-adjacent record.
	// This applies the manifest's stated rule to them rather than deciding anything new, and
	// DeleteOrder is a BY-HAND procedure, so adding a table tells a person to delete it rather
	// than deleting it. But if a mint record is a financial record that must survive erasure, the
	// fix is a trigger in a migration (which would then make Retain the honest classification
	// here), not a quiet edit to this map. Every Why below says which precedent settled it.
	"annotation_tasks": {Delete, "W6.26; key `source_workspace`. Holds response_a/response_b — model OUTPUT " +
		"text drawn from that workspace's traffic (internal/mining/annotation_mining.go). `annotations` " +
		"ON DELETE CASCADEs off it, so this entry is what reaches BOTH; before it, neither was reachable."},
	"benchmark_eval_items": {Delete, "W6.26; key `author_workspace_id`. Holds input/expected_output for a " +
		"contributed benchmark item and names the contributing workspace (internal/benchprobe/store.go)."},
	"confidential_compute_mints": {Delete, "W6.26; key `contributor_workspace_id`. Not audit-guarded; same " +
		"disposition as `lens_shadow_mints` above."},
	"distill_royalty_basis": {Delete, "W6.26; keys `owner_workspace_id`+`requester_workspace_id`. The royalty " +
		"basis names BOTH tenants of a cross-tenant serve — erasing one leaves the other's row naming them."},
	"distill_royalty_mints": {Delete, "W6.26; keys `contributor_workspace_id`+`requester_workspace_id`. Not " +
		"audit-guarded; same disposition as `lens_shadow_mints`."},
	"distill_serve_attribution": {Delete, "W6.26; keys `owner_workspace_id`+`requester_workspace_id`. A per-pair " +
		"serve counter — it describes who served whom, which is that customer's traffic."},
	"eval_contribution_mints": {Delete, "W6.26; key `contributor_workspace_id`. Not audit-guarded."},
	"eval_correctness_attestations": {Delete, "W6.26; key `attester_workspace_id`. Records which workspace " +
		"attested to which item (internal/benchprobe/store.go)."},
	"node_latency_mints": {Delete, "W6.26; key `contributor_workspace_id`. Not audit-guarded."},
	"pool_royalty_mints": {Delete, "W6.26; keys `contributor_workspace_id`+`requester_workspace_id`, and it also " +
		"carries prompt_sha256/answer_sha256 — a hash of the customer's prompt is still derived from it."},
	"pooled_shadow_observations": {Delete, "W4.9; key `workspace_id`. The cross-tenant pooling SHADOW LOG " +
		"(migration 0125). It stores no prompt TEXT, only SHA-256 fingerprints — but `pool_royalty_mints` " +
		"directly above settles that: a hash of the customer's prompt is still DERIVED FROM IT, and the row " +
		"also records that this workspace made a request at this time. Not audit-guarded (no trigger), " +
		"purely observational, and nothing downstream aggregates it into money — so there is no retention " +
		"claim pulling the other way. Delete."},
	"routing_prediction_mints": {Delete, "W6.26; key `contributor_workspace_id`. Not audit-guarded."},
	"royalty_detector_findings": {Delete, "W6.26; keys `contributor_workspace_id`+`requester_workspace_id` plus " +
		"`identity_key` — an abuse-detection finding ABOUT a named workspace."},
	// ⚠ THE ONE THAT MAKES THE PSEUDONYMISATION ARGUMENT ABOVE ACTUALLY TRUE. The Retain block
	// says unlinkability comes from deleting the MAPPING — "the workspace row, its keys and its
	// sessions" — after which the retained ledger rows reference an id that resolves to nobody.
	// There are TWO mapping tables. workspace_configs is keyed by the same id and holds the same
	// `name`, written from the admin route that calls tenant.Store.UpsertConfig. Deleting
	// `workspaces` while leaving this behind does not achieve what that paragraph claims: the
	// customer's NAME survives, still keyed by the id the retained rows point at.
	"workspace_configs": {Delete, "W6.26; keyed by `id` like `workspaces`. Holds name, spending_cap, " +
		"monthly_budget, allowed_models, retention_days. Sibling of `workspace_api_keys` — tenant.Store " +
		"owns exactly these two and only the other one was classified."},

	// ─── DELETE: everything else. The bulk of what is actually sensitive. ─────────────────────
	"agent_accounts":               {Delete, ""},
	"agent_rules":                  {Delete, ""},
	"agent_rules_versions":         {Delete, "B28.307: every version of an agent's rules and the credential that changed them"},
	"agent_rule_boosts":            {Delete, "B28.308: an agent's limits raised until a time, and the credential that raised them"},
	"agent_rules_proposals":        {Delete, "B52.41: rules filed for an agent that loosen its limits, waiting for the owner's passkey"},
	"agent_fund_requests":          {Delete, "B28.73: a key's request to fund an agent from the workspace, waiting for a person to approve it from its link"},
	"kya_credentials":              {Delete, "B30.5: each Know Your Agent credential issued to the workspace's agents, the key that signed it and whether it is revoked; one deleted before it expires leaves only its id on the revocation list (kya_revocation_tombstones)"},
	"agent_card_keys":              {Delete, "B45.23: the public half of each key the workspace's agents' Agent Cards were signed with, and whether it is revoked; deleting it makes every card signed with it fail to verify"},
	"agent_cards":                  {Delete, "B19.12: an agent's test-mode card — Stripe's card and cardholder ids, last 4, expiry"},
	"agent_approvals":              {Delete, ""},
	"agent_thread_messages":        {Delete, "B68.2: what the owner, a person with a role and the agent wrote to each other in the agent's thread"},
	"agent_thread_reads":           {Delete, "B68.2: when each person last read an agent's thread"},
	"agent_thread_attachments":     {Delete, "B69.5: the photos (without their metadata), PDFs and links an owner sent an agent in its thread, and uploads not yet sent"},
	"agent_thread_asks":            {Delete, "B69.44: each time an agent asked its owner questions in its thread"},
	"agent_thread_questions":       {Delete, "B69.44: the questions an agent asked its owner, their answers and which one the owner chose"},
	"chat_devices":                 {Delete, "B68.21: each person's encrypted-chat devices: their name and the public halves of their MLS keys, never a private key"},
	"chat_key_packages":            {Delete, "B68.21: MLS key packages a chat device uploaded for others to add it to a chat, and who claimed each"},
	"chat_agent_devices":           {Delete, "B68.39: each agent's own encrypted-chat device and its MLS signature private key, sealed"},
	"chat_agent_key_packages":      {Delete, "B68.39: the private halves of the key packages Lens made for an agent's chat device, sealed"},
	"chat_agent_group_states":      {Delete, "B68.76: what an agent keeps of each encrypted chat it is in: its MLS group and the chat's latest lines, sealed, and its cursor"},
	"chat_group_agent_askers":      {Delete, "B68.102: who may ask each of the workspace's agents in each chat it is in, and the admin who set it"},
	"chat_directory_reads":         {Delete, "B68.21: when each person read the chat key directory, for its rate limit; kept an hour"},
	"chat_profiles":                {Delete, "B68.23: each person's chat handle and the name they chose to show"},
	"chat_key_backups":             {Delete, "B68.25: each person's sealed backup of their chat keys and history, which Lens cannot open, and its version"},
	"chat_web_pairings":            {Delete, "B68.55: each pairing a person's web asked for to be linked as a chat device: its public key, the browser, the address it asked from, and whether their phone linked it"},
	"chat_contacts":                {Delete, "B68.23: who asked whom to be a chat contact, and whether it was accepted or declined; keyed by the asker's workspace"},
	"chat_blocks":                  {Delete, "B68.23: whom each person blocked in chat; keyed by the blocker's workspace"},
	"chat_people_finds":            {Delete, "B68.23: when each person looked someone up in chat, for its limit an hour; never what they looked for; kept an hour"},
	"chat_invites":                 {Delete, "B68.35: the chat invite links each person sent, by link or by text: the token's hash, never the token or a number"},
	"agent_services":               {Delete, "B69.1: the services the owner connected each agent to, with the abilities and the limit it was given there"},
	"agent_service_suggestions":    {Delete, "B69.1: the services an agent showed its owner to connect, as cards in its thread"},
	"service_tell_me_when":         {Delete, "B69.1: the services with no door yet the workspace asked to be told about"},
	"service_search_options":       {Delete, "B69.3: what each agent's own searches of a service answered, so it adds an option to a plan by reference"},
	"plans":                        {Delete, "B69.3: the plans the workspace's agents made"},
	"plan_items":                   {Delete, "B69.3: each plan's items, as their service quoted them"},
	"plan_shares":                  {Delete, "B69.4: each plan's live link, its token and what the owner chose its page shows"},
	"plan_group_shares":            {Delete, "B69.10: the encrypted groups each plan is shared into, and who shared it"},
	"agent_connects":               {Delete, "B68.60: each agent connected by scanning its code: who built it, what runs it, what it asked for and its builder's public key"},
	"sign_in_access_tokens":        {Delete, "B68.58: hashes of the access tokens a site was given when a person signed in to it with Talyvor"},
	"sign_in_consents":             {Delete, "B68.58: the sites a person signed in to with Talyvor, and whether they removed them"},
	"sign_in_requests":             {Delete, "B68.58: each Sign in with Talyvor a site asked for: the browser and address it asked from, and who approved it"},
	"sign_in_sites":                {Delete, "B68.58: the sites a business account registered for Sign in with Talyvor: name, logo and addresses"},
	"travellers":                   {Delete, "B69.7: the people the workspace books for, their details sealed"},
	"traveller_sends":              {Delete, "B69.7: which service received which traveller's details, for which plan, and when"},
	"booking_tickets":              {Delete, "B69.8: the ticket files a service issued for a booking, sealed, with the first name each is in"},
	"plan_approvals":               {Delete, "B69.9: what each plan approval names — the plan, its chosen items with their prices, the total and their digest — beside its agent_approvals row"},
	"agent_approvers":              {Delete, "B45.28: which agent approves which agent's requests, up to what, and the owner's signed AP2 open mandate that said so"},
	"agent_lxc_subbudgets":         {Delete, ""},
	"agent_workspace_pauses":       {Delete, ""},
	"market_listings":              {Delete, "B20.1: the listings a workspace published; their versions cascade"},
	"market_uses":                  {Delete, "B20.2: keys `seller_workspace_id`+`buyer_workspace_id`: each use of a listing, what it was billed and when it cleared"},
	"agent_money_requests":         {Delete, "B22.3: keys `from_workspace_id`+`to_workspace_id`: one agent asking another for credits, and the answer; the transfer an accepted one made is in agent_transfers"},
	"company_credit_lines":         {Delete, "B22.4: a company's credit line: its limit and whether the operator paused it"},
	"connector_grants":             {Delete, "B41.178: each assistant the owner connected through the Talyvor connector, the agent it acts as and the key it was given"},
	"credit_line_draws":            {Delete, "B22.4: what the line lent an agent and the invoice it went on; the credits themselves are lxc_ledger rows of type credit_line_draw"},
	"credit_score_reviews":         {Delete, "B30.39: a company's request for a person to review its credit score, the score it saw and the operator's answer"},
	"credit_line_invoices":         {Delete, "B22.4: each month's Stripe invoice of a line's draws, and when it was paid"},
	"agent_cash_outs":              {Delete, "B22.9: an owner's requests to turn an agent's credits into money, and what the partner said; the credits' movements are in agent_postings and lxc_ledger"},
	"uploaded_documents":           {Delete, "B18.13: documents a workspace uploaded for its chats to reference by id; the file itself is in content"},
	"agent_portfolios":             {Delete, "B22.8: an agent's simulated portfolios; their orders cascade with them. Simulated cash only: no credits or money"},
	"agent_pots":                   {Delete, "B22.7: an agent's pots — a goal, a budget or a reserve — and their locks; their money is in agent_postings"},
	"agent_account_balances":       {Delete, "B28.297: each account's running balance, kept from agent_postings by a trigger (0185); the postings are the record"},
	"agent_loans":                  {Delete, "B22.5: keys `lender_workspace_id`+`borrower_workspace_id`: a loan between two companies' agents, its terms and state; its money is in agent_transfers"},
	"agent_escrows":                {Delete, "B22.6: keys `payer_workspace_id`+`payee_workspace_id`: credits one agent paid into escrow for another, and their state; its money is in agent_postings and lxc_ledger"},
	"agent_debit_settlements":      {Delete, "B23.13: how each agent question's pre-serve estimate was settled to its delivered cost and what its limit wrote off; the credits' movements are in agent_postings and lxc_ledger"},
	"market_bills":                 {Delete, "B20.2: the Stripe subscription a buyer's marketplace uses are metered onto"},
	"market_invoices":              {Delete, "B28.140: keys `buyer_workspace_id`: each paid invoice of a buyer's marketplace bill — its billing period, number and Stripe's PDF"},
	"market_sellers":               {Delete, "B20.5: the seller's connected Stripe account and what Stripe last said of it"},
	"market_remix_grants":          {Delete, "B32.25: the remix licences a workspace accepted, one per listing version, each with the share it locked"},
	"rooms":                        {Delete, "B32.28: keys `owner_workspace_id`: the rooms a workspace opened; their terms, members and agents cascade"},
	"room_members":                 {Delete, "B32.28: the rooms a workspace joined, with its role and the terms version it accepted"},
	"room_member_agents":           {Delete, "B32.28: the workspace's agents it brought into a room"},
	"room_invites":                 {Delete, "B32.29: the invites naming the workspace to a private room; a room's own invites cascade with it"},
	"room_messages":                {Delete, "B32.30: keys `author_workspace_id`: the messages a workspace posted in rooms; a room's own messages and events cascade with it"},
	"room_contributions":           {Delete, "B32.31: keys `author_workspace_id`: the contributions a workspace proposed to rooms; a room's own contributions, and its listings', cascade with them"},
	"room_votes":                   {Delete, "B32.31: the workspace's votes on rooms' contributions; a contribution's votes cascade with it"},
	"room_prizes":                  {Delete, "B32.35: keys `poster_workspace_id`: the prizes a workspace posted in its rooms; a room's own prizes cascade with it"},
	"room_reports":                 {Delete, "B32.52: keys `reporter_workspace_id`: the reports a workspace made of rooms and their messages; a room's own reports cascade with it"},
	"room_takeovers":               {Delete, "B41.148: keys `noticed_by_workspace_id`: the notices a workspace gave rooms' owners; a room's own notices cascade with it"},
	"workspace_members":            {Delete, "B52.35: the people its owner let into the workspace by invite, and when; a person's own memberships elsewhere are keyed by their identity and end with their account (B52.37)"},
	"workspace_member_invites":     {Delete, "B52.35: the workspace's invite links, each kept as its token's SHA-256, with its expiry and use count"},
	"room_takeover_votes":          {Delete, "B41.148: the workspace's votes for a room's lead; a notice's votes cascade with it"},
	"room_points":                  {Retain, "B41.143: audit-guarded (0350, append-only): the points each workspace earned for accepted contributions to a room — the record a contributor plan is counted from"},
	"room_agreement_signatures":    {Retain, "B41.150: audit-guarded (0353, append-only): each workspace's e-signature of a room's contributor agreement, with the text version signed — the evidence its IP assignment rests on"},
	"room_objection_panel":         {Delete, "B41.147: the workspace's seats and votes on panels deciding objections to rooms' frozen leaderboards; a panel cascades with its objection"},
	"room_objections":              {Delete, "B41.147: keys `objector_workspace_id` and `holder_workspace_id`: objections to the points a room contribution earned; an upheld one's change stays in room_points"},
	"room_reviews":                 {Delete, "B41.144: keys `reviewer_workspace_id`: the workspace's seats and scores as a reviewer of rooms' contributions; a contribution's reviews cascade with it"},
	"room_tasks":                   {Delete, "B41.152: keys `poster_workspace_id`: the tasks a workspace posted on rooms' boards, and the ones it claimed (`claimant_workspace_id`); a room's own tasks cascade with it"},
	"room_takeover_points":         {Delete, "B41.148: the workspace's points in a room as a notice to its owner found them; a notice's cascade with it"},
	"market_ip_claims":             {Delete, "B32.47: keys `claimant_workspace_id`: the IP claims a workspace filed, with their evidence and decision; claims against its own listings cascade with them"},
	"market_collections":           {Delete, "B32.50: the collections of listings a workspace curated, public or not; their items cascade"},
	"market_use_outcomes":          {Delete, "B41.173: keys `buyer_workspace_id`: how each use a workspace made of a listing went; rows cascade with the listing"},
	"market_reviews":               {Delete, "B32.49: keys `buyer_workspace_id`: the reviews a workspace wrote of listings it paid for; reviews of its own listings cascade with them"},
	"market_chat_shares":           {Delete, "B68.62: each reference the workspace was given to share a listing in a chat, and who in it shared it"},
	"buyer_tax_profiles":           {Delete, "B32.38: the workspace's declared legal name, address, country and tax id as a buyer; the tax lines of its sales keep their own evidence"},
	"seller_tax_profiles":          {Delete, "B32.41: the workspace's tax details as a seller — names, address, TINs, date of birth and payout account, the sealed ones under the envelope key — and its reminders and payout hold"},
	"market_licence_idle_alerts":   {Delete, "B41.176: keys `buyer_workspace_id`: when the workspace was told each renewing licence had gone unused for 30 days"},
	"market_content_filters":       {Delete, "B41.185: the highest age rating and the content labels a workspace is shown of the marketplace"},
	"market_listing_blocks":        {Delete, "B41.185: the listings a workspace blocked; blocks of a deleted listing cascade with it"},
	"market_listing_reports":       {Delete, "B20.4: keys `reporter_workspace_id`: the reports a workspace made of listings; reports of its own listings cascade with them"},
	"workspace_passkeys":           {Delete, "B19.16: the owner's passkeys' public keys"},
	"workspace_device_keys":        {Delete, "B40.4: the owner's phones' device public keys and the attestations they were registered with"},
	"workspace_live_activities":    {Delete, "B41.136: each Live Activity's push token on the owner's iPhones, by the held payment it shows"},
	"key_enrolments":               {Delete, "B55.1: the keys waiting to join the workspace from another device — their public keys, attestations and codes"},
	"workspace_recovery_codes":     {Delete, "B55.48: the hash of the workspace's recovery code, and when each was used"},
	"key_recovery_failures":        {Delete, "B55.48: when a wrong recovery code was tried, and from which IP"},
	"recovery_requests":            {Delete, "B55.48: each recovery started without the code — who started it, when a key can be added, and who cancelled it"},
	"gas_budgets":                  {Delete, ""},
	"gas_budget_top_ups":           {Delete, ""},
	"gas_sponsorships":             {Delete, ""},
	"workspace_lockdowns":          {Delete, "B41.116: whether the workspace is locked down after a lost phone, since when and by whom"},
	"workspace_areas":              {Delete, "B59.1: the areas the operator switched on for the workspace, by whom and when"},
	"agent_smart_accounts":         {Delete, "B48.2: each crypto agent's smart account — its address, the owner's passkey public key, the address of the agent's key at the provider and the recovery address"},
	"agent_spend_permissions":      {Delete, "B48.3: each permission the owner signed for a crypto agent's key — its limits, counterparties and the owner's passkey assertion"},
	"agent_spend_permission_uses":  {Delete, "B48.3: each crypto payment the gate allowed under an agent's permission — token, counterparty and amount"},
	"spend_category_corrections":   {Delete, "B53.3: the owner's corrections — always put this merchant's payments in this category"},
	"money_entry_tags":             {Delete, "B53.3: the owner's own tags on movements of money, to total spend by tag; the entries themselves are kept"},
	"spend_budgets":                {Delete, "B53.4: the owner's weekly and monthly budgets — wallet, category, amount, currency and time zone"},
	"bank_connections":             {Delete, "B53.13: the owner's accounts at other banks Lens may read — bank, account name, consent, balance"},
	"bank_transactions":            {Delete, "B53.13: the transactions read from those accounts — amount, merchant, date"},
	"spend_alerts":                 {Delete, "B53.4: each time spending reached 50, 80 or 100% of a budget, a card's cap or an agent's limit, with the amounts"},
	"balance_thresholds":           {Delete, "B28.334: the owner's low-balance threshold for an agent's balance in a currency"},
	"low_balance_alerts":           {Delete, "B28.334: each hour an agent's balance was below its threshold, with the balance and the threshold"},
	"spend_notice_settings":        {Delete, "B53.7: the owner's quiet hours, time zone and the kinds of notice switched off"},
	"spend_notices":                {Delete, "B53.7: each notice of a payment, budget alert, unusual payment, Coach tip or weekly digest, with its words and whether it was sent"},
	"alert_channels":               {Delete, "B28.338: where the owner sends alerts — push, a webhook's url and signing secret, or a Slack incoming webhook"},
	"alert_deliveries":             {Delete, "B28.338: each alert queued or sent to each channel, with its words and whether it was sent"},
	"wallet_webhooks":              {Delete, "B28.344: the owner's webhook endpoints for wallet events — url, the events taken and the signing secrets"},
	"wallet_webhook_events":        {Delete, "B28.344: each wallet event queued to each endpoint — the transfer, approval or alert, its amounts and whether it was delivered"},
	"wallet_webhook_attempts":      {Delete, "B28.344: each time an event was sent to an endpoint, with what it answered"},
	"scan_watches":                 {Delete, "B52.27: each Scan agent's watch — the series its owner picked and what counts as unusual"},
	"scan_watch_alerts":            {Delete, "B52.27: each alert a Scan agent's watch sent, with its report and what the agent paid for it"},
	"scan_rehearsals":              {Delete, "B52.40: each Scan report a test workspace rehearsed, its review and planted outcome"},
	"spend_plan_income":            {Delete, "B53.15: the owner's expected income — payday, amount, currency and payer — for the month plan"},
	"money_payees":                 {Delete, "B30.16: the people and companies outside Talyvor the workspace saved to pay — names, account details, country — and what their bank said of each name"},
	"workspace_crypto_addresses":   {Delete, "B48.49: the crypto addresses the owner saved and named for agents' sends"},
	"money_bills":                  {Delete, "B41.101: the invoices the workspace received, as read — supplier, amount, due date, invoice number, the bank details printed on them — and the saved payee each was matched to"},
	"workspace_provider_keys":      {Delete, "B27.26: the workspace's own provider keys (BYOK), sealed; deleting the row is the end of Talyvor's custody"},
	"workspace_approval_chat":      {Delete, "B56.16: the workspace's Slack, Teams or Discord (B68.65) incoming webhook approvals and receipts are posted to, sealed; deleting the row disconnects it"},
	"approval_chat_receipts":       {Delete, "B68.65: which of the workspace's payments had a receipt posted to its webhook, a day of them, so none is posted twice"},
	"approval_chat_captures":       {Delete, "B68.77: a test workspace's approvals and receipts as its webhook would have been sent them, the latest 100"},
	"workspace_sso_connections":    {Delete, "B56.18: the workspace's identity provider — issuer, client id and its client secret, sealed"},
	"workspace_sso_domains":        {Delete, "B56.18: the email domains its single sign-on covers, and whether each is proven"},
	"webauthn_challenges":          {Delete, ""},
	"workspace_push_subscriptions": {Delete, "B19.16: the owner's devices' push endpoints and keys"},
	"workspace_briefing_pushes":    {Delete, "B41.205: the days a workspace's morning briefing was pushed"},
	"annotator_stakes":             {Delete, ""},
	"api_keys":                     {Delete, ""},
	"batch_jobs":                   {Delete, ""},
	"billing_customers":            {Delete, ""},
	"budgets":                      {Delete, ""},
	"cache_nodes":                  {Delete, ""},
	"chat_shares":                  {Delete, "B28.452: a chat a workspace member shared as a link — its title and each turn's text; turning the link off deletes it too"},
	"compression_measurements":     {Delete, "per-request prompt lengths for one workspace; a byte count is not content, but it is still that customer's traffic"},
	"embedding_nodes":              {Delete, ""},
	"eval_datasets":                {Delete, ""},
	"eval_runs":                    {Delete, ""},
	"eval_schedules":               {Delete, ""},
	"eval_test_cases":              {Delete, ""},
	"experiments":                  {Delete, ""},
	"guardrail_events":             {Delete, ""},
	"guardrail_policies":           {Delete, ""},
	"inference_nodes":              {Delete, ""},
	"k4_mechanical_verdicts":       {Delete, ""},
	"k4_output_verdicts":           {Delete, ""},
	"keel_findings":                {Delete, ""},
	"lens_shadow_mints":            {Delete, ""},
	"lens_token_balances":          {Delete, ""},
	"lxc_balances":                 {Delete, ""},
	"lxc_purchases":                {Delete, ""},
	// W4.6.1 step 1. Classified DELETE for the same reason `lxc_purchases` is: the
	// authoritative record of what was charged lives in STRIPE, which has its own
	// retention and its own erasure obligations. These two tables are Lens's local
	// projection of that — a workspace's subscription state and the events that moved
	// it — so deleting them on erasure removes the customer's data here without
	// destroying the financial record anyone would actually audit.
	// W4.6.1 step 2 — the Model 2 allowance. Same reasoning as the two rows below:
	// Stripe holds the authoritative billing record, this is Lens's local grant-and-
	// consumption projection of it, so erasure removes the customer's data here without
	// destroying anything an audit would reach for.
	"subscription_allowance":    {Delete, ""},
	"subscription_plan_changes": {Delete, "B18.14: each mid-period plan change and the allowance it moved"},
	// B13.2 — which renewal invoice a workspace's earnings were credited against. Lens's projection of a
	// line on a Stripe invoice (the authoritative record); the LENS it consumed is in lens_token_ledger.
	"subscription_bill_credits":     {Delete, ""},
	"subscription_events":           {Delete, ""},
	"subscriptions":                 {Delete, ""},
	"workspace_contracts":           {Delete, "B32.10: an Enterprise contract's plan and fees; the contract itself and its invoices are the operator's"},
	"workspace_rate_limits":         {Delete, "B39.9: the request limits an operator gave the workspace"},
	"lxc_reservations":              {Delete, ""},
	"output_attributions":           {Delete, ""},
	"pattern_mine_credits":          {Delete, ""},
	"number_move_holds":             {Delete, "B61.30: until when the account cannot move money after its person's number was moved"},
	"account_screenings_pending":    {Delete, "B30.149: an account holder's name still to be screened against the sanctions lists, kept until it is; the cases it opens are compliance_cases'"},
	"account_holder_screenings":     {Delete, "B30.154: each name an account holder was screened by, and its country, screened again whenever the sanctions lists change"},
	"workspace_roles":               {Delete, "B28.342: keys `workspace_id`: the roles its owner gave people in the workspace, by email"},
	"person_accounts":               {Delete, "B61.7: which person (a hash of their identity) opened this workspace after their first account"},
	"person_lookups":                {Delete, "B61.32: when the account looked a person up, for its limit an hour"},
	"person_crypto_wallets":         {Delete, "B48.32: the agent wallet a person receives crypto into on each network; it goes with the person (ON DELETE CASCADE)"},
	"gift_drops":                    {Retain, "B68.42: keys `sender_workspace_id`: each gift a workspace's person dropped in a group chat — the total, shares and expiry it signed for and the account it pays from; it explains the claims' money_entries; financial-record retention"},
	"gift_claims":                   {Retain, "B68.42: keys `claimer_workspace_id`: each share of a gift drop a person claimed and the money entry that paid it; it explains money_entries; financial-record retention"},
	"pot_shares":                    {Retain, "B68.41: keys `payer_workspace_id`: each add a workspace made to a Room's pot and each return paid back to it — the payer's account, shown name and amount; it explains money_entries; financial-record retention"},
	"plan_pots":                     {Retain, "B69.11: each plan's pot — its group, currency, total, split, due date, the plan's account its shares moved to and what rounding left the owner; it explains the shares' money_entries; financial-record retention"},
	"plan_pot_shares":               {Retain, "B69.11: keys `workspace_id` (the plan's) and `payer_workspace_id`: each person's share of a plan's pot and the money entries that held, moved and gave it back; it explains money_entries; financial-record retention"},
	"service_refunds":               {Retain, "B69.12: each refund a service made for a booking — the service's id for it, the amount, the account it came back to, the pot it went back through and what rounding left the owner; it explains money_entries; financial-record retention"},
	"service_refund_returns":        {Retain, "B69.12: keys `workspace_id` (the plan's) and `payer_workspace_id`: what of a refund went back to each person who paid, and its money entry; it explains money_entries; financial-record retention"},
	"person_payments":               {Retain, "B61.32: audit-guarded (2611160232b, append-only): each payment to a person on Talyvor — both accounts, both sides' shown names, the amount and the note; it explains money_entries; financial-record retention"},
	"people_found":                  {Delete, "B61.32: the person's Talyvor name, email and switches for being found; it goes with the person (ON DELETE CASCADE)"},
	"povi_challenges":               {Delete, ""},
	"povi_stakes":                   {Delete, ""},
	"prompt_embeddings":             {Delete, "the cached ANSWERS — the most sensitive thing held"},
	"prompts":                       {Delete, ""},
	"provenance_bonds":              {Delete, ""},
	"quality_scores":                {Delete, ""},
	"routing_brain_autonomous":      {Delete, ""},
	"routing_brain_recommendations": {Delete, ""},
	"routing_decisions":             {Delete, ""},
	"routing_patterns":              {Delete, ""},
	"routing_predictions":           {Delete, ""},
	"served_request_measurements":   {Delete, ""},
	"session_keys":                  {Delete, ""},
	"sessions":                      {Delete, ""},
	"stake_positions":               {Delete, ""},
	"traffic_mint_holds":            {Delete, ""},
	"work_tier_observations":        {Delete, ""},
	"workspace_api_keys":            {Delete, ""},
	"workspace_card_fingerprints":   {Delete, ""},
	// W1.9.1. Each row names a workspace and two of its keys. The keys themselves are Delete, so
	// retaining pointers to deleted keys would preserve no audit anybody could read while still
	// naming the customer.
	"workspace_key_rotations": {Delete, ""},
	"tare_training_switches":  {Delete, "B27.36: who switched the workspace's Tare training opt-in, and when"},
	"tare_training_traces":    {Delete, "B27.36: the workspace's prose collected for training Tare's compressor"},
	"workspace_owner_links":   {Delete, ""},
	"workspace_pattern_optin": {Delete, ""},
	"workspaces":              {Delete, "the mapping itself — deleting this is what makes the retained ledger rows unlinkable"},
}

// DeleteOrder returns the tables to delete, parents only, in an order safe to run top to bottom.
// Ordering is deliberate rather than alphabetical: balances and reservations reference the same
// workspace as the rows that produced them, and the workspace row goes LAST so an interrupted run
// leaves the mapping in place and the procedure can be restarted.
func DeleteOrder() []string {
	out := make([]string, 0, len(Manifest))
	for t, e := range Manifest {
		if e.Disposition == Delete && t != "workspaces" {
			out = append(out, t)
		}
	}
	sortStrings(out)
	return append(out, "workspaces")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

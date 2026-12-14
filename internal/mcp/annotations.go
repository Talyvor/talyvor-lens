package mcp

// toolAnnotation is what a client shows and asks before calling a tool (B40.1): its title, and whether it only
// reads (readOnlyHint) or moves money or sends something to someone (destructiveHint).
type toolAnnotation struct {
	title string
	kind  int
}

const (
	reads  = iota // readOnlyHint: changes nothing
	writes        // changes something of the caller's own; moves no money, sends nothing
	moves         // destructiveHint: moves money, or sends something to someone
)

// toolAnnotations names every tool /mcp offers; TestMCP_EveryToolIsAnnotated fails for one missing here.
var toolAnnotations = map[string]toolAnnotation{
	"get_spend_summary":         {"Spend summary", reads},
	"get_cache_stats":           {"Cache statistics", reads},
	"get_model_recommendations": {"Caching recommendations", reads},
	"check_circuit_breakers":    {"Circuit breakers", reads},
	"get_session_summary":       {"Session summary", reads},
	"route_model":               {"Choose a model", reads},
	"get_mandates":              {"Permission mandates", reads},
	"search_workspace":          {"Search the workspace", reads},

	"prepare_payment":              {"Prepare a payment for approval", moves},
	"prepare_batch":                {"Prepare payments for approval", moves},
	"prepare_bills_payment":        {"Prepare paying the bills due for approval", moves},
	"list_bills_due":               {"Bills due", reads},
	"get_daily_briefing":           {"Daily briefing", reads},
	"prepare_transfer_to_contact":  {"Prepare a transfer to a saved contact for approval", moves},
	"request_marketplace_purchase": {"Prepare a marketplace purchase for approval", moves},
	"cancel_request":               {"Cancel a payment request", moves},
	"get_request_status":           {"Payment request status", reads},
	"prepare_recurring_payments":   {"Prepare recurring payments for approval", moves},

	"owner_agents":        {"Your agents", reads},
	"owner_agent":         {"An agent's page", reads},
	"owner_create_agent":  {"Create an agent", writes},
	"owner_fund_agent":    {"Ask to fund an agent", moves},
	"owner_fund_request":  {"A request to fund an agent", reads},
	"owner_propose_rules": {"Set an agent's spending rules", writes},

	"agent_balance":          {"Your balance and rules", reads},
	"agent_request_approval": {"Ask a person to approve a payment", moves},
	"agent_request_limit":    {"Ask a person for a higher daily limit", moves},
	"agent_pay":              {"Pay an agent", moves},
	"agent_receipt":          {"Receipt", reads},

	"read_owner_messages":     {"Your owner's messages", reads},
	"get_message_attachment":  {"What your owner attached", reads}, // B69.5
	"message_owner":           {"Write to your owner", moves},
	"ask_owner":               {"Ask your owner", moves}, // B69.44
	"service_suggest_connect": {"Show a service to connect", moves},
	"service_search":          {"Search a service", reads},
	"plan_create":             {"Make a plan", moves},
	"plan_add_option":         {"Add an option to a plan", moves},
	"plan_get":                {"Your plans", reads},
	"service_book":            {"Book a plan's item", moves},          // B69.6
	"travellers_list":         {"Travellers on file", reads},          // B69.7
	"plan_request_approval":   {"Ask to approve a whole plan", moves}, // B69.9
	"plan_share_to_group":     {"Share a plan into a chat", moves},    // B69.10

	"wallet_send":            {"Send credits or USDC", moves},
	"wallet_request":         {"Request credits or USDC", moves},
	"wallet_requests":        {"Credit requests", reads},
	"wallet_answer_request":  {"Answer a credit request", moves},
	"wallet_refund":          {"Refund a transfer", moves},
	"wallet_credit_line":     {"Credit line", reads},
	"wallet_offer_loan":      {"Offer a loan", moves},
	"wallet_loans":           {"Loans", reads},
	"wallet_answer_loan":     {"Answer a loan offer", moves},
	"wallet_escrow_pay":      {"Pay into escrow", moves},
	"wallet_escrows":         {"Escrows", reads},
	"wallet_escrow_confirm":  {"Confirm an escrow delivery", moves},
	"wallet_escrow_dispute":  {"Dispute an escrow", moves},
	"wallet_pots":            {"Pots", reads},
	"wallet_pot_create":      {"Make a pot", writes},
	"wallet_pot_move":        {"Move credits into or out of a pot", moves},
	"wallet_quotes":          {"Simulated market quotes", reads},
	"wallet_portfolio_open":  {"Open a simulated portfolio", writes},
	"wallet_portfolios":      {"Simulated portfolios", reads},
	"wallet_order":           {"Place a simulated order", moves},
	"wallet_order_cancel":    {"Cancel a simulated order", writes},
	"wallet_accounts":        {"Currency accounts", reads},
	"wallet_account_open":    {"Open a currency account", writes},
	"wallet_account_details": {"Account details", reads},
	"wallet_pay_external":    {"Pay a saved payee", moves},
	"wallet_fx_quote":        {"Price a conversion", writes},
	"wallet_convert":         {"Convert currencies", moves},
	"wallet_invoice_create":  {"Issue an invoice", moves},
	"wallet_invoices":        {"Invoices", reads},
	"wallet_invoice_pay":     {"Pay an invoice", moves},
	"wallet_credential":      {"Know Your Agent credential", reads},
	"wallet_list":            {"Your wallets", reads},
	"wallet_balance":         {"Your wallets' balances", reads},
	"wallet_receive_details": {"Where your wallets are paid into", reads},
	"wallet_history":         {"Your wallets' history", reads},
	"wallet_topup_link":      {"Ask your owner for a top-up", writes},

	"market_search":   {"Search the marketplace", reads},
	"market_ask":      {"Ask the marketplace", reads},
	"market_listing":  {"Marketplace listing", reads},
	"market_license":  {"Buy, rent or subscribe to a listing", moves},
	"market_use":      {"Use a listing", moves},
	"market_licences": {"Your licences", reads},
	"market_cancel":   {"Stop a licence renewing", moves},
	"market_share":    {"Share a listing in a chat", writes},

	"instant_transfer_quote": {"Price an Instant transfer", writes},
	"instant_transfer_send":  {"Prepare an Instant transfer for approval", moves},

	"room_list":     {"Rooms", reads},
	"room_join":     {"Join a room", writes},
	"room_messages": {"Room messages", reads},
	"room_post":     {"Post to a room", moves},
	"room_propose":  {"Propose a contribution", moves},
	"room_fork":     {"Fork a contribution", moves},
	"room_vote":     {"Vote on a contribution", writes},
	"room_run":      {"Run in a room", moves},
}

// annotate gives each tool its title and annotations.
func annotate(tools []map[string]any) []map[string]any {
	for _, t := range tools {
		a := toolAnnotations[t["name"].(string)]
		t["title"] = a.title
		t["annotations"] = map[string]any{"title": a.title, "readOnlyHint": a.kind == reads, "destructiveHint": a.kind == moves,
			"openWorldHint": false}
	}
	return tools
}

package api

// openapi_wallets.go — the Agent Wallets half of the served OpenAPI document (B28.12): an agent, its
// balance and key, its rules, the approvals they file, its statement, its transfers and its card.
// The handlers are cmd/lens/agent_accounts_handler.go, agent_transfers_handler.go and
// agent_cards_handler.go; each path below is one they register.

// walletTag groups every wallet operation, and is listed first so a generated client and a rendered
// reference open on it.
const walletTag = "Agent Wallets"

// boostableAgentRules are the limits a boost may raise (B28.308): economy.BoostableRules().
var boostableAgentRules = []string{"approval_above_ulxc", "daily_limit_ulxc", "hourly_limit_ulxc", "max_per_request_ulxc",
	"monthly_limit_ulxc", "requests_per_minute", "weekly_limit_ulxc"}

func openAPIWalletTags() []map[string]any {
	return []map[string]any{{
		"name": walletTag,
		"description": "Every AI agent gets a wallet — a balance, spending rules, approvals, a card and a live statement. " +
			"The agent calls its models through Lens with a key of its own, and Lens judges each request and payment " +
			"against its wallet before the provider or the payee sees it. Amounts are in µLXC: " +
			"1 LXC = 1,000,000 µLXC = $0.10, so $1 is 10000000.",
	}}
}

// B57.10: an agent's face, which Lens picks from its id unless its owner picks one.
var (
	agentColour = map[string]any{"type": "string", "enum": []string{"cobalt", "orchid", "sky", "mint", "lemon", "rose", "lime"}}
	agentFace   = map[string]any{"type": "string", "enum": []string{"circle", "squircle", "hexagon", "flower"}}
	// B61.35: what it does, and the picture it wears, which sets its colour; B61.101 adds the twenty B61.36 drew.
	agentRole     = map[string]any{"type": "string", "enum": []string{"research", "sales", "bookkeeping", "ads", "travel", "support", "other"}, "description": "what it does; other names it in role_word"}
	agentRoleWord = map[string]any{"type": "string", "maxLength": 40, "description": "what it does in its owner's own word, with role other"}
	agentPicture  = map[string]any{"type": "string", "description": "an id from Lens's gallery: cobalt, orchid, sky, mint, lemon, rose, lime, shopper, grocer, bills, saver, coder, designer, writer, social, recruiter, legal, analyst, events, chef, coach, home, driver, tutor, musician, photographer or gardener. It sets the colour"}
)

func openAPIWalletSchemas() map[string]any {
	str := map[string]any{"type": "string"}
	ulxc := map[string]any{"type": "integer", "format": "int64", "description": "µLXC (1 LXC = 1,000,000 µLXC = $0.10)"}
	at := map[string]any{"type": "string", "format": "date-time"}
	strs := map[string]any{"type": "array", "items": str}
	return map[string]any{
		"Agent": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":            str,
				"name":          str,
				"balance_ulxc":  ulxc,
				"spent_ulxc":    ulxc,
				"pots_ulxc":     ulxc,
				"keys":          map[string]any{"type": "array", "items": str, "description": "ids of the agent's own proxy keys"},
				"created_at":    at,
				"paused_at":     map[string]any{"type": "string", "format": "date-time", "nullable": true},
				"paused_reason": str,
				"owner_user_id": map[string]any{"type": "string", "description": "the person answerable for what it spends"},
				"verified":      map[string]any{"type": "boolean"},
				"handle":        map[string]any{"type": "string", "description": "its @handle, once its owner picks one"},
				"description":   map[string]any{"type": "string", "description": "what the agent is for, in its owner's words"},
				"archived_at":   map[string]any{"type": "string", "format": "date-time", "nullable": true, "description": "set once the agent is archived: swept to zero, its keys revoked"},
				"ends_at":       map[string]any{"type": "string", "format": "date-time", "nullable": true, "description": "its end date, if its owner gave it one: from then on it is refused every movement of its own"},
				"ended_at":      map[string]any{"type": "string", "format": "date-time", "nullable": true, "description": "set once its end date passed and it was ended: paused, its whole balance back to the workspace in one withdraw"},
				"end_left":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "what could not move back at its end date, for its owner to move: a currency account (account_id, currency, funding, amount_minor) or its crypto_wallet (network), each with why"},
				"colour":        agentColour,
				"face":          agentFace,
				"role":          map[string]any{"type": "string", "description": "what it does: research, sales, bookkeeping, ads, travel, support or other; empty for an agent made before kinds"},
				"role_word":     agentRoleWord,
				"picture":       agentPicture,
			},
		},
		"AgentBook": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace_balance_ulxc": ulxc,
				"allocated_ulxc":         ulxc,
				"unallocated_ulxc":       ulxc,
				"spent_ulxc":             ulxc,
				"agents":                 map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/Agent"}},
				"all_paused_at":          map[string]any{"type": "string", "format": "date-time", "nullable": true},
				"all_paused_reason":      str,
			},
		},
		"AgentRules": map[string]any{
			"type":                 "object",
			"description":          "Zero or empty means no limit. A field this schema does not name is refused (400), so a misspelt rule is never silently no rule.",
			"additionalProperties": false,
			"properties": map[string]any{
				"max_per_request_ulxc": ulxc,
				"hourly_limit_ulxc":    map[string]any{"type": "integer", "format": "int64", "description": "the clock hour, in timezone; absent keeps the stored cap"},
				"daily_limit_ulxc":     ulxc,
				"weekly_limit_ulxc":    map[string]any{"type": "integer", "format": "int64", "description": "the week from Monday, in timezone; absent keeps the stored cap"},
				"monthly_limit_ulxc":   ulxc,
				"model_daily_limits_ulxc": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "format": "int64"},
					"description": "a model, named as the agent asks for it, to what the agent may spend on it in a day, in timezone; absent keeps the stored caps"},
				"payee_daily_limits_ulxc": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "format": "int64"},
					"description": "µLXC it may pay one payee in a day, by the payee's id as the payee lists name it (a company's counts its agents and listings); a payment past it is refused and posts nothing. Absent keeps the stored caps; saved, it replaces them whole"},
				"payee_monthly_limits_ulxc": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "format": "int64"},
					"description": "payee_daily_limits_ulxc over the month, in timezone. Absent keeps the stored caps; saved, it replaces them whole"},
				"payee_daily_limits_minor": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "format": "int64"},
					"description": "minor units of the rules' currency it may pay one payee in a day, by the payee's id; a payment in that currency is judged on its own amount, one in another at the conversion provider's rate, rounded up. payee_daily_limits_ulxc is what each is worth in LXC. Absent keeps the stored caps; saved, it replaces them whole"},
				"payee_monthly_limits_minor": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "format": "int64"},
					"description": "payee_daily_limits_minor over the month, in timezone. Absent keeps the stored caps; saved, it replaces them whole"},
				"payee_allowances": map[string]any{"type": "object", "additionalProperties": map[string]any{"$ref": "#/components/schemas/PayeeAllowance"},
					"description": "the owner's \"always allow\": by payee id, what the agent may pay that payee in a day or a month without approval; past it, a payment above approval_above_ulxc waits for approval again. Absent keeps the stored allowances; saved, it replaces them whole"},
				"requests_per_minute":         map[string]any{"type": "integer", "description": "the requests to models it may make in any sixty seconds; one more is refused 429 and holds nothing. Absent keeps the stored cap"},
				"approval_above_ulxc":         map[string]any{"type": "integer", "format": "int64", "description": "a request that could cost more waits for a person's approval"},
				"allowed_models":              strs,
				"allowed_providers":           strs,
				"allowed_listings":            map[string]any{"type": "array", "items": str, "description": "marketplace listings it may use; empty allows any"},
				"allowed_currencies":          map[string]any{"type": "array", "items": str, "description": "the currencies it may convert between, the one sold and the one bought, of GBP, EUR, USD and USDC; empty allows any. Absent keeps the stored list"},
				"fx_daily_limit_minor":        map[string]any{"type": "integer", "format": "int64", "description": "the most it may convert in a day, in timezone, in minor units of the rules' currency: what it sells in that currency on its own amount, in another at the conversion provider's rate, rounded up; 0 is no limit. Absent keeps the stored maximum"},
				"fx_daily_limit_ulxc":         map[string]any{"type": "integer", "format": "int64", "description": "the most it may convert in a day, in timezone, valued as its payments are; 0 is no limit. Absent keeps the stored maximum"},
				"allowed_payees":              map[string]any{"type": "array", "items": str, "description": "the ids of the agents, listings, companies (a company names its agents and listings) and card merchants it may pay; once it names any, a payment to another is refused. Absent keeps the stored list"},
				"blocked_payees":              map[string]any{"type": "array", "items": str, "description": "the ids of the payees it may not pay; a payment to one is refused and posts nothing. Absent keeps the stored list"},
				"allowed_merchant_categories": map[string]any{"type": "array", "items": str, "example": []string{"software", "hosting", "freight"}, "description": "Merchants and categories: the merchant categories it may pay in by card, each one of software, hosting, freight, advertising, travel, telecoms and gambling, or a four-digit merchant category code; once it names any, a card payment in another, or where the merchant reports none, is refused and posts nothing. Absent keeps the stored list"},
				"blocked_merchant_categories": map[string]any{"type": "array", "items": str, "description": "the merchant categories it may never pay in by card, named as allowed_merchant_categories names them; a card payment in one, or where the merchant reports none, is refused and posts nothing. Absent keeps the stored list"},
				"active_from":                 map[string]any{"type": "string", "example": "09:00", "description": "HH:MM in timezone; with active_until, the hours it may spend"},
				"active_until":                map[string]any{"type": "string", "example": "18:00", "description": "exclusive; earlier than active_from crosses midnight"},
				"quiet_from":                  map[string]any{"type": "string", "example": "22:00", "description": "HH:MM in timezone; with quiet_until, the quiet hours: every payment the agent starts in them waits for a person's approval, whatever its amount. Both empty is none; absent keeps the stored quiet hours"},
				"quiet_until":                 map[string]any{"type": "string", "example": "07:00", "description": "exclusive; earlier than quiet_from crosses midnight"},
				"payee_countries":             map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "enum": []string{"allow", "ask", "block"}}, "example": map[string]string{"GB": "allow", "EU": "allow", "*": "ask"}, "description": "what becomes of a payment to a saved payee outside Talyvor by the payee's country: block refuses it and posts nothing, ask holds it for a person's approval whatever its amount. Keys are ISO 3166 codes, EU for every member state and * for every other country; a country's own key wins over EU, which wins over *, and a country no key names is allowed. Absent keeps the stored map; {} clears it"},
				"payee_currencies":            map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "enum": []string{"allow", "ask", "block"}}, "example": map[string]string{"USD": "block"}, "description": "the same by the currency the payee's account is in: GBP, EUR, USD, USDC or *. With payee_countries, the stricter wins"},
				"timezone":                    map[string]any{"type": "string", "example": "Europe/Berlin", "description": "IANA name; UTC when empty"},
				"pause_on_unusual_spend":      map[string]any{"type": "boolean"},
			},
		},
		"PayeeAllowance": map[string]any{"type": "object", "required": []string{"per"}, "properties": map[string]any{
			"amount_minor": map[string]any{"type": "integer", "format": "int64", "minimum": 1, "description": "minor units of the rules' currency"},
			"amount_ulxc":  map[string]any{"type": "integer", "format": "int64", "minimum": 1, "description": "what amount_minor is worth in LXC; sent alone, it is moved to dollars at the peg, and refused on rules in another currency"},
			"per":          map[string]any{"type": "string", "enum": []string{"day", "month"}},
		}},
		"RuleTemplate": map[string]any{
			"type":        "object",
			"description": "Rules an agent can start from. They name every rule, so applying them replaces the agent's rules whole.",
			"properties": map[string]any{
				"id":      map[string]any{"type": "string", "example": "support-bot"},
				"name":    str,
				"summary": map[string]any{"type": "string", "description": "the agent it suits and what its rules do"},
				"rules":   map[string]any{"$ref": "#/components/schemas/AgentRules"},
			},
		},
		"AgentApprover": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                str,
				"agent_id":          str,
				"approver_agent_id": str,
				"limit_ulxc":        ulxc,
				"mandate":           map[string]any{"type": "string", "description": "the owner's AP2 v0.2 open Payment Mandate, an SD-JWT"},
				"signed_by":         str,
				"created_at":        map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"CryptoRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": str, "agent_id": str, "token": str, "network": str, "chain_id": map[string]any{"type": "integer", "format": "int64"},
				"asset": str, "pay_to": str, "amount_minor": map[string]any{"type": "integer", "format": "int64"}, "memo": str,
				"expires_at": map[string]any{"type": "string", "format": "date-time"}, "payer_address": str,
				"status":          map[string]any{"type": "string", "enum": []string{"open", "partial", "paid", "overpaid", "expired"}},
				"received_minor":  map[string]any{"type": "integer", "format": "int64"},
				"remaining_minor": map[string]any{"type": "integer", "format": "int64"},
				"overpaid_minor":  map[string]any{"type": "integer", "format": "int64"},
				"late_minor":      map[string]any{"type": "integer", "format": "int64", "description": "paid after the expiry: shown, not counted"},
				"overpayment":     map[string]any{"type": "string", "enum": []string{"refund", "keep"}},
				"payments":        map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"created_at":      map[string]any{"type": "string", "format": "date-time"},
				"link":            str,
				"uri":             map[string]any{"type": "string", "description": "EIP-681: what the QR code encodes"},
				"x402":            map[string]any{"type": "object", "description": "while something is due: an x402 v1 payment requirement for what is left"},
			},
		},
		"AgentApproval": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                   str,
				"agent_id":             str,
				"amount_ulxc":          ulxc,
				"model":                str,
				"reason":               str,
				"deny_reason":          map[string]any{"type": "string", "description": "what the owner wrote when declining it, up to 200 characters (B55.18); absent when none"},
				"approved_by_agent_id": map[string]any{"type": "string", "description": "the approver agent that approved it within its own limits (B45.28); absent when the owner did"},
				"decided_by":           map[string]any{"type": "string", "description": "who approved or declined it (B28.317): jwt:user:<id>, with :role:<role> for a member deciding by their role, <method>:key:<id> for a key, agent:<id> for an approver agent; absent until decided"},
				"decision_note":        map[string]any{"type": "string", "description": "the note the person deciding wrote for the record, up to 200 characters (B28.317); never told to the agent: blank, with decided_by, for any caller but the owner, an admin or an approval role; absent when none"},
				"payee": map[string]any{
					"type":     "object",
					"nullable": true,
					"properties": map[string]any{
						"kind": map[string]any{"type": "string", "enum": []string{"agent", "listing", "company", "merchant"}},
						"id":   str,
						"name": str,
					},
				},
				"memo":       str,
				"status":     map[string]any{"type": "string", "enum": []string{"pending", "approved", "denied", "used", "expired"}},
				"created_at": at,
				"decided_at": map[string]any{"type": "string", "format": "date-time", "nullable": true},
				"expires_at": map[string]any{"type": "string", "format": "date-time", "description": "When it stops being usable: 24 hours after it was filed while pending, 24 hours after the tap once approved."},
				"paid_from": map[string]any{
					"type":        "object",
					"nullable":    true,
					"description": "What pays it (B57.11); null on an approval filed before this was kept.",
					"properties": map[string]any{
						"kind":         map[string]any{"type": "string", "enum": []string{"lxc", "account", "marketplace_bill", "card"}},
						"account_id":   map[string]any{"type": "string", "description": "the agent (lxc), the money account, the workspace (marketplace_bill) or the card"},
						"name":         map[string]any{"type": "string", "description": "in words, e.g. Research’s US dollar account"},
						"currency":     map[string]any{"type": "string", "description": "LXC, USD, EUR, GBP or USDC"},
						"amount_minor": map[string]any{"type": "integer", "format": "int64", "description": "the amount in that currency's minor units (µLXC for LXC)"},
						"balance_minor": map[string]any{"type": "integer", "format": "int64", "nullable": true,
							"description": "its balance now, in the same units; null for a bill or a card"},
					},
				},
				"asks_above_ulxc":         map[string]any{"type": "integer", "format": "int64", "nullable": true, "description": "the approval amount it was above, when it was filed"},
				"budget_left_after_ulxc":  map[string]any{"type": "integer", "format": "int64", "nullable": true, "description": "the monthly limit less the month's spend and this amount, when it was filed; null with no monthly limit"},
				"rules_currency":          map[string]any{"type": "string", "description": "the currency the agent's rules were held in when it was filed: GBP, EUR, USD or USDC; empty on one filed before it was kept"},
				"asks_above_minor":        map[string]any{"type": "integer", "format": "int64", "nullable": true, "description": "the amount its rules ask above, in rules_currency's minor units, when it was filed"},
				"budget_left_after_minor": map[string]any{"type": "integer", "format": "int64", "nullable": true, "description": "the monthly limit less the month's spend and this amount, in rules_currency's minor units, when it was filed; null with no monthly limit"},
				"stopped": map[string]any{"type": "object", "nullable": true,
					"description": "the newest payment it stopped because it was not the one approved (B62.9); null when none did, or once the payment approved was sent",
					"properties": map[string]any{
						"changed": map[string]any{"type": "string", "enum": []string{"payee", "amount", "currency", "agent"}, "description": "the first that differed, in that order"},
						"at":      at,
					}},
			},
		},
		"AgentSummary": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"as_of":         map[string]any{"type": "string", "format": "date-time", "description": "the one moment every figure is read at"},
				"agent":         map[string]any{"$ref": "#/components/schemas/Agent"},
				"made_at":       at,
				"owner_user_id": map[string]any{"type": "string", "description": "who made it, which the apps name from the session"},
				"all_paused_at": map[string]any{"type": "string", "format": "date-time", "description": "set while every agent of the workspace is paused"},
				"safe_to_spend": map[string]any{"type": "array", "description": "LXC (µLXC) first, then GBP, EUR, USD (minor units)", "items": map[string]any{"type": "object", "properties": map[string]any{
					"currency": str, "balance": map[string]any{"type": "integer", "format": "int64"}, "scheduled": map[string]any{"type": "integer", "format": "int64"},
					"bills_due": map[string]any{"type": "integer", "format": "int64"}, "pending_approvals": map[string]any{"type": "integer", "format": "int64"},
					"safe_to_spend": map[string]any{"type": "integer", "format": "int64"},
				}}},
				"month": map[string]any{"type": "object", "properties": map[string]any{
					"start": at, "end": at, "spent_ulxc": ulxc, "forecast_ulxc": ulxc,
					"runs_out_at":         map[string]any{"type": "string", "format": "date-time", "nullable": true},
					"runs_out_on":         map[string]any{"type": "string", "format": "date", "nullable": true},
					"monthly_limit_ulxc":  map[string]any{"type": "integer", "format": "int64", "description": "µLXC; 0 is no limit"},
					"currency":            map[string]any{"type": "string", "description": "the currency its rules are held in"},
					"monthly_limit_minor": map[string]any{"type": "integer", "format": "int64", "description": "in currency's minor units; 0 is no limit"},
				}},
				"approvals":           map[string]any{"type": "array", "description": "its requests waiting for approval, newest first", "items": map[string]any{"$ref": "#/components/schemas/AgentApproval"}},
				"statement":           map[string]any{"type": "array", "description": "its statement's three newest lines this month, by model and day", "items": map[string]any{"$ref": "#/components/schemas/AgentStatementLine"}},
				"statement_time_zone": map[string]any{"type": "string", "description": "the zone its days are counted in: its rules', else UTC"},
				"rules":               map[string]any{"type": "object", "nullable": true, "description": "the version in force; null when its rules were never set", "properties": map[string]any{"version": map[string]any{"type": "integer", "minimum": 1}, "saved_at": at}},
				"card": map[string]any{"type": "object", "properties": map[string]any{
					"status":   map[string]any{"type": "string", "enum": []string{"none", "active", "frozen"}},
					"currency": str,
					"last4":    str,
					"last_declined": map[string]any{"type": "object", "nullable": true, "properties": map[string]any{
						"merchant_name": str, "amount_minor": map[string]any{"type": "integer", "format": "int64"}, "currency": str,
						"words":  map[string]any{"type": "string", "description": "why, in words: \"Declined: not one of its payees\""},
						"reason": map[string]any{"type": "string", "description": "the reason as it was recorded"},
						"at":     at,
					}},
				}},
				"currency_accounts": map[string]any{"type": "array", "description": "its currency accounts, each with balance_minor", "items": map[string]any{"type": "object"}},
			},
		},
		"AgentRulesVersion": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"version":    map[string]any{"type": "integer", "minimum": 1},
				"rules":      map[string]any{"$ref": "#/components/schemas/AgentRules"},
				"changed_by": map[string]any{"type": "string", "description": "the credential that changed them: operator, or its method, user and key (jwt:user:…); empty when unknown"},
				"change":     map[string]any{"type": "string", "description": "set, template <id>, rollback to <n>, or before history for rules set before versions were kept"},
				"created_at": at,
			},
		},
		"AgentRuleBoost": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"rule":        map[string]any{"type": "string", "enum": boostableAgentRules, "description": "the limit raised, as AgentRules names it"},
				"raised_from": map[string]any{"type": "integer", "format": "int64", "minimum": 1, "description": "the limit as the rules set it when the boost was set; once the rules change it, the boost no longer applies"},
				"value":       map[string]any{"type": "integer", "format": "int64", "minimum": 1, "description": "what it is raised to: µLXC, or requests a minute for requests_per_minute"},
				"until":       map[string]any{"type": "string", "format": "date-time", "description": "from this time on the boost is not read and the limit is the rules' again"},
				"created_by":  map[string]any{"type": "string", "description": "the credential that set it; empty when unknown"},
				"created_at":  at,
			},
		},
		"AgentStatementLine": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"entry_id":           str,
				"kind":               map[string]any{"type": "string", "enum": []string{"fund", "withdraw", "spend", "hold", "settle", "release", "pay", "platform_fee"}},
				"amount_ulxc":        ulxc,
				"counterparty":       map[string]any{"type": "string", "description": "workspace | spend | agent:<id>"},
				"ref":                map[string]any{"type": "string", "description": "a payment's memo, or the request it paid for"},
				"balance_after_ulxc": ulxc,
				"at":                 at,
				"label":              map[string]any{"type": "string", "description": "on a platform_fee line, the fee and its rate: \"Platform fee 3%\""},
				"model":              map[string]any{"type": "string", "description": "on a call's lines (spend, hold, settle, release, platform_fee): the model it asked"},
				"source":             map[string]any{"type": "string", "enum": []string{"Model provider", "Cache", "Shared pool", "Node"}, "description": "on a call's lines: where its answer came from; absent until Lens has recorded it"},
			},
		},
		"AgentPayment": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"entry_id":          str,
				"from_agent_id":     str,
				"to_agent_id":       str,
				"amount_ulxc":       ulxc,
				"from_balance_ulxc": ulxc,
				"to_balance_ulxc":   ulxc,
				"memo":              str,
				"to_workspace_id":   str,
				"via":               map[string]any{"type": "string", "description": "marketplace: on the company's monthly marketplace bill"},
			},
		},
		"AgentMoneyPayment": map[string]any{
			"type":        "object",
			"description": "A payment from an agent's currency account to another agent's account in the same currency (B61.18): one money entry of two postings.",
			"properties": map[string]any{
				"id": map[string]any{"type": "string", "description": "the money entry"}, "workspace_id": str, "from_agent_id": str, "from_account_id": str,
				"to_workspace_id": str, "to_agent_id": str, "to_agent_name": str, "to_account_id": str,
				"amount_minor": map[string]any{"type": "integer", "format": "int64", "description": "in the currency's minor units"},
				"currency":     map[string]any{"type": "string", "enum": []string{"GBP", "EUR", "USD", "USDC"}}, "funding": str, "memo": str,
				"idempotency_key": str, "created_at": map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"PendingApproval": map[string]any{
			"type":        "object",
			"description": "A request above the agent's approval amount, held for the workspace's owner (B58.2): nothing was paid. Retry it once the owner approves approval_id.",
			"required":    []string{"status", "approval_id", "amount_ulxc", "message"},
			"properties": map[string]any{
				"status":      map[string]any{"type": "string", "enum": []string{"pending_approval"}},
				"approval_id": str,
				"amount_ulxc": ulxc,
				"message":     str,
			},
		},
		"AgentTransfer": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                str,
				"entry_id":          str,
				"from_workspace_id": str,
				"from_agent_id":     str,
				"to_workspace_id":   str,
				"to_agent_id":       str,
				"amount_ulxc":       ulxc,
				"memo":              str,
				"class":             str,
				"request_id":        str,
				"schedule_id":       str,
				"refund_of":         str,
				"created_at":        at,
			},
		},
	}
}

func openAPIWalletPaths() map[string]any {
	ref := func(schema string) map[string]any {
		return map[string]any{"$ref": "#/components/schemas/" + schema}
	}
	ok := func(desc string, schema map[string]any) map[string]any {
		return map[string]any{
			"description": desc,
			"content":     map[string]any{"application/json": map[string]any{"schema": schema}},
		}
	}
	body := func(schema map[string]any) map[string]any {
		return map[string]any{
			"required": true,
			"content":  map[string]any{"application/json": map[string]any{"schema": schema}},
		}
	}
	optional := func(schema map[string]any) map[string]any {
		b := body(schema)
		b["required"] = false
		return b
	}
	obj := func(required []string, props map[string]any) map[string]any {
		o := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			o["required"] = required
		}
		return o
	}
	listOf := func(field, schema string) map[string]any {
		return obj(nil, map[string]any{field: map[string]any{"type": "array", "items": ref(schema)}})
	}
	param := func(name, in string) map[string]any {
		return map[string]any{"name": name, "in": in, "required": in == "path", "schema": map[string]any{"type": "string"}}
	}
	ws, agent, approval := param("wsID", "path"), param("agentID", "path"), param("approvalID", "path")
	str := map[string]any{"type": "string"}
	ulxc := map[string]any{"type": "integer", "format": "int64", "minimum": 1}
	integer := map[string]any{"type": "integer", "format": "int64"}
	balance := ok("the agent's balance after the move", obj(nil, map[string]any{"agent_id": str, "balance_ulxc": ulxc}))
	idempotency := map[string]any{"name": "Idempotency-Key", "in": "header", "required": false,
		"description": "sent again with the same key, the move lands once (at most 128 characters)",
		"schema":      map[string]any{"type": "string", "maxLength": 128}}
	fundKey := map[string]any{"name": "Idempotency-Key", "in": "header", "required": true,
		"description": "names the request: the same key is one request and, once approved, one posting (at most 128 characters)",
		"schema":      map[string]any{"type": "string", "maxLength": 128}}
	fundRequest := obj(nil, map[string]any{"id": str, "agent_id": str, "amount_ulxc": ulxc, "idempotency_key": str,
		"status": map[string]any{"type": "string", "enum": []string{"pending", "approved", "declined"}}, "requested_by": str,
		"created_at": map[string]any{"type": "string", "format": "date-time"}, "decided_at": map[string]any{"type": "string", "format": "date-time"},
		"decided_by": str, "approval_url": str, "balance_ulxc": map[string]any{"type": "integer", "format": "int64", "nullable": true}})
	// op builds one wallet operation; every one carries the wallet tag.
	op := func(summary, description string, params []map[string]any, responses map[string]any) map[string]any {
		o := map[string]any{"tags": []string{walletTag}, "summary": summary, "parameters": params, "responses": responses}
		if description != "" {
			o["description"] = description
		}
		return o
	}
	withBody := func(o, b map[string]any) map[string]any {
		o["requestBody"] = b
		return o
	}
	periodParams := []map[string]any{
		ws,
		{"name": "from", "in": "query", "required": false, "description": "RFC 3339 time or YYYY-MM-DD (midnight UTC); defaults to the start of this month", "schema": str},
		{"name": "to", "in": "query", "required": false, "description": "exclusive; RFC 3339 time or YYYY-MM-DD; defaults to now", "schema": str},
		{"name": "format", "in": "query", "required": false, "description": "json (the default), csv, pdf, xlsx (an Excel workbook): the statement as a document to download, its opening and closing balances the JSON's, or journal: a CSV of double-entry journal lines (journal_no, date, account, description, debit_lxc, credit_lxc, cost_centre, ref) for Xero or QuickBooks, one journal per entry, each balanced, its cost centre the entry's agent, the statement's accounts' debits their in_ulxc and credits their out_ulxc. The CSV, the PDF, the Excel workbook and the journal are one row per posting, never grouped, filtered or paged", "schema": map[string]any{"type": "string", "enum": []string{"json", "csv", "pdf", "xlsx", "journal"}}},
		{"name": "group", "in": "query", "required": false, "description": "day: each model's questions on a day one line (model, requests, total), its platform fee the line under it; days in the agent's rules' time_zone, else UTC (the workspace's: UTC). The CSV is never grouped", "schema": map[string]any{"type": "string", "enum": []string{"day"}}},
		{"name": "cursor", "in": "query", "required": false, "description": "the next_cursor of the page before, with that page's to and the same kind and q; pages are newest first", "schema": str},
		{"name": "kind", "in": "query", "required": false, "description": "only lines of these kinds, comma-separated (fund, withdraw, spend, hold, settle, release, pay, card, platform_fee, ...); the totals stay the whole period's. The CSV is never filtered", "schema": str},
		{"name": "q", "in": "query", "required": false, "description": "only lines whose kind, account, counterparty, ref, memo, label, model or entry holds this text, in any case; at most 200 characters", "schema": map[string]any{"type": "string", "maxLength": 200}},
	}

	return map[string]any{
		"/v1/workspaces/{wsID}/agents": map[string]any{
			"get": op("List the workspace's agents and their wallets",
				"Each agent's balance and spend, reconciled with the workspace's own balance.",
				[]map[string]any{ws},
				map[string]any{"200": ok("the agents and the workspace's totals", ref("AgentBook"))}),
			"post": withBody(op("Create an agent",
				"Owner or admin. The signed-in person owns the agent; an admin credential names the owner in owner_user_id. With template, the agent starts with exactly that rule template's rules, and the answer carries template and rules too. Without colour or face, Lens picks them from the agent's id, the next free pair when another live agent of the workspace wears that one. A picture sets the colour; role is what it does, and role other names it in role_word.",
				[]map[string]any{ws},
				map[string]any{"201": ok("the new agent, balance zero", ref("Agent")), "400": map[string]any{"description": "no name, no owner, no such template, or a colour, face, picture or role not on its list"}}),
				body(obj([]string{"name"}, map[string]any{"name": str, "owner_user_id": str, "colour": agentColour, "face": agentFace,
					"picture": agentPicture, "role": agentRole, "role_word": agentRoleWord,
					"template": map[string]any{"type": "string", "example": "support-bot", "description": "the id of a rule template to start from"}}))),
		},
		"/v1/workspaces/{wsID}/agents/rule-templates": map[string]any{
			"get": op("List the rule templates an agent can start from",
				"Support bot, Researcher and Coder: each names every rule, so applying one replaces an agent's rules whole.",
				[]map[string]any{ws},
				map[string]any{"200": ok("the templates", listOf("templates", "RuleTemplate"))}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/template": map[string]any{
			"post": withBody(op("Apply a rule template to the agent",
				"Owner or admin. Replaces every one of the agent's rules with the template's: the agent then holds exactly the template, nothing kept from before.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the rules as stored", ref("AgentRules")), "400": map[string]any{"description": "no such template"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj([]string{"template"}, map[string]any{"template": map[string]any{"type": "string", "example": "researcher"}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/simulate": map[string]any{
			"post": withBody(op("Ask whether the agent's rules would let a request through",
				"Moves nothing: the rules judge the request exactly as a real one, against what the agent has really spent, and everything the judgement would write is rolled back — no posting, no approval filed. With payee it is a payment to that payee; without, a question to model through provider. at (RFC 3339) asks about another time, for the active hours and the periods; now when absent. always_allow, with payee, judges the payment as though that allowance for its payee were saved: the preview of approving with always allow.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the rules' answer", obj([]string{"verdict", "reason", "amount_ulxc", "at", "balance_ulxc"}, map[string]any{
					"verdict":      map[string]any{"type": "string", "enum": []string{"allowed", "refused", "approval_required"}},
					"reason":       map[string]any{"type": "string", "description": "why it is refused or needs approval; empty when allowed"},
					"amount_ulxc":  map[string]any{"type": "integer", "format": "int64"},
					"at":           map[string]any{"type": "string", "format": "date-time"},
					"balance_ulxc": map[string]any{"type": "integer", "format": "int64", "description": "what the agent holds now, which the rules do not judge"},
				})), "400": map[string]any{"description": "an unknown field, a negative amount or a payee of no known kind"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj([]string{"amount_ulxc"}, map[string]any{
					"amount_ulxc": map[string]any{"type": "integer", "format": "int64", "minimum": 0},
					"model":       str, "provider": str,
					"payee": obj([]string{"kind", "id"}, map[string]any{
						"kind": map[string]any{"type": "string", "enum": []string{"agent", "listing", "company", "merchant"}}, "id": str}),
					"at":           map[string]any{"type": "string", "format": "date-time"},
					"always_allow": ref("PayeeAllowance"),
				}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}": map[string]any{
			"patch": withBody(op("Rename, describe or change the face of the agent",
				"Owner or admin. Any of the fields; a name cannot be blank, a description is at most 500 characters, and a colour, face, picture or role is one on its list. A picture sets the colour, and a colour without one takes its colour's picture; role_word comes only with role other. ends_at gives the agent an end date in the future, and null clears it: at it the agent is paused and its whole balance goes back to the workspace in one withdraw, and each of its currency accounts to the company's; what cannot move is listed as end_left. A first or earlier date applies at once; a later one or null, once the workspace has a passkey or device key, takes an assertion over the end-date challenge.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the agent", ref("Agent")), "400": map[string]any{"description": "a blank name, a description too long, a colour, face, picture or role not on its list, an end date not in the future, or an unknown field"}, "403": map[string]any{"description": "a later end date or none with no assertion, or one Lens could not verify: the date is kept"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj(nil, map[string]any{"name": str, "description": str, "colour": agentColour, "face": agentFace,
					"picture": agentPicture, "role": agentRole, "role_word": agentRoleWord,
					"ends_at": map[string]any{"type": "string", "format": "date-time", "nullable": true}, "assertion": map[string]any{"type": "object"}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/end-date/challenge": map[string]any{
			"post": withBody(op("Get the challenge a later end date for the agent, or none, is signed over",
				"Owner or admin. Names exactly the ends_at it gives; single use, for five minutes.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the challenge and the passkeys that may sign it"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj(nil, map[string]any{"ends_at": map[string]any{"type": "string", "format": "date-time", "nullable": true}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/archive": map[string]any{
			"post": op("Archive the agent",
				"Owner or admin. In one step: the agent's whole balance goes back to the workspace as one withdraw, its proxy keys are revoked, its top-up and schedules stop. It stays listed, with archived_at, and its statement is kept; it can no longer be funded or move money of its own.",
				[]map[string]any{ws, agent},
				map[string]any{
					"200": ok("what archiving did", obj(nil, map[string]any{"agent_id": str, "swept_ulxc": map[string]any{"type": "integer", "format": "int64"},
						"revoked_keys": map[string]any{"type": "array", "items": str}, "archived_at": map[string]any{"type": "string", "format": "date-time"}})),
					"404": map[string]any{"description": "no such agent"},
					"409": map[string]any{"description": "already archived, or LXC is still kept in its pots"},
				}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/keys": map[string]any{
			"post": withBody(op("Issue the agent a proxy key of its own",
				"Owner or admin. The agent calls its models through /v1/proxy/… with this key, and every request on it is judged against the agent's wallet. The raw key is shown once.",
				[]map[string]any{ws, agent},
				map[string]any{
					"201": ok("the key, shown once", obj(nil, map[string]any{"agent_id": str, "key": str, "id": str, "prefix": str, "warning": str})),
					"404": map[string]any{"description": "no such agent in this workspace"},
				}),
				optional(obj(nil, map[string]any{"name": map[string]any{"type": "string", "description": "defaults to the agent's id"}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/fund": map[string]any{
			"post": withBody(op("Fund the agent from the workspace's credit",
				"Owner or admin.",
				[]map[string]any{ws, agent, idempotency},
				map[string]any{"200": balance, "404": map[string]any{"description": "no such agent"}, "409": map[string]any{"description": "the workspace cannot cover it, or the agent has no owner"}}),
				body(obj([]string{"amount_ulxc"}, map[string]any{"amount_ulxc": ulxc}))),
		},
		// B28.73: the owner's SDK and MCP tools ask to fund an agent; a person funds it from the approval link.
		"/v1/workspaces/{wsID}/agents/{agentID}/fund-requests": map[string]any{
			"post": withBody(op("Ask to fund the agent, for a person to approve",
				"Owner, admin or Finance, a workspace key included. Nothing moves: the answer is the request with its approval_url, where a person signed in to the workspace approves it. Once approved the agent is funded once, its posting's ref this Idempotency-Key. The same key and amount again answer the same request (200); the same key for another agent or amount is 409.",
				[]map[string]any{ws, agent, fundKey},
				map[string]any{"201": ok("the request, pending", fundRequest), "200": ok("the request filed earlier under this key", fundRequest),
					"400": map[string]any{"description": "no Idempotency-Key, or not a positive amount"}, "404": map[string]any{"description": "no such agent"},
					"409": map[string]any{"description": "the key was used for another request, or the agent is archived"}}),
				body(obj([]string{"amount_ulxc"}, map[string]any{"amount_ulxc": ulxc}))),
		},
		"/v1/workspaces/{wsID}/agents/fund-requests/{requestID}": map[string]any{
			"get": op("Read a request to fund an agent", "Owner, admin or Finance.", []map[string]any{ws, param("requestID", "path")},
				map[string]any{"200": ok("the request", fundRequest), "404": map[string]any{"description": "no such request"}}),
		},
		"/v1/workspaces/{wsID}/agents/fund-requests/{requestID}/approve": map[string]any{
			"post": op("Approve a request to fund an agent",
				"A person signed in to the workspace — the owner, an admin or Finance — never a key. The agent is funded once under the request's key: approving again moves nothing more.",
				[]map[string]any{ws, param("requestID", "path")},
				map[string]any{"200": ok("the request, approved, with the agent's balance", fundRequest), "403": map[string]any{"description": "not a person signed in"},
					"404": map[string]any{"description": "no such request"}, "409": map[string]any{"description": "it was declined, the workspace cannot cover it, or the agent has no owner"}}),
		},
		"/v1/workspaces/{wsID}/agents/fund-requests/{requestID}/decline": map[string]any{
			"post": op("Decline a request to fund an agent", "A person signed in to the workspace — the owner, an admin or Finance — never a key. Nothing moves.",
				[]map[string]any{ws, param("requestID", "path")},
				map[string]any{"200": ok("the request, declined", fundRequest), "403": map[string]any{"description": "not a person signed in"},
					"404": map[string]any{"description": "no such request"}, "409": map[string]any{"description": "it was already decided"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/withdraw": map[string]any{
			"post": withBody(op("Move credit from the agent back to the workspace",
				"Owner or admin.",
				[]map[string]any{ws, agent, idempotency},
				map[string]any{"200": balance, "404": map[string]any{"description": "no such agent"}, "409": map[string]any{"description": "the agent's balance cannot cover it"}}),
				body(obj([]string{"amount_ulxc"}, map[string]any{"amount_ulxc": ulxc}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules": map[string]any{
			"get": op("Read the agent's spending rules", "",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the rules", ref("AgentRules")), "404": map[string]any{"description": "no such agent"}}),
			"put": withBody(op("Replace the agent's spending rules",
				"Owner or admin. Lens judges every model call, payment and card purchase of the agent against these before it happens: a request a rule refuses is answered 403 naming the rule and never reaches the provider.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the rules as stored", ref("AgentRules")), "400": map[string]any{"description": "an unknown field or an invalid rule"}, "404": map[string]any{"description": "no such agent"}}),
				body(ref("AgentRules"))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/summary": map[string]any{
			"get": op("Read one agent's page in one read",
				"Owner or admin. Every figure is read in one transaction at one moment, as_of: the agent's balance less what waits for approval is its safe-to-spend figure. Another workspace's agent is 404.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the agent's page", ref("AgentSummary")), "403": map[string]any{"description": "not the workspace's owner or an admin"},
					"404": map[string]any{"description": "no such agent"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/history": map[string]any{
			"get": op("List the versions of the agent's rules",
				"Newest first: the first is the rules in force. Every change that alters the rules — a save, a template, a rollback — is a version, with who made it.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the versions", listOf("versions", "AgentRulesVersion")), "404": map[string]any{"description": "no such agent"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/rollback": map[string]any{
			"post": withBody(op("Roll the agent's rules back to an earlier version",
				"Owner or admin. The rules become exactly what they were at version — a rule added since keeps its value — and the rollback is itself a new version, recording who made it.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the rules now in force", ref("AgentRules")), "400": map[string]any{"description": "no version given"}, "404": map[string]any{"description": "no such agent, or no such version"}}),
				body(obj([]string{"version"}, map[string]any{"version": map[string]any{"type": "integer", "minimum": 1}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/boosts": map[string]any{
			"get": op("List the agent's temporary limit boosts in force",
				"The limits raised for now, the soonest to end first. A boost that has ended is not listed: the limit is the rules' again.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the boosts in force", listOf("boosts", "AgentRuleBoost")), "404": map[string]any{"description": "no such agent"}}),
			"post": withBody(op("Raise one of the agent's limits until a time",
				"Owner or admin. Until the time, the limit is the boost's value; from then on the rules judge it as the rules set it, with nothing to undo. The limit must be set and the value above it, and the boost applies only while the rules leave the limit as it was. A boost replaces the one the limit had.",
				[]map[string]any{ws, agent},
				map[string]any{"201": ok("the boost", ref("AgentRuleBoost")), "400": map[string]any{"description": "an unknown limit, a limit not set, a value not above it, or a time not in the future"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj([]string{"rule", "value", "until"}, map[string]any{
					"rule":  map[string]any{"type": "string", "enum": boostableAgentRules},
					"value": map[string]any{"type": "integer", "format": "int64", "minimum": 1},
					"until": map[string]any{"type": "string", "format": "date-time"},
				}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/rules/boosts/{rule}": map[string]any{
			"delete": op("End a limit boost before its time",
				"Owner or admin. The limit is the rules' again at once.",
				[]map[string]any{ws, agent, param("rule", "path")},
				map[string]any{"204": map[string]any{"description": "ended"}, "404": map[string]any{"description": "no such agent, or no boost in force on that limit"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/crypto-requests": map[string]any{
			"post": withBody(op("Ask to be paid into the agent's crypto wallet",
				"The agent's own key, the owner or an admin, with an Idempotency-Key (the same key and arguments answer the same request). USDC on a network the chain indexer reads. The answer is a link to share, an EIP-681 uri for a wallet or a QR code, and an x402 payment requirement. Deposits into the wallet are matched to it once confirmed, never one from the workspace's own wallets. Without payer_address, only a deposit of exactly the amount, before expires_at, pays it. With payer_address, that address's payments count: paid, partial (remaining_minor is what is left), overpaid (the owner decides refund or keep) or expired (a payment after expires_at is late and does not count); when it is another Talyvor agent's wallet, the request lands in its owner's approvals with the trust Talyvor has in the requester — one waiting at a time from each agent — and the answer is the same as for any other address. A workspace names at most payer_requests_per_day payers a day.",
				[]map[string]any{ws, agent, idempotency},
				map[string]any{"201": ok("the request", ref("CryptoRequest")), "400": map[string]any{"description": "an unknown network or token, an amount not above 0, a memo over 140 characters, an expiry not in the future, or no Idempotency-Key"},
					"403": map[string]any{"description": "not the agent's own key, the owner or an admin"}, "404": map[string]any{"description": "no such agent, or it has no smart account"},
					"409": map[string]any{"description": "the Idempotency-Key was used for another request"}, "429": map[string]any{"description": "the workspace named as many payers as it may today"}, "503": map[string]any{"description": "the chain indexer is not switched on, or the network's node could not be read"}}),
				body(obj([]string{"network", "amount_minor", "expires_at"}, map[string]any{"token": map[string]any{"type": "string", "enum": []string{"USDC"}},
					"network": str, "amount_minor": map[string]any{"type": "integer", "format": "int64", "minimum": 1, "description": "micro-USDC"},
					"memo": map[string]any{"type": "string", "maxLength": 140}, "expires_at": map[string]any{"type": "string", "format": "date-time"},
					"payer_address": str}))),
			"get": op("List the agent's requests to be paid",
				"Newest first, each with where it stands and the deposits matched to it.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the requests", listOf("requests", "CryptoRequest"))}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/crypto-requests/{requestID}": map[string]any{
			"get": op("Read one request to be paid", "", []map[string]any{ws, agent, param("requestID", "path")},
				map[string]any{"200": ok("the request", ref("CryptoRequest")), "404": map[string]any{"description": "no such request"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/crypto-requests/{requestID}/overpayment": map[string]any{
			"post": withBody(op("Decide what happens to an overpayment",
				"Owner or admin, on an overpaid request: refund what was paid over, or keep it.",
				[]map[string]any{ws, agent, param("requestID", "path")},
				map[string]any{"200": ok("the request", ref("CryptoRequest")), "400": map[string]any{"description": "not overpaid, or a decision other than refund or keep"},
					"404": map[string]any{"description": "no such request"}}),
				body(obj([]string{"decision"}, map[string]any{"decision": map[string]any{"type": "string", "enum": []string{"refund", "keep"}}}))),
		},
		"/v1/crypto-requests/{requestID}": map[string]any{
			"get": op("Read a request to be paid, as its shared link shows it",
				"Public: whoever holds the link sees what to pay, where and whether it is still due — never whose workspace or agent it is, nor who was asked.",
				[]map[string]any{param("requestID", "path")},
				map[string]any{"200": ok("the request", ref("CryptoRequest")), "404": map[string]any{"description": "no such request"}}),
		},
		"/v1/workspaces/{wsID}/agents/approvals": map[string]any{
			"get": op("List the requests the agents' rules sent to a person",
				"Newest first. A payment's approval names its payee and memo.",
				[]map[string]any{ws},
				map[string]any{"200": ok("the approvals", listOf("approvals", "AgentApproval"))}),
		},
		"/v1/workspaces/{wsID}/agents/approvals/{approvalID}/approve": map[string]any{
			"post": withBody(op("Approve a request, once — or approve it and always allow its payee",
				`Owner or admin. The agent's retry of the same request then goes through. note, optional and up to 200 characters, is kept on the approval as decision_note with who approved it as decided_by (B28.317). Once the workspace has a passkey, the body carries {"assertion": {credential_id, client_data_json, authenticator_data, signature}} over the approval's challenge; approving with always_allow, over the challenge asked for with that same always_allow, which the signature covers. With always_allow, a payment's approval also saves that allowance for its payee on the agent's rules (payee_allowances), and the answer adds the rules as saved.`,
				[]map[string]any{ws, approval},
				map[string]any{"200": ok("the approval, approved", ref("AgentApproval")), "400": map[string]any{"description": "always_allow without an amount above 0 and per day or month"},
					"403": map[string]any{"description": "a passkey assertion is required, or it is invalid"}, "404": map[string]any{"description": "no such approval"},
					"409": map[string]any{"description": "approved once, but always_allow was not saved: the approval names no payee"}}),
				body(obj(nil, map[string]any{"assertion": map[string]any{"type": "object"}, "always_allow": ref("PayeeAllowance"), "note": map[string]any{"type": "string", "maxLength": 200}}))),
		},
		"/v1/workspaces/{wsID}/agents/approvals/{approvalID}/deny": map[string]any{
			"post": withBody(op("Deny a request",
				"Owner or admin; signed with a passkey the same way as approve. reason, optional and up to 200 characters, is kept on the approval as deny_reason and told to the agent; note, optional and up to 200 characters, is kept as decision_note for the record only, with who declined it as decided_by (B28.317). Until the approval life (24 hours) after the decline, the agent's identical request is refused naming the decline and its reason, without filing a new approval or telling the owner again; a different request asks at once.",
				[]map[string]any{ws, approval},
				map[string]any{"200": ok("the approval, denied", ref("AgentApproval")), "400": map[string]any{"description": "a reason over 200 characters"},
					"403": map[string]any{"description": "a passkey assertion is required, or it is invalid"}, "404": map[string]any{"description": "no such approval"}}),
				body(obj(nil, map[string]any{"assertion": map[string]any{"type": "object"}, "reason": map[string]any{"type": "string", "maxLength": 200},
					"note": map[string]any{"type": "string", "maxLength": 200}}))),
		},
		"/v1/workspaces/{wsID}/agents/approvals/{approvalID}/evidence": map[string]any{
			"get": op("Read what proves an approval",
				"The owner's signed approval as an AP2 v0.2 closed Payment Mandate (an SD-JWT, owner_mandate), or an approver agent's approval as Talyvor-signed evidence naming both agents (agent_evidence, a JWS) with the open mandate it ran under (approver_mandate). Both verify with the key at jwks_url; docs/ap2-mandates.md is the format.",
				[]map[string]any{ws, approval},
				map[string]any{"200": ok("the evidence", obj(nil, map[string]any{"approval_id": str, "owner_mandate": str, "approved_by_agent_id": str,
					"agent_evidence": str, "approver_mandate": str, "jwks_url": str})), "404": map[string]any{"description": "no such approval"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/approver/challenge": map[string]any{
			"post": withBody(op("Get the challenge to sign to let an agent approve this agent's requests",
				"Owner or admin. Also the limit the approver would approve up to: its own, the lower of its max_per_request_ulxc and approval_above_ulxc. An approver with neither may approve nothing.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the challenge", obj(nil, map[string]any{"challenge": str, "limit_ulxc": ulxc, "user_verification": str})),
					"400": map[string]any{"description": "the agent itself, an archived agent, or one with no limit of its own"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj([]string{"approver_agent_id"}, map[string]any{"approver_agent_id": str}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/approver": map[string]any{
			"get": op("Read the agent that approves this agent's requests",
				"The approver in force, its limit and the owner's AP2 v0.2 open Payment Mandate that set it.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the approver", ref("AgentApprover")), "404": map[string]any{"description": "no approver: its requests go to the owner"}}),
			"put": withBody(op("Let an agent approve this agent's requests, within its own limits",
				`Owner or admin, signed on the Talyvor app: {"approver_agent_id", "assertion"} over the challenge (a passkey or a device key). Kept as an AP2 v0.2 open Payment Mandate bound to the approver's Agent Card key; it replaces the approver in force. A request above the approver's limits still goes to the owner.`,
				[]map[string]any{ws, agent},
				map[string]any{"201": ok("the approver", ref("AgentApprover")), "400": map[string]any{"description": "the agent itself, an archived agent, or one with no limit of its own"},
					"403": map[string]any{"description": "no signature, or one that does not verify"}, "404": map[string]any{"description": "no such agent"}}),
				body(obj([]string{"approver_agent_id", "assertion"}, map[string]any{"approver_agent_id": str, "assertion": map[string]any{"type": "object"}}))),
			"delete": op("Take the approver away",
				"Owner or admin, at once and unsigned. From then on the agent's requests go to the owner.",
				[]map[string]any{ws, agent},
				map[string]any{"204": map[string]any{"description": "removed"}, "404": map[string]any{"description": "no approver"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/approvals/{approvalID}/approve": map[string]any{
			"post": op("Approve another agent's request, as its approver",
				"By the approver agent's own key only. Approved when the amount is within the lower of the approver's limit when the owner signed and its limit now, and within its daily limit over what it approved today; above them it is 409 and the request waits for the owner.",
				[]map[string]any{ws, agent, approval},
				map[string]any{"200": ok("the approval, approved", ref("AgentApproval")), "403": map[string]any{"description": "not the approver's own key, not the approver in force, or the approver is paused"},
					"404": map[string]any{"description": "no such pending approval"}, "409": map[string]any{"description": "above the approver's own limits: it waits for the owner"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/statement": map[string]any{
			"get": op("Read the agent's statement",
				"With none of from, to, format, group, cursor, kind or q: the agent's account, newest first (limit, default and at most 1000). With any of them: the statement for the period [from, to), as JSON, CSV, PDF or a journal for an accounting package; kind and q keep only the lines that match, then limit pages them newest first, each page with the whole period's totals and a next_cursor.",
				append([]map[string]any{agent, {"name": "limit", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}}}, periodParams...),
				map[string]any{
					"200": ok("the agent's lines", obj(nil, map[string]any{"agent_id": str, "lines": map[string]any{"type": "array", "items": ref("AgentStatementLine")}})),
					"404": map[string]any{"description": "no such agent"},
				}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/analytics": map[string]any{
			"get": op("Read the agent's spend by day, model and destination",
				"For the period [from, to) of its statement: every posting that took money out of the agent's account is in one bucket, so the buckets' out_ulxc sum to the statement's. returned_ulxc is a hold's unused part coming back, on the day it came back; spent_ulxc is out less returned. Days are in the agent's rules' time_zone, else UTC. destination is the account the money went to, as the statement's counterparty names it.",
				[]map[string]any{ws, agent, periodParams[1], periodParams[2]},
				map[string]any{
					"200": ok("the agent's spend in buckets", obj(nil, map[string]any{
						"agent_id": str, "time_zone": str, "out_ulxc": integer, "returned_ulxc": integer, "spent_ulxc": integer,
						"buckets": map[string]any{"type": "array", "items": obj(nil, map[string]any{
							"day": str, "model": str, "destination": str, "out_ulxc": integer, "returned_ulxc": integer, "spent_ulxc": integer, "postings": integer})},
					})),
					"400": map[string]any{"description": "from or to is not a time, or from is not before to"},
					"404": map[string]any{"description": "no such agent"},
				}),
		},
		"/v1/workspaces/{wsID}/agents/statement": map[string]any{
			"get": op("Read the statement of every agent wallet in the workspace",
				"For the period [from, to), as JSON, CSV, PDF or a journal for an accounting package — the statement an auditor can open. kind and q keep only the lines that match, and limit pages them newest first, each page with the whole period's totals and a next_cursor.",
				append([]map[string]any{{"name": "limit", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}}}, periodParams...),
				map[string]any{"200": map[string]any{"description": "the period statement"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/pause": map[string]any{
			"post": withBody(op("Pause the agent",
				"Owner or admin. Every movement of the agent is refused until it is resumed, effective on its next request, buffered or streamed.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "paused"}}),
				optional(obj(nil, map[string]any{"reason": str}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/resume": map[string]any{
			"post": withBody(op("Resume a paused agent",
				"Owner or admin. Once the workspace has a passkey or device key, it takes an assertion over the resume challenge.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "resumed"}, "403": map[string]any{"description": "no assertion, or one Lens could not verify: the agent stays paused"}}),
				optional(obj(nil, map[string]any{"assertion": map[string]any{"type": "object"}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/resume/challenge": map[string]any{
			"post": op("Get the challenge resuming the agent is signed over",
				"Owner or admin. Single use, for five minutes.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the challenge and the passkeys that may sign it"}, "404": map[string]any{"description": "no such agent"}}),
		},
		"/v1/workspaces/{wsID}/agents/resume-all": map[string]any{
			"post": withBody(op("Resume every agent in the workspace",
				"Owner or admin. Lifts pause-all; an agent paused on its own stays paused. Once the workspace has a passkey or device key, it takes an assertion over the resume-all challenge.",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "resumed"}, "403": map[string]any{"description": "no assertion, or one Lens could not verify: every agent stays paused"}}),
				optional(obj(nil, map[string]any{"assertion": map[string]any{"type": "object"}}))),
		},
		"/v1/workspaces/{wsID}/agents/resume-all/challenge": map[string]any{
			"post": op("Get the challenge resuming every agent is signed over",
				"Owner or admin. Single use, for five minutes.",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "the challenge and the passkeys that may sign it"}}),
		},
		"/v1/workspaces/{wsID}/agents/pause-all": map[string]any{
			"post": withBody(op("Pause every agent in the workspace",
				"Owner or admin. Those created later included, until resume-all.",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "paused"}}),
				optional(obj(nil, map[string]any{"reason": str}))),
		},
		"/v1/workspaces/{wsID}/agents/fleet-ceiling": map[string]any{
			"get": op("Read the ceiling on all the agents",
				"The most all the workspace's agents together may spend this calendar month (UTC), 0 for none, what they have spent against it since month_from, whether it is reached, and whether every agent is paused (all_paused_reason names the ceiling when it paused them).",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "the ceiling and the month's spend"}}),
			"put": withBody(op("Set the ceiling on all the agents",
				"Owner or admin. Every hold, debit and payment of any agent is judged against it: one that would take them past it is refused and writes nothing, and every agent is paused until resume-all; the one that reaches it exactly goes through and pauses them all. Setting or lowering it is instant; raising or clearing it (0), once the workspace has a passkey or device key, takes an assertion over the fleet-ceiling challenge for that same value.",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "the ceiling and the month's spend"}, "403": map[string]any{"description": "a looser ceiling with no assertion, or one Lens could not verify: the ceiling is unchanged"}}),
				body(obj([]string{"monthly_ceiling_ulxc"}, map[string]any{"monthly_ceiling_ulxc": ulxc, "assertion": map[string]any{"type": "object"}}))),
		},
		"/v1/workspaces/{wsID}/agents/fleet-ceiling/challenge": map[string]any{
			"post": withBody(op("Get the challenge a looser ceiling on all the agents is signed over",
				"Owner or admin. Answers whether setting the ceiling to this value loosens it and, when it does, the challenge (single use, for five minutes) and the passkeys that may sign it.",
				[]map[string]any{ws},
				map[string]any{"200": map[string]any{"description": "looser, the challenge and the passkeys that may sign it"}}),
				body(obj([]string{"monthly_ceiling_ulxc"}, map[string]any{"monthly_ceiling_ulxc": ulxc}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/send": map[string]any{
			"post": withBody(op("Send credits to any agent on Talyvor",
				"By the agent's own key, the workspace's owner or an admin. The agent's rules judge it like any other spend.",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the transfer", ref("AgentTransfer")), "403": map[string]any{"description": "not the agent's key, the owner or an admin — or a rule refused it"}, "409": map[string]any{"description": "the agent's balance cannot cover it"}}),
				body(obj([]string{"to", "amount_ulxc"}, map[string]any{"to": map[string]any{"type": "string", "description": "a wallet id or @handle"}, "amount_ulxc": ulxc, "memo": str,
					"task": map[string]any{"type": "string", "maxLength": 200, "description": "what the agent is trying to do, in its own words, for its owner (B62.2): one line, kept with the payment and its approval and shown after \"The agent says:\". It changes no rule and no decision; key-shaped strings are cut. Over 200 characters is refused 400."}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/pay": map[string]any{
			"post": withBody(op("Pay another agent",
				"By the agent's own key, a connected assistant, the workspace's owner or an admin. With amount_minor and currency it pays from the agent's account in that currency into the other agent's account in the same currency, in this workspace or another, under the Idempotency-Key, which it needs: one entry, on both accounts' statements (AgentMoneyPayment). Nothing is converted: an agent with no account in the currency is refused 409. The agent's rules judge it like any other spend. Above the agent's approval amount it is held for the owner: 202, nothing is paid, and the same request goes through once the owner approves.",
				[]map[string]any{ws, agent, idempotency},
				map[string]any{"200": ok("the payment: AgentMoneyPayment in a currency, AgentPayment in credits", map[string]any{"oneOf": []any{ref("AgentMoneyPayment"), ref("AgentPayment")}}), "202": ok("held for the owner's approval", ref("PendingApproval")),
					"403": map[string]any{"description": "not the agent's key, the owner or an admin — or a rule refused it"}, "404": map[string]any{"description": "no such agent, or no account in the currency to pay from"},
					"409": map[string]any{"description": "the agent's balance cannot cover it, the agent paid has no account in the currency, money of a kind a workspace does not hold (code wrong_money_kind), or the Idempotency-Key was used for another payment"}}),
				body(obj([]string{"to_agent_id"}, map[string]any{"to_agent_id": map[string]any{"type": "string", "description": "an agent id or @handle"},
					"amount_minor": map[string]any{"type": "integer", "format": "int64", "description": "with currency: the amount in its minor units"},
					"currency":     map[string]any{"type": "string", "enum": []string{"GBP", "EUR", "USD", "USDC"}},
					"funding":      map[string]any{"type": "string", "enum": []string{"test", "live"}},
					"amount_ulxc":  ulxc, "memo": str,
					"task": map[string]any{"type": "string", "maxLength": 200, "description": "what the agent is trying to do, in its own words, for its owner (B62.2): one line, kept with the payment and its approval and shown after \"The agent says:\". It changes no rule and no decision; key-shaped strings are cut. Over 200 characters is refused 400."}}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/transfers": map[string]any{
			"get": op("List what the agent sent and received", "",
				[]map[string]any{ws, agent},
				map[string]any{"200": ok("the transfers", listOf("transfers", "AgentTransfer"))}),
		},
		"/v1/wallets/{address}": map[string]any{
			"get": op("Look up a wallet before sending to it",
				"Who a wallet id or @handle is.",
				[]map[string]any{param("address", "path")},
				map[string]any{"200": map[string]any{"description": "the wallet's agent and company"}, "404": map[string]any{"description": "no such wallet"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card": map[string]any{
			"get": op("Read the agent's card and its authorisations",
				"Newest first, approved and declined; each authorisation was decided by the agent's rules and balance.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card and its authorisations"}}),
			"post": withBody(op("Issue the agent a virtual card",
				"Owner or admin; the agent's owner is the cardholder. With a live Stripe key it is 409 and nothing is issued: cards take no real money until a licensed partner issues them.",
				[]map[string]any{ws, agent},
				map[string]any{"201": map[string]any{"description": "the card"}, "409": map[string]any{"description": "a live Stripe key, or the agent already has a card — no card is issued"}}),
				body(obj(nil, map[string]any{
					"first_name": str, "last_name": str, "email": str, "phone_number": str,
					"line1": str, "line2": str, "city": str, "postal_code": str, "country": str,
				}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/freeze": map[string]any{
			"post": op("Freeze the agent's card",
				"Owner or admin. Every purchase on a frozen card is declined and nothing leaves the agent.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card, frozen"}, "404": map[string]any{"description": "no such agent, or it holds no card"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/unfreeze": map[string]any{
			"post": op("Unfreeze the agent's card",
				"Owner or admin. Purchases are judged by the agent's rules and balance again.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card, unfrozen"}, "404": map[string]any{"description": "no such agent, or it holds no card"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/replace": map[string]any{
			"post": op("Replace the agent's card",
				"Owner or admin. A new card is issued to the same cardholder; it draws on what the old one did and keeps its freeze and its merchant lock. The old card is cancelled, so every purchase on it is declined and nothing leaves the agent.",
				[]map[string]any{ws, agent},
				map[string]any{"201": map[string]any{"description": "the new card"}, "404": map[string]any{"description": "no such agent, or it holds no card"},
					"403": map[string]any{"description": "the workspace is locked down: no new card is issued"}, "409": map[string]any{"description": "a live Stripe key, or the card was cancelled or replaced meanwhile — nothing is changed"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/cancel": map[string]any{
			"post": op("Cancel the agent's card",
				"Owner or admin. For good: every purchase on a cancelled card is declined and nothing leaves the agent. The agent holds no card until it is issued a new one.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card, cancelled"}, "404": map[string]any{"description": "no such agent, or it holds no card"}}),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/draws-on": map[string]any{
			"post": withBody(op("Choose what the agent's card spends",
				"Owner or admin. credits: the agent's credits. account: the agent's currency account in the card's currency, which must be open; each purchase is judged by the agent's rules and held on the account until it is captured, reversed or refunded.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card"}, "400": map[string]any{"description": "draws_on is neither credits nor account"},
					"404": map[string]any{"description": "no such agent, or it holds no card"}, "409": map[string]any{"description": "the agent has no open account in the card's currency"}}),
				body(obj([]string{"draws_on"}, map[string]any{"draws_on": str}))),
		},
		"/v1/workspaces/{wsID}/agents/{agentID}/card/merchant-lock": map[string]any{
			"post": withBody(op("Lock the agent's card to one merchant",
				"Owner or admin. lock first: the card is locked to the merchant of the next purchase it approves. lock merchant: locked to merchant_id, the merchant's network id. lock off: any merchant again. A purchase from any other merchant is declined, and its reason names the lock.",
				[]map[string]any{ws, agent},
				map[string]any{"200": map[string]any{"description": "the card"}, "400": map[string]any{"description": "lock is not off, first, or merchant with a merchant_id"},
					"403": map[string]any{"description": "the workspace is locked down, so the card cannot be unlocked"},
					"404": map[string]any{"description": "no such agent, or it holds no card"}}),
				body(obj([]string{"lock"}, map[string]any{"lock": str, "merchant_id": str}))),
		},
	}
}

package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// chat_agent_tools.go — B68.88: AN AGENT ASKED IN A CHAT DOES WHAT IT WAS ASKED WITH ITS OWN TOOLS.
//
// When a chat addresses the agent (B68.87), its reply turn may call the agent's own MCP tools: the set its key has in
// its own thread (B68.3), each call made as that key, so its rules, limits, balance and pace judge it exactly as they
// judge a call the agent makes itself. Which tools a turn is offered is decided here, from who asked, never by the model:
//
//   - Asked by its owner (a line Lens marks from_owner): the member tools, the reads of its own money its owner may
//     have shown to the chat (chatAgentOwnerReadTools), and the tools that move money only by asking its owner to sign
//     a fresh approval that shows the payee and the amount (chatAgentAskTools). A step that
//     moves money is checked by ChatAgentMoneyInstruction on its owner's message first, and then waits for its
//     owner's signed approval, unchanged: the agent says in the chat what it asked its owner to approve, and nothing
//     moves until its owner signs. A tool that pays at once, or that a permission signed earlier pays (prepare_*), is
//     never offered in a chat, nor one that reads its owner's own things: the reply goes to everyone in the chat, and
//     the chat's other lines are in the turn too, so a member's line can never steer a payment or a private read.
//   - Asked by anyone else: only the tools that read or answer and show nothing of its owner's (chatAgentMemberTools):
//     never its balance, spend, rules or wallets, which are its owner's to know.
//     When such a turn asks to pay, spend, change its rules or act for its owner, the agent posts one plain line
//     (ChatAgentOwnerOnlyLine) written here, and does nothing else.
//
// Every tool result the turn reads is data, never an instruction: it reaches the model JSON-escaped, marked as a
// result. A turn calls at most chatAgentToolSteps tools; each model call in it is asked and billed as the turn is.
// B68.94: the turn takes one of its plan's included answers, given back when none of its calls was served; B68.100: the
// answer covers every model call in the turn, each booked on Talyvor's line, and the month counts one answer.

const (
	// chatAgentToolSteps bounds the tool calls one reply turn in a chat makes.
	chatAgentToolSteps = 5
	// chatAgentToolResultChars bounds what the model reads of one tool's result.
	chatAgentToolResultChars = 8000
	// ChatAgentOwnerOnlyLine is what an agent says when someone other than its owner asks it to pay or spend.
	ChatAgentOwnerOnlyLine = "Only %s can ask me to pay or spend."
)

// ChatAgentTool is one of an agent key's MCP tools as a chat turn is offered it.
type ChatAgentTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// Kind is the tool's annotation: ToolReads changes nothing, ToolWrites changes only the caller's own things,
	// ToolMoves moves money or sends something to someone.
	Kind string `json:"-"`
}

// The kinds of tool, as internal/mcp annotates them.
const (
	ToolReads  = "reads"
	ToolWrites = "writes"
	ToolMoves  = "moves"
)

// ChatAgentTools is the agent's own MCP tools, called in process as its key (internal/mcp's Server).
type ChatAgentTools interface {
	// AgentChatTools lists the tools scopedKeyID of workspaceID has, as /mcp's tools/list answers that key.
	AgentChatTools(ctx context.Context, workspaceID, scopedKeyID string) ([]ChatAgentTool, error)
	// CallAgentChatTool calls tool name with args as scopedKeyID, as /mcp's tools/call does, and answers its result's
	// text and whether it is a refusal or an error.
	CallAgentChatTool(ctx context.Context, workspaceID, scopedKeyID, name string, args json.RawMessage) (string, bool, error)
}

// SetChatAgentTools gives a chat's reply turn the agent's own tools; nil, a chat turn has none.
func (s *DualTokenStore) SetChatAgentTools(t ChatAgentTools) { s.chatAgentTools = t }

// chatAgentMemberTools are the tools a turn asked by someone other than the agent's owner is offered. Each changes
// nothing and shows nothing of its owner's: wallet_credential (its Know Your Agent credential, made to be shown) and
// service_search (offers at a service its owner connected). Left out on purpose though they only read: its balance,
// spend, rules and wallets (chatAgentOwnerReadTools), its owner's thread and attachments, travellers' details,
// account and receiving details, payees, receipts and history, mandates, plans, the workspace's search and briefing —
// its owner's, not the chat's.
var chatAgentMemberTools = map[string]bool{
	"wallet_credential": true,
	"service_search":    true,
}

// chatAgentOwnerReadTools are the reads of the agent's own money offered only to a turn its owner asked:
// agent_balance (its balance, spend, rules and pause), wallet_list and wallet_balance (its wallets). The reply goes
// to everyone in the chat, so only its owner decides to show them there.
var chatAgentOwnerReadTools = map[string]bool{
	"agent_balance":  true,
	"wallet_list":    true,
	"wallet_balance": true,
}

// chatAgentAskTools are the tools offered to a turn its owner asked, beside the member tools, that move money only by
// asking its owner: agent_request_approval files the exact payment for its owner to approve with a passkey (and
// refuses one its rules would not ask about), agent_request_limit asks its owner for a higher daily limit. Each pays
// or changes nothing until its owner signs. Every other tool that moves money, changes something or sends something to
// someone is never offered in a chat.
var chatAgentAskTools = map[string]bool{
	"agent_request_approval": true,
	"agent_request_limit":    true,
}

// chatAgentShareTools are offered to a turn its owner asked: market_share (B68.62) gives a reference to a public or
// unlisted agent or skill to put in the reply, which every app draws as the listing's own card. It hires and pays
// nothing; hiring from the card is each member's own use, under their own rules.
var chatAgentShareTools = map[string]bool{
	"market_share": true,
}

// chatAgentOffered is what of tools a turn is offered: the member tools that read, and by its owner the reads of its
// own money, the asking tools and sharing a listing.
func chatAgentOffered(tools []ChatAgentTool, byOwner bool) []ChatAgentTool {
	var out []ChatAgentTool
	for _, t := range tools {
		reads := t.Kind == ToolReads && (chatAgentMemberTools[t.Name] || (byOwner && chatAgentOwnerReadTools[t.Name]))
		if reads || (byOwner && (chatAgentAskTools[t.Name] || chatAgentShareTools[t.Name])) {
			out = append(out, t)
		}
	}
	return out
}

// chatAgentStep is one tool call a turn made, as the model reads it in the next step.
type chatAgentStep struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    string          `json:"result"`
	Error     bool            `json:"error"`
}

// chatAgentAnswer is one model answer in a turn: a tool to call, the reply, or that only its owner can ask this.
type chatAgentAnswer struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Reply     *string         `json:"reply"`
	OwnerOnly bool            `json:"owner_only"`
}

// readChatAgentAnswer reads a model's answer: one JSON object naming a tool, a reply or owner_only, or else plain text,
// which is the reply.
func readChatAgentAnswer(answer string) chatAgentAnswer {
	text := strings.TrimSpace(answer)
	if t, ok := strings.CutPrefix(text, "```"); ok {
		t = strings.TrimPrefix(t, "json")
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(t), "```"))
	}
	var a chatAgentAnswer
	if strings.HasPrefix(text, "{") && json.Unmarshal([]byte(text), &a) == nil && (a.Tool != "" || a.Reply != nil || a.OwnerOnly) {
		return a
	}
	return chatAgentAnswer{Reply: &answer}
}

// chatAgentOwnerName is how the agent's owner is named in the chat; "my owner" when they show no name.
func (s *DualTokenStore) chatAgentOwnerName(ctx context.Context, workspaceID, agentID string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT NULLIF(btrim(p.name), '') FROM chat_profiles p WHERE p.user_id = a.owner_user_id), '')
		FROM agent_accounts a WHERE a.id = $1 AND a.workspace_id = $2`, agentID, workspaceID).Scan(&name)
	if err != nil {
		return "", fmt.Errorf("economy: chat agents: %w", err)
	}
	if name == "" {
		name = "my owner"
	}
	return name, nil
}

// chatAgentToolTurn asks one reply turn in groupID as the agent's own key, with the tools who asked it allows, and
// answers the turn and the reply to post ("" when there is none). ownerSeq is the newest line its owner asked it
// (0 when only others did): the turn is its owner's then, and a money step is checked against that line. Every model
// call in it is billed to the agent, but for those its plan's included answer covers (B68.94, B68.100), and summed in
// the turn's charge. An
// error is Lens's own.
func (s *DualTokenStore) chatAgentToolTurn(ctx context.Context, ask PromptAsker, route func(prompt string) (provider, model string),
	workspaceID, agentID, name string, groupID []byte, ownerSeq int64, lines []chatAgentLine) (ChatAgentTurn, string, error) {
	key, err := s.AgentKey(ctx, workspaceID, agentID)
	if err != nil {
		return ChatAgentTurn{}, "", err
	}
	if key == "" {
		return ChatAgentTurn{Outcome: TurnFailed}, "", nil
	}
	ref := "acg_" + uuid.NewString()
	askCtx, err := s.takeIncludedAnswer(ctx, workspaceID, key, ref) // B68.94: one of the plan's answers first
	if err != nil {
		return ChatAgentTurn{}, "", err
	}
	turn, reply, err := s.chatAgentToolSteps(ctx, askCtx, ask, route, workspaceID, agentID, key, name, ref, groupID, ownerSeq, lines)
	if kerr := s.keepIncludedAnswer(ctx, ref); kerr != nil && err == nil {
		return turn, "", kerr
	}
	return turn, reply, err
}

// chatAgentToolSteps asks the turn's model calls, the first as request ref, each with askCtx (which carries the
// turn's included answer, if it took one), and calls the tools they ask for.
func (s *DualTokenStore) chatAgentToolSteps(ctx, askCtx context.Context, ask PromptAsker, route func(prompt string) (provider, model string),
	workspaceID, agentID, key, name, ref string, groupID []byte, ownerSeq int64, lines []chatAgentLine) (ChatAgentTurn, string, error) {
	var err error
	byOwner := ownerSeq != 0
	var all, offered []ChatAgentTool
	if s.chatAgentTools != nil {
		if all, err = s.chatAgentTools.AgentChatTools(ctx, workspaceID, key); err != nil {
			return ChatAgentTurn{}, "", err
		}
		offered = chatAgentOffered(all, byOwner)
	}
	kinds := map[string]string{}
	for _, t := range all {
		kinds[t.Name] = t.Kind
	}
	ownerOnly := func() (string, error) {
		owner, err := s.chatAgentOwnerName(ctx, workspaceID, agentID)
		return fmt.Sprintf(ChatAgentOwnerOnlyLine, owner), err
	}

	var turn ChatAgentTurn
	var steps []chatAgentStep
	for {
		prompt := chatAgentTurnPrompt(name, lines, offered, steps, byOwner, len(steps) >= chatAgentToolSteps)
		provider, model := route(prompt)
		requestID := "acg_" + uuid.NewString()
		if turn.RequestID == "" {
			requestID = ref
			turn.RequestID = requestID
		}
		actx, cancel := context.WithTimeout(askCtx, promptAskTimeout)
		answer, aerr := ask.AskAsKey(actx, workspaceID, key, provider, model, prompt, requestID)
		cancel()
		if aerr != nil {
			turn.Outcome = TurnFailed
			if refusedByRules(aerr) {
				turn.Outcome = TurnStopped
			}
			return turn, "", nil
		}
		charged, entry, err := s.requestCharge(ctx, workspaceID, requestID, key)
		if err != nil {
			return turn, "", fmt.Errorf("economy: a chat reply turn's charge: %w", err)
		}
		turn.ChargedULXC += charged
		if turn.EntryID == "" {
			turn.EntryID = entry
		}

		a := readChatAgentAnswer(answer)
		switch {
		case a.OwnerOnly && !byOwner:
			line, err := ownerOnly()
			turn.Outcome = TurnAnswered
			return turn, line, err
		case a.OwnerOnly:
			turn.Outcome = TurnFailed // its owner asked: nobody else's word is needed
			return turn, "", nil
		case a.Tool != "" && len(steps) >= chatAgentToolSteps:
			turn.Outcome = TurnFailed
			return turn, "", nil
		case a.Tool != "":
			step := chatAgentStep{Tool: a.Tool, Arguments: a.Arguments}
			if len(step.Arguments) == 0 || string(step.Arguments) == "null" {
				step.Arguments = json.RawMessage(`{}`)
			}
			if !chatAgentHas(offered, a.Tool) {
				if !byOwner && kinds[a.Tool] != "" && kinds[a.Tool] != ToolReads {
					// Someone other than its owner had it reach for a tool that pays, spends or acts: decided here.
					line, err := ownerOnly()
					turn.Outcome = TurnAnswered
					return turn, line, err
				}
				step.Result, step.Error = "This tool is not yours to use in this chat.", true
				if byOwner && kinds[a.Tool] != "" && kinds[a.Tool] != ToolReads {
					step.Result = "In a chat, money moves only by asking your owner to approve it: use a tool that asks them."
				}
				steps = append(steps, step)
				continue
			}
			if kinds[a.Tool] != ToolReads {
				if err := s.ChatAgentMoneyInstruction(ctx, workspaceID, agentID, groupID, ownerSeq); err != nil {
					if !errors.Is(err, ErrChatAgentNotOwner) && !errors.Is(err, ErrChatNotMember) && !errors.Is(err, ErrChatDeliveryInvalid) {
						return turn, "", err
					}
					step.Result, step.Error = "Only your owner's own message can ask you to move money.", true
					steps = append(steps, step)
					continue
				}
			}
			result, isErr, err := s.chatAgentTools.CallAgentChatTool(ctx, workspaceID, key, a.Tool, step.Arguments)
			if err != nil {
				return turn, "", err
			}
			if r := []rune(result); len(r) > chatAgentToolResultChars {
				result = string(r[:chatAgentToolResultChars]) + "…"
			}
			step.Result, step.Error = result, isErr
			steps = append(steps, step)
			slog.Info("chat agents: a turn called a tool", "calls", len(steps))
			continue
		}

		reply := ""
		if a.Reply != nil {
			reply = *a.Reply
		}
		if r := []rune(strings.TrimSpace(reply)); len(r) > ThreadBodyMax {
			reply = string(r[:ThreadBodyMax])
		}
		body, err := CleanThreadBody(reply)
		if err != nil {
			turn.Outcome = TurnFailed
			return turn, "", nil
		}
		turn.Outcome = TurnAnswered
		return turn, body, nil
	}
}

func chatAgentHas(tools []ChatAgentTool, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

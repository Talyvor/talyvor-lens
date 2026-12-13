package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/proxy"
	"github.com/talyvor/lens/internal/router"
)

// B68.76 — the agent service: after a person's message to an encrypted chat (chat_delivery_handler.go), each agent in
// it makes one pass over it in the background (economy.RunChatAgent): it joins the first time, reads what is new, and
// answers once, asked as the agent's own key and billed to it, as B68.3's reply turn in its own thread is. An agent
// with no live key is asked on a key issued for this pass only (turnKey), revoked once it ends. Logs count; never a
// key, a group or what anyone wrote.

// chatAgentPassTimeout bounds one pass: reading, the model's answer and posting it.
const chatAgentPassTimeout = threadTurnTimeout

// chatAgentAsker asks the reply turn's model through the proxy as the agent's own key, named as a chat's call.
type chatAgentAsker struct{ p *proxy.Proxy }

func (a chatAgentAsker) AskAsKey(ctx context.Context, workspaceID, scopedKeyID, provider, model, prompt, requestID string) (string, error) {
	return a.p.AskAsKey(proxy.WithAskFeature(ctx, "agent-chat"), workspaceID, scopedKeyID, provider, model, prompt, requestID)
}

// newChatAgentPasser runs a pass for each agent in a chat after a message to it, each in the background.
func newChatAgentPasser(bank *economy.DualTokenStore, keys threadKeys, ask economy.PromptAsker,
	pick func(ctx context.Context, provider, requestedModel, prompt string) router.RoutingDecision, provider string) func(groupID []byte) {
	return func(groupID []byte) {
		groupID = append([]byte(nil), groupID...)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("chat agents: a pass stopped on a fault; the next message starts another")
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), chatAgentPassTimeout)
			defer cancel()
			agents, err := bank.ChatGroupAgents(ctx, groupID)
			if err != nil {
				slog.Warn("chat agents: the chat's agents could not be read", "err", err.Error())
				return
			}
			for _, a := range agents {
				chatAgentPass(ctx, bank, keys, ask, pick, provider, a[0], a[1], groupID)
			}
		}()
	}
}

func chatAgentPass(ctx context.Context, bank *economy.DualTokenStore, keys threadKeys, ask economy.PromptAsker,
	pick func(ctx context.Context, provider, requestedModel, prompt string) router.RoutingDecision, provider, workspaceID, agentID string, groupID []byte) {
	revoke, err := turnKey(ctx, bank, keys, workspaceID, agentID)
	if err != nil {
		slog.Warn("chat agents: a pass has no key to answer with", "workspace_id", workspaceID, "agent_id", agentID, "err", err.Error())
	}
	defer revoke()
	route := func(prompt string) (string, string) {
		d := pick(ctx, provider, "", prompt)
		if d.Provider == "" {
			d.Provider = provider
		}
		return d.Provider, d.Model
	}
	run, err := bank.RunChatAgent(ctx, ask, route, workspaceID, agentID, groupID)
	if err != nil && !errors.Is(err, economy.ErrChatNotMember) {
		slog.Warn("chat agents: a pass failed", "workspace_id", workspaceID, "agent_id", agentID, "err", err.Error())
		return
	}
	if run.Turn != nil {
		slog.Info("chat agents: reply turn", "workspace_id", workspaceID, "agent_id", agentID, "outcome", run.Turn.Outcome,
			"charged_ulxc", run.Turn.ChargedULXC, "request_id", run.Turn.RequestID)
	}
}

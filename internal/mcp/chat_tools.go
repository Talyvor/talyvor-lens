package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
)

// chat_tools.go — B68.88: an agent's reply turn in a chat calls its own tools in process, as its own key. Each list
// and call goes through dispatch with the identity AuthMiddleware stamps for that workspace key, so the key has
// exactly the tools /mcp offers it (its workspace's areas, Instant transfer for a hybrid one), and each call is
// checked, paced, judged by its rules and logged in agent_tool_calls as one it made itself. Which of them a chat turn
// may use is economy's to decide (chat_agent_tools.go).

// asAgentKey is ctx carrying scopedKeyID of workspaceID's identity, as AuthMiddleware stamps a workspace key's.
func asAgentKey(ctx context.Context, workspaceID, scopedKeyID string) context.Context {
	actx := &auth.AuthContext{WorkspaceID: workspaceID, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: scopedKeyID, Scopes: []string{auth.ScopeProxy}}
	return auth.WithAPIKey(auth.WithAuthContext(ctx, actx),
		&auth.APIKey{ID: "global", WorkspaceID: workspaceID, Name: actx.AuthMethod, Active: true, CreatedAt: time.Now().UTC()})
}

// AgentChatTools lists the tools scopedKeyID of workspaceID has, each with its annotation's kind.
func (s *Server) AgentChatTools(ctx context.Context, workspaceID, scopedKeyID string) ([]economy.ChatAgentTool, error) {
	resp := s.dispatch(asAgentKey(ctx, workspaceID, scopedKeyID), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil {
		return nil, fmt.Errorf("mcp: an agent's chat tools: %s", resp.Error.Message)
	}
	m, _ := resp.Result.(map[string]any)
	list, _ := m["tools"].([]map[string]any)
	out := make([]economy.ChatAgentTool, 0, len(list))
	for _, t := range list {
		name, _ := t["name"].(string)
		desc, _ := t["description"].(string)
		schema, err := json.Marshal(t["inputSchema"])
		if err != nil {
			return nil, fmt.Errorf("mcp: an agent's chat tools: %w", err)
		}
		kind := economy.ToolMoves // a tool with no annotation is taken as the one that moves the most
		if a, ok := toolAnnotations[name]; ok {
			switch a.kind {
			case reads:
				kind = economy.ToolReads
			case writes:
				kind = economy.ToolWrites
			}
		}
		out = append(out, economy.ChatAgentTool{Name: name, Description: desc, InputSchema: schema, Kind: kind})
	}
	return out, nil
}

// CallAgentChatTool calls tool name with args as scopedKeyID of workspaceID and answers its result's text and whether
// it is a refusal or an error. A failure inside a tool is the tool's answer, never the turn's: the error is logged by
// kind only.
func (s *Server) CallAgentChatTool(ctx context.Context, workspaceID, scopedKeyID, name string, args json.RawMessage) (string, bool, error) {
	params, err := json.Marshal(toolCallParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, err
	}
	resp := s.dispatch(asAgentKey(ctx, workspaceID, scopedKeyID), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: params})
	if resp.Error != nil {
		if resp.Error.Code == rpcErrInternal {
			slog.Warn("mcp: a chat turn's tool call failed", "tool", name)
			return "The tool failed. Try again later.", true, nil
		}
		return resp.Error.Message, true, nil
	}
	m, _ := resp.Result.(map[string]any)
	isErr, _ := m["isError"].(bool)
	var text strings.Builder
	switch blocks := m["content"].(type) {
	case []map[string]any:
		for _, b := range blocks {
			if t, ok := b["text"].(string); ok && b["type"] == "text" {
				text.WriteString(t)
			} else {
				text.WriteString("[an attachment, not shown here]")
			}
		}
	case toolContent:
		for _, b := range blocks {
			if t, ok := b["text"].(string); ok && b["type"] == "text" {
				text.WriteString(t)
			} else {
				text.WriteString("[an attachment, not shown here]")
			}
		}
	}
	return text.String(), isErr, nil
}

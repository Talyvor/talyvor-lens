package main

import (
	"context"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.3 — a reply turn is asked on the agent's own live key; an agent with none is asked on a key issued for that turn
// only, which is revoked when the turn ends, so the agent is left with no standing key and a key its owner revoked is
// never put back. The agent's own key is never revoked by a turn.
func TestB683_AReplyTurnsKeyLastsOnlyForTheTurn(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b683-key"
	store := economy.NewDualTokenStore(nil, pool, nil)
	keys := tenant.NewStore(pool)
	a, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}

	revoke, err := turnKey(ctx, store, keys, ws, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	during, err := store.AgentKey(ctx, ws, a.ID)
	if err != nil || during == "" {
		t.Fatalf("during the turn the agent's key is %q (%v), want the turn's key", during, err)
	}
	revoke()
	if after, err := store.AgentKey(ctx, ws, a.ID); err != nil || after != "" {
		t.Fatalf("after the turn the agent has key %q (%v), want none left standing", after, err)
	}

	// Its owner's key is the one a turn uses, and a turn leaves it live.
	_, own, err := keys.CreateAPIKey(ctx, ws, "Juno's own", []string{"proxy"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, a.ID, own.ID); err != nil {
		t.Fatal(err)
	}
	revoke, err = turnKey(ctx, store, keys, ws, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	revoke()
	if got, err := store.AgentKey(ctx, ws, a.ID); err != nil || got != own.ID {
		t.Fatalf("after a turn on its own key the agent's key is %q (%v), want its own %q, live", got, err, own.ID)
	}
	var issued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM workspace_api_keys WHERE workspace_id = $1`, ws).Scan(&issued); err != nil || issued != 1 {
		t.Fatalf("%d keys in the workspace (%v), want only the owner's: the first turn's is revoked, and a turn on the agent's own key issues none", issued, err)
	}
}

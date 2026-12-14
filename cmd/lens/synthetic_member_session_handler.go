package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/members"
)

// B54.50 — the testers get a member's token for a test workspace on the synthetic key, as B17.584 gets them a role
// person's session, so they never need the provisioning secret:
//
//	POST /v1/synthetic/workspaces/{wsID}/member-session  {"identity", "token", "ttl_hours"} → {"workspace_id", "token",
//	                                     "expires_at"}: the identity accepts invite `token` to the workspace, as
//	                                     POST /v1/provision/invites/accept does, and gets the read-only token
//	                                     POST /v1/provision mints a member (memberScopes), for at most an hour.
//
// Only a test (synthetic, active) workspace: any other is 404, as if it were not there. Only an invite to that same
// workspace that is still live: one to another workspace, a revoked, expired or used-up one is 404, and nothing is
// accepted or minted. The identity is a synthetic one of its own, so the synthetic key never makes a real person a
// member of anything.

// syntheticMemberSessionTTL is the longest a test member's token lasts.
const syntheticMemberSessionTTL = time.Hour

// syntheticMembers is what the member door needs of members.Store.
type syntheticMembers interface {
	Preview(ctx context.Context, identity, ownWS, token string) (ws string, name string, err error)
	Accept(ctx context.Context, identity, ownWS, token string) (m members.Member, created bool, err error)
}

// syntheticMemberIdentity is the identity a test member joins as: one per identity the testers name.
func syntheticMemberIdentity(identity string) string { return "synthetic-member|" + identity }

// mountSyntheticMemberSessionRoute registers the member door on the synthetic key; unset key or deps ⇒ not registered.
func mountSyntheticMemberSessionRoute(r chi.Router, key string, d syntheticDeps) {
	if key == "" || d.members == nil || d.mint == nil || d.plans == nil {
		return
	}
	r.Post("/v1/synthetic/workspaces/{wsID}/member-session", syntheticGuard(key, "member-session",
		&callLimiter{max: syntheticMaxDueCalls, per: syntheticCallsPer}, d, d.memberSession))
}

func (d syntheticDeps) memberSession(w http.ResponseWriter, r *http.Request) (int, string) {
	ws := chi.URLParam(r, "wsID")
	var in struct {
		Identity string `json:"identity"`
		Token    string `json:"token"`
		TTLHours int    `json:"ttl_hours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return 0, "error: bad request"
	}
	in.Identity, in.Token = strings.TrimSpace(in.Identity), strings.TrimSpace(in.Token)
	if in.Identity == "" || in.Token == "" {
		writeJSONErr(w, http.StatusBadRequest, "identity and token required")
		return 0, "error: bad request"
	}
	var test bool
	if err := d.plans.QueryRow(r.Context(),
		`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = $1 AND synthetic AND active)`, ws).Scan(&test); err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return 0, "error: " + err.Error()
	}
	if !test {
		writeJSONErr(w, http.StatusNotFound, "no such test workspace")
		return 0, "refused: not a test workspace"
	}
	identity := syntheticMemberIdentity(in.Identity)
	own := deriveWorkspaceID(identity)
	// The invite is read before it is used, so one to another workspace is never accepted.
	inviteWS, _, err := d.members.Preview(r.Context(), identity, own, in.Token)
	if err == nil && inviteWS != ws {
		err = members.ErrNotFound
	}
	if err != nil {
		writeMembersErr(w, err)
		if errors.Is(err, members.ErrNotFound) || errors.Is(err, members.ErrConflict) {
			return 0, "refused: no such invite"
		}
		return 0, "error: " + err.Error()
	}
	m, _, err := d.members.Accept(r.Context(), identity, own, in.Token)
	if err != nil {
		writeMembersErr(w, err)
		if errors.Is(err, members.ErrNotFound) || errors.Is(err, members.ErrConflict) {
			return 0, "refused: no such invite"
		}
		return 0, "error: " + err.Error()
	}
	if m.WorkspaceID != ws {
		writeJSONErr(w, http.StatusInternalServerError, "the invite joined another workspace")
		return 0, "error: invite workspace moved"
	}
	ttl := auth.ClampTTL(time.Duration(in.TTLHours) * time.Hour)
	if ttl > syntheticMemberSessionTTL {
		ttl = syntheticMemberSessionTTL
	}
	tok, err := d.mint(ws, m.ID, memberScopes, ttl)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return 0, "error: " + err.Error()
	}
	writeJSONOK(w, http.StatusOK, map[string]any{
		"workspace_id": ws,
		"token":        tok,
		"expires_at":   time.Now().Add(ttl).UTC().Format(time.RFC3339),
	})
	return 1, "ok"
}

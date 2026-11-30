package main

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
)

// B62.13 — the testers bring an approved, unused approval to the end of its 24 hours on a test workspace, so the
// nightly sees the agent's retry after it held for a fresh approval with no posting:
//
//	POST /v1/synthetic/workspaces/{wsID}/agents/approvals/{approvalID}/expire  {} → {"approval_id", "expires_at"}:
//	                                     the approval's life ends now. Nothing else changes: the agent's next retry
//	                                     marks it expired and files a fresh one, as it does after 24 hours.
//
// 404 for a workspace that is not a test one or an approval not its own; 409 for an approval that is not approved and
// unused (pending, denied, used, expired). Like …/payee it is not under testOnly, so a real workspace is 404, never 403.

func (d syntheticDueDeps) approvalExpire(w http.ResponseWriter, r *http.Request) (int, string) {
	approval := chi.URLParam(r, "approvalID")
	expiresAt, err := d.approvals.ExpireTestApproval(r.Context(), chi.URLParam(r, "wsID"), approval)
	switch {
	case errors.Is(err, economy.ErrApprovalNotFound):
		writeJSONErr(w, http.StatusNotFound, "no approval in this test workspace has that id")
		return 0, "refused: no such approval"
	case errors.Is(err, economy.ErrApprovalNotApproved):
		writeJSONErr(w, http.StatusConflict, "this approval is not approved and unused")
		return 0, "refused: not approved"
	case err != nil:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return 0, "error: " + err.Error()
	}
	writeJSONOK(w, http.StatusOK, map[string]any{"approval_id": approval, "expires_at": expiresAt})
	return 1, "ok"
}

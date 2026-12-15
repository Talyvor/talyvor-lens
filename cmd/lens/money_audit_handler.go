package main

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B28.341 — the wallet audit log: every entry of every hash-chained record in the workspace (economy/audit_chain.go),
// each with who asked for it and the money entry it posted, so a fund reads as one row naming the person and its
// entry id. Nothing here moves money.
//
//	GET /v1/money/audit-log             — {"entries": [{"at", "subject", "seq", "kind", "by", "entry_id", "body",
//	                                    "prev_hash", "hash"}], "verified", "broken"}, oldest first; the owner's
//	GET /v1/money/audit-log?format=csv  — the same entries as talyvor-audit-log.csv, one row each, in the same order
//
// Mounted in the authed group.

type moneyAuditBank interface {
	WalletAuditLog(ctx context.Context, workspaceID string) ([]economy.WalletAuditRow, string, error)
}

func mountMoneyAuditRoutes(r chi.Router, bank moneyAuditBank) {
	r.Get("/v1/money/audit-log", func(w http.ResponseWriter, req *http.Request) {
		ws, _ := auth.WorkspaceIdentity(req.Context())
		if _, owner := storedanswers.OwnerOrAdmin(req.Context()); ws == "" || !owner {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner may read its audit log")
			return
		}
		rows, broken, err := bank.WalletAuditLog(req.Context(), ws)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if wantsCSV(req) {
			writeListCSV(w, "talyvor-audit-log", rows)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"entries": rows, "verified": broken == "", "broken": broken})
	})
}

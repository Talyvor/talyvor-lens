package main

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/approvalchat"
)

// B68.77 — what a test workspace's Slack, Teams or Discord webhook would have been sent.
//
//	GET /v1/synthetic/workspaces/{wsID}/approval-chat/posts → {"posts":[{"kind","what","body","at"}, …]}: each
//	                                     approval and receipt internal/approvalchat kept instead of posting, newest
//	                                     last, the latest 100. A workspace that is not a test one answers 404. The
//	                                     webhook's URL is in no answer.
//
// It lets the nightly testers check those posts without a real Slack, Teams or Discord. It is registered only while
// LENS_SYNTHETIC_KEY is set and the webhooks can be kept (LENS_PROVIDER_SECRET_KEK).

// syntheticChatPosts is *approvalchat.Store.
type syntheticChatPosts interface {
	Captured(ctx context.Context, workspaceID string) ([]approvalchat.Capture, bool, error)
}

func mountSyntheticApprovalChatRoute(r chi.Router, key string, d syntheticDeps) {
	if key == "" || d.chatPosts == nil {
		return
	}
	r.Get("/v1/synthetic/workspaces/{wsID}/approval-chat/posts", syntheticGuard(key, "approval-chat-posts",
		&callLimiter{max: syntheticMaxDueCalls, per: syntheticCallsPer}, d, d.approvalChatPosts))
}

func (d syntheticDeps) approvalChatPosts(w http.ResponseWriter, r *http.Request) (int, string) {
	posts, test, err := d.chatPosts.Captured(r.Context(), chi.URLParam(r, "wsID"))
	switch {
	case err != nil:
		writeJSONErr(w, http.StatusInternalServerError, "the test workspace's posts cannot be read")
		return 0, "error: " + err.Error()
	case !test:
		writeJSONErr(w, http.StatusNotFound, "no test workspace has that id")
		return 0, "refused: not a test workspace"
	}
	writeJSONOK(w, http.StatusOK, map[string]any{"posts": posts})
	return len(posts), "ok"
}

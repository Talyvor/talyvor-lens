package api

// B68.77: GET /v1/synthetic/workspaces/{wsID}/approval-chat/posts, what a test workspace's Slack, Teams or Discord
// webhook would have been sent — beside the undocumented synthetic-key routes it belongs to, registered only when
// LENS_SYNTHETIC_KEY is set.
func init() { undocumentedRoutes["B68.77"] = 1 }

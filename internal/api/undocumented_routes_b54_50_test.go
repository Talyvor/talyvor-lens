package api

// B54.50: POST /v1/synthetic/workspaces/{wsID}/member-session — a tester gets a member's token for a test workspace
// by its invite, undocumented beside the other synthetic-key routes, registered only when LENS_SYNTHETIC_KEY is set.
func init() { undocumentedRoutes["B54.50"] = 1 }

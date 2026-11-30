package api

// B62.13: POST /v1/synthetic/workspaces/{wsID}/agents/approvals/{approvalID}/expire — a tester ends a test workspace's
// approved, unused approval now, undocumented beside the other synthetic-key routes, registered only when
// LENS_SYNTHETIC_KEY is set.
func init() { undocumentedRoutes["B62.13"] = 1 }

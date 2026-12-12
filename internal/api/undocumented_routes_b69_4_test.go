package api

// B69.4: POST, GET and DELETE /v1/workspaces/{wsID}/plans/{planID}/shares and the signed-out
// GET /v1/public/plan-shares/{token}: a plan's link and its page. Undocumented until the apps' share sheet and the page
// outside Talyvor publish them, through the suite's BFF.
func init() { undocumentedRoutes["B69.4"] = 4 }

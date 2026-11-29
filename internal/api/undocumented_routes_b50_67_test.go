package api

// B50.67: POST /v1/workspaces/{wsID}/agents/fund-requests/{requestID}/challenge, the challenge a fund request's approval
// is signed over — undocumented, as the approval route's own challenge is.
func init() { undocumentedRoutes["B50.67"] = 1 }

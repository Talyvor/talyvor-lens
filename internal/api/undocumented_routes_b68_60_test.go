package api

// B68.60: connect an agent by scanning its code, as the signed-in owner (POST /v1/workspaces/{wsID}/agent-connects/read,
// POST /v1/workspaces/{wsID}/agent-connects). Its builder takes the agent's key at /agent-connects/{requestID}/key,
// outside /v1.
func init() { undocumentedRoutes["B68.60"] = 2 }

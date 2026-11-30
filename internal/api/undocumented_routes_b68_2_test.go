package api

// B68.2: GET and POST /v1/workspaces/{wsID}/agents/{agentID}/messages and POST …/agents/{agentID}/read, an agent's
// thread kept on the server. Undocumented until B68.4 publishes the thread they are a part of, for the apps through
// the suite's BFF (B68.6) only.
func init() { undocumentedRoutes["B68.2"] = 3 }

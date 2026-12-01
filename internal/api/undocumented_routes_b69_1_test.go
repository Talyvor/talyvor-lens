package api

// B69.1: GET /v1/workspaces/{wsID}/services, POST …/services/{serviceID}/tell-me-when, GET …/agents/{agentID}/services,
// POST …/agents/{agentID}/services/{serviceID}/challenge, and PUT and DELETE …/agents/{agentID}/services/{serviceID}:
// the services an agent can hold. Undocumented until the apps' Services screens publish them, through the suite's BFF.
func init() { undocumentedRoutes["B69.1"] = 6 }

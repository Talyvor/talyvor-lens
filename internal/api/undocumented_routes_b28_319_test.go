package api

func init() {
	// B28.319: GET /v1/workspaces/{wsID}/agents/rules-proposals and POST …/agents/{agentID}/rules/proposals/{proposalID}/decline
	// — an agent's own request for a higher daily limit, waiting for a person, beside B52.41's proposal routes, which are
	// undocumented too.
	undocumentedRoutes["B28.319"] = 2
}

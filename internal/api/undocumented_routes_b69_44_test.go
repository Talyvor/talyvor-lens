package api

// B69.44: POST /v1/workspaces/{wsID}/agents/{agentID}/questions/{questionID}/answer, the owner's answer to a question
// the agent asked in its thread. Undocumented until the apps' "Three questions" block publishes it, through the suite's
// BFF.
func init() { undocumentedRoutes["B69.44"] = 1 }

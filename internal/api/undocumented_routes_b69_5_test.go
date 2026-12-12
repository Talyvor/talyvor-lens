package api

// B69.5: POST /v1/workspaces/{wsID}/agents/{agentID}/attachments and GET …/agents/{agentID}/attachments/{attachmentID},
// a photo, PDF or link in an owner's message to an agent. Undocumented until the apps' "Add to this chat" sheet
// publishes them, through the suite's BFF.
func init() { undocumentedRoutes["B69.5"] = 2 }

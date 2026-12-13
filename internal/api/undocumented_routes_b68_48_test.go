package api

// B68.48: whether calls are on (GET /v1/chat/calls), for the phone's encrypted chats (B68.28) only. Undocumented like
// the delivery service (B68.22) the calls belong to.
func init() { undocumentedRoutes["B68.48"] = 1 }

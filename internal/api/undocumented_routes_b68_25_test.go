package api

// B68.25: the encrypted key backup store (PUT, GET and DELETE /v1/chat/backup), for the phone's encrypted chats
// (B68.28) only. Undocumented like the delivery service (B68.22) it serves.
func init() { undocumentedRoutes["B68.25"] = 3 }

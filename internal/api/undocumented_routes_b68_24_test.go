package api

// B68.24: the encrypted media store (POST /v1/chat/media and GET /v1/chat/media/{mediaID}), for the phone's encrypted
// chats (B68.28) only. Undocumented like the delivery service (B68.22) it serves.
func init() { undocumentedRoutes["B68.24"] = 2 }

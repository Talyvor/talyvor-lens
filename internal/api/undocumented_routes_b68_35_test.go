package api

// B68.35: a chat invite link for someone not on Talyvor yet (POST /v1/chat/invites, POST
// /v1/chat/invites/{token}/use and the signed-out GET /v1/public/chat-invites/{token}), for the phone's encrypted chats
// (B68.28) and the sign-up page a link opens. Undocumented as B68.23's are.
func init() { undocumentedRoutes["B68.35"] = 3 }

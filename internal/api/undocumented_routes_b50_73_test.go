package api

// B50.73: a chat device opens a session with its own key (POST /v1/chat/devices/{deviceID}/session/challenge and
// POST …/{deviceID}/session), for the web's and the phone's encrypted chats only. Undocumented like the device routes
// (B68.21) it extends.
func init() { undocumentedRoutes["B50.73"] = 2 }

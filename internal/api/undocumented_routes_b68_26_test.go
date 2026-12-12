package api

// B68.26: a chat device's push token and its muted chats (PUT /v1/chat/devices/{deviceID}/push and
// PUT /v1/chat/devices/{deviceID}/muted), for the phone's encrypted chats (B68.28) only. Undocumented like the delivery
// service (B68.22) whose messages they push.
func init() { undocumentedRoutes["B68.26"] = 2 }

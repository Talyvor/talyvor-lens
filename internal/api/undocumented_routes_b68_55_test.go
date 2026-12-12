package api

// B68.55: the web as a linked chat device (POST /v1/chat/web-pairings, GET …/{pairingID}, POST …/{pairingID}/approve),
// for the web's and the phone's encrypted chats only. Undocumented like the device routes (B68.21) it extends.
func init() { undocumentedRoutes["B68.55"] = 3 }

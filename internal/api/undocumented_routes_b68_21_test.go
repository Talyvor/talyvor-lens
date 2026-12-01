package api

// B68.21: the chat device routes (POST and GET /v1/chat/devices, POST …/devices/challenge, …/devices/{deviceID}/revoke
// and …/devices/{deviceID}/key-packages) and the key directory (GET /v1/chat/people/{userID}/devices and POST
// …/people/{userID}/key-packages/claim), for the phone's encrypted chats (B68.28) only. Undocumented until the delivery
// service (B68.22) and the people routes (B68.23) complete the set the apps use.
func init() { undocumentedRoutes["B68.21"] = 7 }

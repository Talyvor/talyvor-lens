package api

// B68.22: the delivery service for encrypted chats (POST /v1/chat/groups, POST and GET /v1/chat/groups/{groupID}/messages
// and GET /v1/chat/devices/{deviceID}/welcomes), for the phone's encrypted chats (B68.28) only. Undocumented until the
// people routes (B68.23) complete the set the apps use.
func init() { undocumentedRoutes["B68.22"] = 4 }

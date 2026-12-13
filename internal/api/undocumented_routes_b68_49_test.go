package api

// B68.49: calls for a chat's member devices (POST /v1/chat/calls, POST /v1/chat/calls/{callID}/join, POST
// /v1/chat/calls/{callID}/end, GET /v1/chat/groups/{groupID}/calls and PUT /v1/chat/devices/{deviceID}/voip), for the
// phone's encrypted chats only. Undocumented as B68.22's delivery routes are.
func init() { undocumentedRoutes["B68.49"] = 5 }

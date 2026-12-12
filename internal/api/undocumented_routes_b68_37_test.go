package api

// B68.37: encrypted groups with admins (GET /v1/chat/groups/{groupID}, GET /v1/chat/groups/{groupID}/events, POST
// /v1/chat/groups/{groupID}/roles and PUT /v1/chat/groups/{groupID}/profile), for the phone's encrypted groups only.
// Undocumented as B68.22's delivery routes are.
func init() { undocumentedRoutes["B68.37"] = 4 }

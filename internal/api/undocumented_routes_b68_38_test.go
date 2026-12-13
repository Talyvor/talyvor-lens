package api

// B68.38: invite links for encrypted groups (POST, GET /v1/chat/groups/{groupID}/invites, DELETE
// /v1/chat/groups/{groupID}/invites/{inviteID}, GET /v1/chat/groups/{groupID}/join-requests, POST
// /v1/chat/groups/{groupID}/join-requests/{requestID}/decline, POST /v1/chat/invites/open and POST
// /v1/chat/invites/join), for the phone's encrypted groups only. Undocumented as B68.37's group routes are.
func init() { undocumentedRoutes["B68.38"] = 7 }

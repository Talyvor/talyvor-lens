package api

// B68.102: PUT /v1/chat/groups/{groupID}/agents/{agentID}, an admin sets who may ask one of a chat's agents — beside
// the other undocumented chat group routes.
func init() { undocumentedRoutes["B68.102"] = 1 }

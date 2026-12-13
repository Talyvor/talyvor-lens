package api

// B68.39: POST /v1/chat/groups/{groupID}/agents, an agent's owner making it ready to add to an encrypted group.
// Undocumented as the other chat delivery routes are (B68.22, B68.37, B68.38), until the apps publish them.
func init() { undocumentedRoutes["B68.39"] = 1 }

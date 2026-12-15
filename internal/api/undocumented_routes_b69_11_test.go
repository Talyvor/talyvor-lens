package api

// B69.11: POST, GET /v1/workspaces/{wsID}/plans/{planID}/pot, PUT …/pot/split and POST …/pot/cancel, and a group
// member's GET /v1/chat/groups/{groupID}/plans/{planID}/pot, POST …/pot/challenge and …/pot/pay: the plan's pot.
// Undocumented until the apps' group plan screens publish them, through the suite's BFF.
func init() { undocumentedRoutes["B69.11"] = 7 }

package api

// B69.10: POST and GET /v1/workspaces/{wsID}/plans/{planID}/groups, DELETE …/groups/{groupID}, POST and DELETE
// …/plans/{planID}/lock, and a member device's GET /v1/chat/groups/{groupID}/plans and …/plans/{planID}: a plan in a
// group and its lock. Undocumented until the apps' group plan screens publish them, through the suite's BFF.
func init() { undocumentedRoutes["B69.10"] = 7 }

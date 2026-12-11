package api

// B69.3: GET /v1/workspaces/{wsID}/plans, GET and PATCH …/plans/{planID}, PATCH and DELETE …/plans/{planID}/items/{itemID},
// and GET …/plans/{planID}/compare: an agent's plans and their items. Undocumented until the apps' plan screens publish
// them, through the suite's BFF.
func init() { undocumentedRoutes["B69.3"] = 6 }

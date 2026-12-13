package api

// B69.7: GET and POST /v1/workspaces/{wsID}/travellers, DELETE /v1/workspaces/{wsID}/travellers/{travellerID} and GET
// /v1/workspaces/{wsID}/traveller-sends: the travellers a workspace books for, masked, and who received them.
// Undocumented until the apps' traveller details screen publishes them, through the suite's BFF.
func init() { undocumentedRoutes["B69.7"] = 4 }

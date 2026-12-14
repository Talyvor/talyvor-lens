package api

// B69.48: POST /v1/workspaces/{wsID}/travellers/{travellerID}/show/challenge and POST …/travellers/{travellerID}/show:
// a traveller's details shown to the owner once a passkey or the phone's key signs for that traveller. Undocumented,
// as B69.7's traveller routes are, until the apps' traveller screens publish them through the suite's BFF.
func init() { undocumentedRoutes["B69.48"] = 2 }

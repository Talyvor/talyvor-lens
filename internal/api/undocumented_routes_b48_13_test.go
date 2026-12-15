package api

// B48.13: POST /v1/workspaces/{wsID}/agents/{agentID}/crypto-batches/challenge, POST …/crypto-batches and GET
// …/crypto-batches/{batchID} — a batch of USDC sends the owner signs once — undocumented until the app's batch screen
// settles their shape.
func init() { undocumentedRoutes["B48.13"] = 3 }

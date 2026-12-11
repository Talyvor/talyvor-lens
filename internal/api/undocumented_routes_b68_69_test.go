package api

// B68.69: POST /v1/rooms/{roomID}/payouts/challenge, the challenge a Room's payout is signed over — undocumented, as
// the payout it signs (B46.11) is.
func init() { undocumentedRoutes["B68.69"] = 1 }

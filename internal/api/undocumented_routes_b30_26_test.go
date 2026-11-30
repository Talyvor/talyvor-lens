package api

// B30.26: POST /v1/money/credits/bank and GET /v1/money/credits/bank/{id} — credits topped up by a payment from the
// customer's own bank — undocumented beside the other /v1/money routes.
func init() { undocumentedRoutes["B30.26"] = 2 }

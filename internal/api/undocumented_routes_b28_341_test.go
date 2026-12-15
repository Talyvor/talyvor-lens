package api

// B28.341: GET /v1/money/audit-log, the workspace's audit log as JSON or ?format=csv, beside the payment request's
// …/record, which is undocumented too.
func init() { undocumentedRoutes["B28.341"] = 1 }

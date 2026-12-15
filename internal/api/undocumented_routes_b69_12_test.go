package api

// B69.12: POST /v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/test-refund: in Sandbox, the test service
// refunds a booked item, and it goes back to the people who paid, in the same shares. Undocumented until the apps' plan
// screens publish it, through the suite's BFF.
func init() { undocumentedRoutes["B69.12"] = 1 }

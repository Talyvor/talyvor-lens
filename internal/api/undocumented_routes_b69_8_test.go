package api

// B69.8: GET /v1/workspaces/{wsID}/plans/{planID}/bookings and GET
// /v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/tickets/{ticketID}: a plan's booking codes and tickets, for
// its owner. Undocumented until the apps' booked plan screen publishes them, through the suite's BFF.
func init() { undocumentedRoutes["B69.8"] = 2 }

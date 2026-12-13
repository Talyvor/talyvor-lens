package api

// B68.40: POST and GET /v1/rooms/{roomID}/chat, a Room's encrypted group made by its owner's device and read by its
// people's apps. Undocumented like the delivery service's routes (B68.22) it rides on.
func init() { undocumentedRoutes["B68.40"] = 2 }

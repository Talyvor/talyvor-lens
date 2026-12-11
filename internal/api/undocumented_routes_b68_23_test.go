package api

// B68.23: people on Talyvor for encrypted chats (GET and PUT /v1/chat/me, POST /v1/chat/people/find, GET and POST
// /v1/chat/contacts, POST /v1/chat/contacts/{personID}/accept and /decline, POST /v1/chat/blocks and DELETE
// /v1/chat/blocks/{personID}), for the phone's encrypted chats (B68.28) only. Undocumented as B68.21's and B68.22's are.
func init() { undocumentedRoutes["B68.23"] = 9 }

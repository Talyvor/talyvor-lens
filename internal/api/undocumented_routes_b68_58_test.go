package api

// B68.58: Sign in with Talyvor, the person's routes (GET /v1/signin/requests/{requestID}, POST …/approve, POST
// …/refuse, GET /v1/signin/sites, DELETE /v1/signin/sites/{siteID}). The business owner's routes are mounted on a
// base path (as the connector's are) and the site-facing half is OpenID Connect under /signin, described by its own
// discovery document.
func init() { undocumentedRoutes["B68.58"] = 5 }

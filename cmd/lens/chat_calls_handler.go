package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/calls"
)

// B68.48 — whether calls in Talyvor Chat are on (internal/calls). For the person signed in, by their own session.
//
//	GET /v1/chat/calls   200 {"on": true, "url"} when the switch is on and the media server answers;
//	                     otherwise 200 {"on": false, "message": "Calls aren't on yet."}
func mountChatCallRoutes(r chi.Router, server calls.Server) {
	r.Get("/v1/chat/calls", chatPerson(func(w http.ResponseWriter, req *http.Request, _, _ string) {
		writeJSONOK(w, http.StatusOK, server.Status(req.Context()))
	}))
}

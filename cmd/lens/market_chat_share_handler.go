package main

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/market"
)

// B68.62 — SHARE AND HIRE AGENTS AND SKILLS IN A CHAT (internal/market/chat_shares.go).
//
//	POST /v1/workspaces/{wsID}/marketplace/shares             {listing_id}  a reference to put in a chat, and its card
//	GET  /v1/workspaces/{wsID}/marketplace/shares/{ref}       the card a reference draws, from Lens's record of the listing
//	POST /v1/workspaces/{wsID}/marketplace/shares/{ref}/use   hire from the card: the marketplace's use, exactly as /use
//
// A person or an agent's key of wsID shares; every chat member's app reads the card as its own workspace may see the
// listing, and a reference Lens never gave out answers 404. Reading a card runs, installs and pays nothing. Hiring
// from it is the use route's own code for the caller in wsID — an agent's key hires only as itself, under its owner's
// rules, and the tenant check keeps every key to its own workspace, so no one hires for another member.

func mountMarketChatShareRoutes(r chi.Router, store *market.Store, lens http.Handler, meter market.Meter, agents marketAgents) {
	writeErr := func(w http.ResponseWriter, err error) {
		switch {
		case errors.Is(err, market.ErrInvalid):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, market.ErrNotFound):
			writeJSONErr(w, http.StatusNotFound, "no such shared listing")
		default:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		}
	}
	r.Post("/v1/workspaces/{wsID}/marketplace/shares", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			ListingID string `json:"listing_id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || in.ListingID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"listing_id"}`)
			return
		}
		wsID := chi.URLParam(req, "wsID")
		agentID, person, err := marketCaller(req, agents, wsID)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if agentID != "" {
			person = "agent:" + agentID
		}
		card, err := store.ShareInChat(req.Context(), wsID, person, in.ListingID)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusCreated, card)
	})
	r.Get("/v1/workspaces/{wsID}/marketplace/shares/{ref}", func(w http.ResponseWriter, req *http.Request) {
		card, err := store.ChatCard(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "ref"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, card)
	})
	r.Post("/v1/workspaces/{wsID}/marketplace/shares/{ref}/use", func(w http.ResponseWriter, req *http.Request) {
		card, err := store.ChatCard(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "ref"))
		if err != nil {
			writeErr(w, err)
			return
		}
		serveMarketUse(w, req, store, lens, meter, agents, card.ListingID)
	})
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B68.55 — the web as a linked chat device, added by scanning with the phone (internal/economy/chat_web_pairing.go).
// For the person signed in, by their own session only: a pairing is theirs, and only their own phone links it.
//
//	POST /v1/chat/web-pairings                       the web: {"ciphersuite", "signature_key", "credential"} of the
//	                                                 fresh MLS keys it made, base64url — 201 the pairing, valid 2
//	                                                 minutes; the web shows its pairing_id and signature_key as a QR
//	                                                 code. A person with no device on a phone 409
//	GET  /v1/chat/web-pairings/{pairingID}           the web waiting on it, and the phone that scanned it: the device,
//	                                                 where it asked from, when, and waiting, linked (with device_id) or
//	                                                 expired; someone else's 404
//	POST /v1/chat/web-pairings/{pairingID}/approve   the phone: {"device_id", "signature"}, its chat device's MLS key
//	                                                 over economy.ChatWebLinkMessage — 201 the web's new device; used or
//	                                                 expired 410; not signed by one of the person's phone devices 403
//
// The web is listed with the person's devices (GET /v1/chat/devices, kind "web") and removed like any other device.
// Logs counts only, never a key.

type chatWebPairingBank interface {
	CreateChatWebPairing(ctx context.Context, workspaceID, userID string, in economy.ChatWebPairingRequest) (economy.ChatWebPairing, error)
	GetChatWebPairing(ctx context.Context, userID, pairingID string) (economy.ChatWebPairing, error)
	ApproveChatWebPairing(ctx context.Context, userID, pairingID string, approval economy.ChatDeviceApproval) (economy.ChatDevice, int64, error)
}

func writeChatWebPairingErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatWebPairingNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatWebPairingGone):
		writeJSONErr(w, http.StatusGone, err.Error())
	case errors.Is(err, economy.ErrChatWebNeedsPhone):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writeChatDeviceErr(w, err)
	}
}

// browserDevice names the browser and computer a User-Agent says it is, as "Mac, Safari"; "" when it names neither.
func browserDevice(ua string) string {
	pick := func(names [][2]string) string {
		for _, n := range names {
			if strings.Contains(ua, n[0]) {
				return n[1]
			}
		}
		return ""
	}
	computer := pick([][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"CrOS", "Chromebook"},
		{"Macintosh", "Mac"}, {"Windows", "Windows"}, {"Linux", "Linux"}})
	browser := pick([][2]string{{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"},
		{"CriOS/", "Chrome"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}})
	switch {
	case computer != "" && browser != "":
		return computer + ", " + browser
	case computer != "":
		return computer
	}
	return browser
}

func mountChatWebPairingRoutes(r chi.Router, bank chatWebPairingBank) {
	r.Post("/v1/chat/web-pairings", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			CipherSuite  uint16 `json:"ciphersuite"`
			SignatureKey string `json:"signature_key"`
			Credential   string `json:"credential"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<10)).Decode(&in)
		key, err1 := passkey.Decode64(in.SignatureKey)
		cred, err2 := passkey.Decode64(in.Credential)
		if err != nil || err1 != nil || err2 != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"ciphersuite", "signature_key", "credential"}, base64url`)
			return
		}
		p, err := bank.CreateChatWebPairing(req.Context(), ws, user, economy.ChatWebPairingRequest{CipherSuite: in.CipherSuite,
			SignatureKey: key, Credential: cred, Device: browserDevice(req.UserAgent()), Where: clientIP(req)})
		if err != nil {
			slog.Info("chat web pairing: refused", "workspace_id", ws, "status", "refused")
			writeChatWebPairingErr(w, err)
			return
		}
		slog.Info("chat web pairing: asked", "workspace_id", ws)
		writeJSONOK(w, http.StatusCreated, p)
	}))
	r.Get("/v1/chat/web-pairings/{pairingID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		p, err := bank.GetChatWebPairing(req.Context(), user, chi.URLParam(req, "pairingID"))
		if err != nil {
			writeChatWebPairingErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, p)
	}))
	r.Post("/v1/chat/web-pairings/{pairingID}/approve", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in economy.ChatDeviceApproval
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil || in.DeviceID == "" || in.Signature == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "signature"}, base64url`)
			return
		}
		d, version, err := bank.ApproveChatWebPairing(req.Context(), user, chi.URLParam(req, "pairingID"), in)
		if err != nil {
			slog.Info("chat web pairing: link refused", "workspace_id", ws, "status", "refused")
			writeChatWebPairingErr(w, err)
			return
		}
		slog.Info("chat web pairing: linked", "workspace_id", ws, "device_id", d.ID, "version", version)
		writeJSONOK(w, http.StatusCreated, map[string]any{"device": d, "version": version})
	}))
}

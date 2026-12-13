package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B68.21 — devices and the key directory for encrypted chats (internal/economy/chat_devices.go). For the person
// signed in, by their own session only: the person and the workspace come from it, never from the path or the body.
//
//	POST /v1/chat/devices/challenge                  {"signature_key"}: the challenge adding that device is signed
//	                                                  over, whether it is the person's first, and who may approve it
//	POST /v1/chat/devices                            {"name", "ciphersuite", "signature_key", "credential", "challenge",
//	                                                  "assertion" (the first: the workspace's passkey or phone key) or
//	                                                  "approval": {"device_id", "signature"} (every later one: one of
//	                                                  the person's live devices, its MLS key over
//	                                                  economy.ChatDeviceApprovalMessage)}, base64url — 201
//	GET  /v1/chat/devices                            the person's devices, revoked ones included, and the list version
//	POST /v1/chat/devices/{deviceID}/revoke          revoked at once, unsigned
//	POST /v1/chat/devices/{deviceID}/session/challenge
//	                                                  B50.73: the challenge that device signs to open a session
//	POST /v1/chat/devices/{deviceID}/session          {"challenge", "signature"}: the device's MLS key over
//	                                                  economy.ChatDeviceSessionMessage — 201 {"token", "expires_at"};
//	                                                  every call naming the device sends the token in
//	                                                  Chat-Device-Token, or is refused 403
//	POST /v1/chat/devices/{deviceID}/key-packages    {"key_packages": [base64url, …]}: MLS key packages signed by that
//	                                                  device's key, each framed as an MLSMessage (RFC 9420 section 6)
//	                                                  and handed out as sent; at most 100 held
//	GET  /v1/chat/people/{userID}/devices            someone's live devices and their list version
//	POST /v1/chat/people/{userID}/key-packages/claim the same with one key package per device; a one-time package is
//	                                                  handed out once. POST, not GET: a claim uses a package up
//
// The two people routes answer only for a person the caller may chat with (404 otherwise, as for nobody) and are
// rate limited per caller (429); the session routes count against the device's delivery limit. An API key, an agent or a role session gets 403. Logs counts only, never a key.

type chatDevicesBank interface {
	ChatDeviceChallenge(ctx context.Context, workspaceID, userID string, signatureKey []byte) (economy.ChatDeviceChallenge, error)
	RegisterChatDevice(ctx context.Context, workspaceID, userID string, in economy.ChatDeviceRegistration) (economy.ChatDevice, int64, error)
	ListChatDevices(ctx context.Context, userID string) (economy.ChatDeviceList, error)
	RevokeChatDevice(ctx context.Context, userID, deviceID string) (economy.ChatDeviceList, error)
	UploadChatKeyPackages(ctx context.Context, userID, deviceID string, packages [][]byte) (int, error)
	ChatDeviceSessionChallenge(ctx context.Context, workspaceID, userID, deviceID string) (string, error)
	OpenChatDeviceSession(ctx context.Context, workspaceID, userID, deviceID, challenge string, signature []byte) (economy.ChatDeviceSession, error)
	ChatDirectory(ctx context.Context, workspaceID, caller, target string, claim bool) (economy.ChatDirectoryEntry, error)
}

// chatPerson admits the person signed in with their own session, and hands next their workspace and user id.
func chatPerson(next func(w http.ResponseWriter, req *http.Request, workspaceID, userID string)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actx := auth.GetAuthContext(req.Context())
		if actx == nil || actx.AuthMethod != auth.MethodJWT || actx.UserID == "" || actx.Role != "" || actx.WorkspaceID == "" {
			writeJSONErr(w, http.StatusForbidden, "chat devices are the person's own: sign in to add, list or revoke them")
			return
		}
		// B50.73: the device session token the call sent, for the routes that name a device to check.
		req = req.WithContext(economy.WithChatDeviceToken(req.Context(), req.Header.Get(economy.ChatDeviceTokenHeader)))
		next(w, req, actx.WorkspaceID, actx.UserID)
	}
}

// writeChatDeviceSessionErr answers a device session route's err; past the device's delivery limit 429.
func writeChatDeviceSessionErr(w http.ResponseWriter, err error) {
	if errors.Is(err, economy.ErrChatDeliveryBusy) {
		writeChatDeliveryErr(w, err)
		return
	}
	writeChatDeviceErr(w, err)
}

func writeChatDeviceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatDeviceInvalid):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrChatDeviceApproval), errors.Is(err, economy.ErrChatFirstDeviceKey), errors.Is(err, passkey.ErrInvalid),
		errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, economy.ErrLockedDown):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatDeviceNotFound), errors.Is(err, economy.ErrChatPersonNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatDeviceTaken), errors.Is(err, economy.ErrChatKeyPackagesFull):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatDirectoryBusy):
		w.Header().Set("Retry-After", "60")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

func mountChatDeviceRoutes(r chi.Router, bank chatDevicesBank) {
	r.Post("/v1/chat/devices/challenge", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			SignatureKey string `json:"signature_key"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		key, err := passkey.Decode64(in.SignatureKey)
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"signature_key"}, base64url`)
			return
		}
		c, err := bank.ChatDeviceChallenge(req.Context(), ws, user, key)
		if err != nil {
			writeChatDeviceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, c)
	}))
	r.Post("/v1/chat/devices", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			Name         string                      `json:"name"`
			CipherSuite  uint16                      `json:"ciphersuite"`
			SignatureKey string                      `json:"signature_key"`
			Credential   string                      `json:"credential"`
			Challenge    string                      `json:"challenge"`
			Assertion    *passkey.Assertion          `json:"assertion"`
			Approval     *economy.ChatDeviceApproval `json:"approval"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in)
		key, err1 := passkey.Decode64(in.SignatureKey)
		cred, err2 := passkey.Decode64(in.Credential)
		if err != nil || err1 != nil || err2 != nil || in.Challenge == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"name", "ciphersuite", "signature_key", "credential", "challenge", and "assertion" or "approval"}, base64url`)
			return
		}
		d, version, err := bank.RegisterChatDevice(req.Context(), ws, user, economy.ChatDeviceRegistration{Name: in.Name, CipherSuite: in.CipherSuite,
			SignatureKey: key, Credential: cred, Challenge: in.Challenge, Assertion: in.Assertion, Approval: in.Approval})
		if err != nil {
			slog.Info("chat devices: add refused", "workspace_id", ws, "status", "refused")
			writeChatDeviceErr(w, err)
			return
		}
		slog.Info("chat devices: added", "workspace_id", ws, "device_id", d.ID, "approved_with", d.ApprovedWith, "version", version)
		writeJSONOK(w, http.StatusCreated, map[string]any{"device": d, "version": version})
	}))
	r.Get("/v1/chat/devices", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		list, err := bank.ListChatDevices(req.Context(), user)
		if err != nil {
			writeChatDeviceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, list)
	}))
	r.Post("/v1/chat/devices/{deviceID}/revoke", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		list, err := bank.RevokeChatDevice(req.Context(), user, chi.URLParam(req, "deviceID"))
		if err != nil {
			writeChatDeviceErr(w, err)
			return
		}
		slog.Info("chat devices: revoked", "workspace_id", ws, "device_id", chi.URLParam(req, "deviceID"), "version", list.Version)
		writeJSONOK(w, http.StatusOK, list)
	}))
	r.Post("/v1/chat/devices/{deviceID}/session/challenge", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		challenge, err := bank.ChatDeviceSessionChallenge(req.Context(), ws, user, chi.URLParam(req, "deviceID"))
		if err != nil {
			writeChatDeviceSessionErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]string{"challenge": challenge})
	}))
	r.Post("/v1/chat/devices/{deviceID}/session", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			Challenge string `json:"challenge"`
			Signature string `json:"signature"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		sig, err1 := passkey.Decode64(in.Signature)
		if err != nil || err1 != nil || in.Challenge == "" || len(sig) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"challenge", "signature"}, the signature base64url`)
			return
		}
		session, err := bank.OpenChatDeviceSession(req.Context(), ws, user, chi.URLParam(req, "deviceID"), in.Challenge, sig)
		if err != nil {
			writeChatDeviceSessionErr(w, err)
			return
		}
		slog.Info("chat devices: session opened", "workspace_id", ws)
		writeJSONOK(w, http.StatusCreated, session)
	}))
	r.Post("/v1/chat/devices/{deviceID}/key-packages", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			KeyPackages []string `json:"key_packages"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 2<<20)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"key_packages": [base64url, …]}`)
			return
		}
		packages := make([][]byte, len(in.KeyPackages))
		for i, s := range in.KeyPackages {
			b, err := passkey.Decode64(s)
			if err != nil {
				writeJSONErr(w, http.StatusBadRequest, "key_packages must each be base64url")
				return
			}
			packages[i] = b
		}
		held, err := bank.UploadChatKeyPackages(req.Context(), user, chi.URLParam(req, "deviceID"), packages)
		if err != nil {
			writeChatDeviceErr(w, err)
			return
		}
		slog.Info("chat devices: key packages kept", "workspace_id", ws, "device_id", chi.URLParam(req, "deviceID"),
			"uploaded", len(packages), "held", held)
		writeJSONOK(w, http.StatusOK, map[string]any{"held": held})
	}))
	directory := func(claim bool) http.HandlerFunc {
		return chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
			e, err := bank.ChatDirectory(req.Context(), ws, user, chi.URLParam(req, "userID"), claim)
			if err != nil {
				writeChatDeviceErr(w, err)
				return
			}
			handed := 0
			for _, d := range e.Devices {
				if d.KeyPackage != "" {
					handed++
				}
			}
			slog.Info("chat directory: read", "workspace_id", ws, "claim", claim, "devices", len(e.Devices), "key_packages", handed)
			writeJSONOK(w, http.StatusOK, e)
		})
	}
	r.Get("/v1/chat/people/{userID}/devices", directory(false))
	r.Post("/v1/chat/people/{userID}/key-packages/claim", directory(true))
}

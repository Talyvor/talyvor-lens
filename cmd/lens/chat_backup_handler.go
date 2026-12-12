package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
)

// B68.25 — the encrypted key backup store (internal/economy/chat_backup.go): one sealed backup per person of their chat
// keys and history, which Lens cannot open. For the person signed in, by their own session only, from one of their
// own live chat devices (B68.21), named in the call. Every answer carries the latest version in Chat-Backup-Version.
//
//	PUT    /v1/chat/backup?device_id=&base_version=   the sealed bytes as the body, up to 24 MB, written over
//	                                                  base_version (0: none yet) — 200 {"version"}; when another
//	                                                  device wrote first 409; past 24 MB 413
//	GET    /v1/chat/backup?device_id=                 the sealed bytes; none 404
//	DELETE /v1/chat/backup?device_id=                 removes them — 200 {"version"}; none 404
//
// A linked computer (B68.55) gets 403: only a phone restores the backup. Past the device's rate limit 429. Logs count only: never the sealed bytes.

type chatBackupBank interface {
	PutChatBackup(ctx context.Context, workspaceID, userID, deviceID string, base int64, sealed []byte) (int64, error)
	GetChatBackup(ctx context.Context, userID, deviceID string) (economy.ChatBackup, error)
	DeleteChatBackup(ctx context.Context, userID, deviceID string) (int64, error)
}

const chatBackupVersionHeader = "Chat-Backup-Version"

func writeChatBackupErr(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, economy.ErrChatBackupTooLarge), errors.As(err, &tooBig):
		writeJSONErr(w, http.StatusRequestEntityTooLarge, economy.ErrChatBackupTooLarge.Error())
	case errors.Is(err, economy.ErrChatBackupStale):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatBackupNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatWebDeviceBackup):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	default:
		writeChatDeliveryErr(w, err)
	}
}

func mountChatBackupRoutes(r chi.Router, bank chatBackupBank) {
	r.Put("/v1/chat/backup", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		device := req.URL.Query().Get("device_id")
		base, err := strconv.ParseInt(req.URL.Query().Get("base_version"), 10, 64)
		if device == "" || err != nil {
			writeJSONErr(w, http.StatusBadRequest, "write with ?device_id=&base_version= and the sealed backup as the body")
			return
		}
		if req.ContentLength > economy.ChatBackupMaxBytes {
			writeChatBackupErr(w, economy.ErrChatBackupTooLarge)
			return
		}
		sealed, err := io.ReadAll(http.MaxBytesReader(w, req.Body, economy.ChatBackupMaxBytes))
		if err != nil {
			writeChatBackupErr(w, err)
			return
		}
		v, err := bank.PutChatBackup(req.Context(), ws, user, device, base, sealed)
		if v > 0 {
			w.Header().Set(chatBackupVersionHeader, strconv.FormatInt(v, 10))
		}
		if err != nil {
			slog.Info("chat backup: write refused", "status", "refused")
			writeChatBackupErr(w, err)
			return
		}
		slog.Info("chat backup: stored", "bytes", len(sealed))
		writeJSONOK(w, http.StatusOK, map[string]int64{"version": v})
	}))
	r.Get("/v1/chat/backup", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device := req.URL.Query().Get("device_id")
		if device == "" {
			writeJSONErr(w, http.StatusBadRequest, "read with ?device_id=")
			return
		}
		b, err := bank.GetChatBackup(req.Context(), user, device)
		if b.Version > 0 {
			w.Header().Set(chatBackupVersionHeader, strconv.FormatInt(b.Version, 10))
		}
		if err != nil {
			writeChatBackupErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(b.Sealed)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b.Sealed)
		slog.Info("chat backup: read", "bytes", len(b.Sealed))
	}))
	r.Delete("/v1/chat/backup", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device := req.URL.Query().Get("device_id")
		if device == "" {
			writeJSONErr(w, http.StatusBadRequest, "delete with ?device_id=")
			return
		}
		v, err := bank.DeleteChatBackup(req.Context(), user, device)
		if v > 0 {
			w.Header().Set(chatBackupVersionHeader, strconv.FormatInt(v, 10))
		}
		if err != nil {
			writeChatBackupErr(w, err)
			return
		}
		slog.Info("chat backup: deleted")
		writeJSONOK(w, http.StatusOK, map[string]int64{"version": v})
	}))
}

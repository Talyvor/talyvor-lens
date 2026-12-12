package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
)

// B68.24 — the encrypted media store (internal/economy/chat_media.go): photos, files and voice notes for encrypted
// chats, as ciphertext Lens cannot open. For the person signed in, by their own session only, from one of their own
// live chat devices (B68.21), named in the call.
//
//	POST /v1/chat/media?device_id=               the ciphertext as the body, up to 100 MB — 201 {"id", "token",
//	                                             "bytes"}; past 100 MB 413; past the person's storage 409
//	GET  /v1/chat/media/{mediaID}?device_id=     with the token in the Chat-Media-Token header: the ciphertext. Only a
//	                                             device that was a member of a group for a message naming the media
//	                                             (POST /v1/chat/groups/{groupID}/messages "media"), or that uploaded
//	                                             it; any other 403. No such media, a wrong token or past 30 days 404
//
// Past the device's rate limit 429. Logs count only: never a ciphertext, an id or who sent what to whom.

// chatMediaMaxDuration bounds one upload or fetch. 100 MB over a phone's network outlives the server's 30 s read and
// write timeouts and the router's 60 s one, so each call lifts them to this, as a streamed answer does (B28.79).
const chatMediaMaxDuration = 10 * time.Minute

// chatMediaContext lifts the connection's deadlines for one upload or fetch and answers its context: the request's,
// without the router's 60 s deadline, ending at chatMediaMaxDuration.
func chatMediaContext(w http.ResponseWriter, req *http.Request) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(chatMediaMaxDuration)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	return context.WithDeadline(context.WithoutCancel(req.Context()), deadline)
}

type chatMediaBank interface {
	UploadChatMedia(ctx context.Context, userID, deviceID string, body io.Reader, declared int64) (economy.ChatMediaUploaded, error)
	FetchChatMedia(ctx context.Context, userID, deviceID, id, token string, begin func(bytes int64) io.Writer) error
}

func writeChatMediaErr(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, economy.ErrChatMediaTooLarge), errors.As(err, &tooBig):
		writeJSONErr(w, http.StatusRequestEntityTooLarge, economy.ErrChatMediaTooLarge.Error())
	case errors.Is(err, economy.ErrChatMediaStorageFull):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatMediaNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	default:
		writeChatDeliveryErr(w, err)
	}
}

func mountChatMediaRoutes(r chi.Router, bank chatMediaBank) {
	r.Post("/v1/chat/media", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device := req.URL.Query().Get("device_id")
		if device == "" {
			writeJSONErr(w, http.StatusBadRequest, "upload with ?device_id= and the ciphertext as the body")
			return
		}
		ctx, cancel := chatMediaContext(w, req)
		defer cancel()
		up, err := bank.UploadChatMedia(ctx, user, device, http.MaxBytesReader(w, req.Body, economy.ChatMediaMaxBytes), req.ContentLength)
		if err != nil {
			slog.Info("chat media: upload refused", "status", "refused")
			writeChatMediaErr(w, err)
			return
		}
		slog.Info("chat media: stored", "bytes", up.Bytes)
		writeJSONOK(w, http.StatusCreated, up)
	}))
	r.Get("/v1/chat/media/{mediaID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device, token := req.URL.Query().Get("device_id"), req.Header.Get("Chat-Media-Token")
		if device == "" || token == "" {
			writeJSONErr(w, http.StatusBadRequest, "fetch with ?device_id= and the media's token in the Chat-Media-Token header")
			return
		}
		ctx, cancel := chatMediaContext(w, req)
		defer cancel()
		started := false
		err := bank.FetchChatMedia(ctx, user, device, chi.URLParam(req, "mediaID"), token, func(bytes int64) io.Writer {
			started = true
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.FormatInt(bytes, 10))
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			return w
		})
		if err != nil {
			if !started {
				writeChatMediaErr(w, err)
			}
			slog.Info("chat media: fetch refused", "status", "refused", "started", started)
			return
		}
		slog.Info("chat media: fetched")
	}))
}

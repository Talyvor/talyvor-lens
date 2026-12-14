package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
)

// B69.48 on real Postgres — the owner sees one traveller's details only once a passkey or the phone's key signs a
// challenge naming that traveller. Before the workspace has a key there is nothing to sign (409); unsigned, signed for
// another traveller, badly signed or replayed is 403 with no detail in the answer; an agent's key is 403 and another
// workspace finds no such traveller. Signed, the details come back once, no-store. No log line prints a detail.
func TestB6948_TravellerShownOnlyOnceAPasskeySignsForThem(t *testing.T) {
	logs := &lockedLog{}
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b6948"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetDeviceKeys(devicekey.Verifier{AllowTest: true})
	kek := make([]byte, envelope.KEKLen)
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountDeviceKeyRoutes(authed, store)
		mountTravellerRoutes(authed, store)
	})
	juno, err := store.CreateAgent(ctx, ws, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b6948-juno"); err != nil {
		t.Fatal(err)
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b6948-juno", Scopes: []string{auth.ScopeKeys}}
	other := &auth.AuthContext{WorkspaceID: "ws-b6948-other", AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	holdsNone := func(what, text string) {
		t.Helper()
		for _, s := range b697Secrets {
			if strings.Contains(strings.ToLower(text), strings.ToLower(s)) {
				t.Fatalf("%s holds the detail %q: %s", what, s, text)
			}
		}
	}
	keep := func(body string) string {
		t.Helper()
		w := call(owner, "/v1/workspaces/"+ws+"/travellers", body)
		var kept economy.Traveller
		if err := json.Unmarshal(w.Body.Bytes(), &kept); w.Code != http.StatusCreated || err != nil {
			t.Fatalf("keeping a traveller = %d %s", w.Code, w.Body)
		}
		return kept.ID
	}
	junoID := keep(`{"given_names":"Juno Ada","surname":"Marchetti-Lind","date_of_birth":"1991-03-17","nationality":"mda",
		"passport_number":"XK 4821 3742","passport_expiry":"2031-08-30","loyalty":[{"programme":"Sky Club","number":"SKY-7731904"}]}`)
	boID := keep(`{"given_names":"Bo","surname":"Okafor","date_of_birth":"1988-11-02","nationality":"GBR",
		"passport_number":"GB5550123","passport_expiry":"2030-01-15"}`)
	show := func(id string) string { return "/v1/workspaces/" + ws + "/travellers/" + id + "/show" }

	// No key yet: nothing can sign, so there is no challenge, and an unsigned show opens nothing.
	if w := call(owner, show(junoID)+"/challenge", ""); w.Code != http.StatusConflict {
		t.Fatalf("a challenge with no key = %d %s, want 409", w.Code, w.Body)
	}
	if w := call(owner, show(junoID), `{}`); w.Code != http.StatusForbidden {
		t.Fatalf("an unsigned show with no key = %d %s, want 403", w.Code, w.Body)
	}

	// The owner's phone holds a device key from here on.
	b64 := base64.RawURLEncoding.EncodeToString
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	sign := func(challenge string) string {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return b64(sig)
	}
	var ch map[string]any
	_ = json.Unmarshal(call(owner, "/v1/money/devices/challenge", "").Body.Bytes(), &ch)
	regChallenge, _ := ch["challenge"].(string)
	w := call(owner, "/v1/money/devices", jsonOf(map[string]string{"platform": "test", "name": "Ada's phone",
		"public_key": b64(spki), "challenge": regChallenge, "signature": sign(regChallenge), "attestation": ""}))
	var dev map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &dev); w.Code != http.StatusCreated || err != nil {
		t.Fatalf("register device = %d %s", w.Code, w.Body)
	}
	challengeFor := func(id string) string {
		t.Helper()
		w := call(owner, show(id)+"/challenge", "")
		var c map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &c); w.Code != http.StatusOK || err != nil || c["challenge"] == "" {
			t.Fatalf("show challenge for %s = %d %s", id, w.Code, w.Body)
		}
		return c["challenge"].(string)
	}
	signedBy := func(challenge, signature string) string {
		return `{"assertion":` + jsonOf(map[string]string{"device_id": dev["id"].(string), "challenge": challenge, "signature": signature}) + `}`
	}

	// Only the owner, signed in: Juno's own key is 403 on both routes; another workspace is refused Ada's path and
	// finds no Juno through its own.
	for _, p := range []string{show(junoID) + "/challenge", show(junoID)} {
		if w := call(junoKey, p, `{}`); w.Code != http.StatusForbidden {
			t.Fatalf("Juno's key POST %s = %d %s, want 403", p, w.Code, w.Body)
		}
		if w := call(other, p, `{}`); w.Code != http.StatusForbidden {
			t.Fatalf("another workspace POST %s = %d %s, want 403", p, w.Code, w.Body)
		}
	}
	if w := call(other, "/v1/workspaces/ws-b6948-other/travellers/"+junoID+"/show/challenge", ""); w.Code != http.StatusNotFound {
		t.Fatalf("another workspace's challenge for Juno through its own path = %d %s, want 404", w.Code, w.Body)
	}

	// Unsigned, signed over Bo's challenge, or signed badly: 403 and no detail.
	boChallenge := challengeFor(boID)
	junoChallenge := challengeFor(junoID)
	for name, body := range map[string]string{
		"unsigned":                        `{}`,
		"signed over Bo's challenge":      signedBy(boChallenge, sign(boChallenge)),
		"signed over another text":        signedBy(junoChallenge, sign(boChallenge)),
		"an assertion of no key it holds": `{"assertion":{"device_id":"dev_nobody","challenge":"` + junoChallenge + `","signature":"` + sign(junoChallenge) + `"}}`,
	} {
		w := call(owner, show(junoID), body)
		if w.Code != http.StatusForbidden {
			t.Fatalf("showing Juno %s = %d %s, want 403", name, w.Code, w.Body)
		}
		holdsNone("showing Juno "+name, w.Body.String())
	}

	// Signed for Juno: Juno's details, once, never stored by the browser.
	signed := signedBy(junoChallenge, sign(junoChallenge))
	w = call(owner, show(junoID), signed)
	if w.Code != http.StatusOK {
		t.Fatalf("showing Juno signed = %d %s, want 200", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var shown struct {
		TravellerID string `json:"traveller_id"`
		Details     struct {
			GivenNames     string `json:"given_names"`
			Surname        string `json:"surname"`
			PassportNumber string `json:"passport_number"`
			Loyalty        []struct {
				Number string `json:"number"`
			} `json:"loyalty"`
		} `json:"details"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &shown); err != nil || shown.TravellerID != junoID || shown.Details.GivenNames != "Juno Ada" ||
		shown.Details.Surname != "Marchetti-Lind" || shown.Details.PassportNumber != "XK48213742" ||
		len(shown.Details.Loyalty) != 1 || shown.Details.Loyalty[0].Number != "SKY-7731904" {
		t.Fatalf("Juno shown = %s (%v)", w.Body, err)
	}
	if strings.Contains(w.Body.String(), "GB5550123") {
		t.Fatalf("showing Juno holds Bo's passport: %s", w.Body)
	}

	// The same assertion again is refused: one signature shows the traveller once.
	if w := call(owner, show(junoID), signed); w.Code != http.StatusForbidden {
		t.Fatalf("a replayed assertion = %d %s, want 403", w.Code, w.Body)
	}
	holdsNone("the log", logs.String())
	if !strings.Contains(logs.String(), junoID) {
		t.Fatalf("the log names no showing of %s: %s", junoID, logs.String())
	}
}

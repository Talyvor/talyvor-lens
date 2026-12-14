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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
)

// B69.1 — services an agent can hold. Mounted behind workspaceIsolationMiddleware as main.go mounts it. Once the
// workspace has a device key, connecting is signed over a challenge naming the agent, the service, the abilities and
// the limit; widening without that signature is refused and changes nothing; narrowing and disconnecting apply at
// once. An agent's own key reads only its own services and connects nothing; another workspace finds no such agent.
// Change and cancel can be neither granted nor used until they open (search and, since B69.6, book can); a service with no door yet connects to nothing and keeps one
// "Tell me when" row per workspace. An agent's suggestion is a card in its thread drawn from Lens's list.
func TestB691_ServicesAnAgentCanHold(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const wsA, wsB = "ws-b691-a", "ws-b691-b"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetDeviceKeys(devicekey.Verifier{AllowTest: true})
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountDeviceKeyRoutes(authed, store)
		mountAgentServiceRoutes(authed, store)
	})
	juno, err := store.CreateAgent(ctx, wsA, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	milo, err := store.CreateAgent(ctx, wsA, "Milo", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, wsA, juno.ID, "key-b691-juno"); err != nil {
		t.Fatal(err)
	}
	ownerA := &auth.AuthContext{WorkspaceID: wsA, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	ownerB := &auth.AuthContext{WorkspaceID: wsB, AuthMethod: auth.MethodJWT, UserID: "user-bea", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: wsA, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b691-juno"}
	call := func(who *auth.AuthContext, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	// held is Juno's sandbox connection in force, as the table has it: "" when none.
	held := func(agentID string) string {
		t.Helper()
		var got string
		_ = pool.QueryRow(ctx, `SELECT array_to_string(abilities, '+') || ' ' || limit_minor || ' ' || currency FROM agent_services
			WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = 'sandbox' AND revoked_at IS NULL`, wsA, agentID).Scan(&got)
		return got
	}
	onA := "/v1/workspaces/" + wsA + "/agents/" + juno.ID + "/services"
	onB := "/v1/workspaces/" + wsB + "/agents/" + juno.ID + "/services"

	// The list: the Sandbox test service open, the known doors not yet.
	code, list := call(ownerA, http.MethodGet, "/v1/workspaces/"+wsA+"/services", "")
	if code != http.StatusOK {
		t.Fatalf("the list = %d %v", code, list)
	}
	status := map[string]string{}
	for _, s := range list["services"].([]any) {
		m := s.(map[string]any)
		status[m["id"].(string)] = m["status"].(string)
	}
	if status["sandbox"] != "live" || status["duffel"] != "not_yet" || status["ticketmaster"] != "not_yet" {
		t.Fatalf("the list's statuses = %v, want sandbox live and duffel, ticketmaster not_yet", status)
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
	_, ch := call(ownerA, http.MethodPost, "/v1/money/devices/challenge", "")
	regChallenge, _ := ch["challenge"].(string)
	code, dev := call(ownerA, http.MethodPost, "/v1/money/devices", jsonOf(map[string]string{"platform": "test", "name": "Ada's phone",
		"public_key": b64(spki), "challenge": regChallenge, "signature": sign(regChallenge), "attestation": ""}))
	if code != http.StatusCreated {
		t.Fatalf("register device = %d %v", code, dev)
	}
	grant := func(limit string) string {
		return `{"abilities":["search"],"limit_minor":` + limit + `,"currency":"EUR"}`
	}
	signed := func(over, set string) string {
		t.Helper()
		code, c := call(ownerA, http.MethodPost, onA+"/sandbox/challenge", grant(over))
		if code != http.StatusOK || c["widens"] != true {
			t.Fatalf("challenge for %s = %d %v, want 200 and widens", over, code, c)
		}
		challenge := c["challenge"].(string)
		return `{"abilities":["search"],"limit_minor":` + set + `,"currency":"EUR","assertion":` +
			jsonOf(map[string]string{"device_id": dev["id"].(string), "challenge": challenge, "signature": sign(challenge)}) + `}`
	}

	// A signed connect; unsigned, it is refused and nothing is connected.
	if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", grant("60000")); code != http.StatusForbidden || held(juno.ID) != "" {
		t.Fatalf("an unsigned connect = %d %v, held %q; want 403 and none", code, out, held(juno.ID))
	}
	if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", signed("60000", "60000")); code != http.StatusOK || held(juno.ID) != "search 60000 EUR" {
		t.Fatalf("a signed connect = %d %v, held %q; want 200 and search 60000 EUR", code, out, held(juno.ID))
	}

	// A widen without a signature, or signed over another limit, is 403 with nothing changed.
	for name, body := range map[string]string{
		"a higher limit, unsigned":                  grant("90000"),
		"a higher limit, signed over another limit": signed("120000", "90000"),
		"another currency, unsigned":                `{"abilities":["search"],"limit_minor":60000,"currency":"GBP"}`,
	} {
		if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", body); code != http.StatusForbidden || held(juno.ID) != "search 60000 EUR" {
			t.Fatalf("%s = %d %v, held %q; want 403 and search 60000 EUR kept", name, code, out, held(juno.ID))
		}
	}
	if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", signed("90000", "90000")); code != http.StatusOK || held(juno.ID) != "search 90000 EUR" {
		t.Fatalf("a higher limit, signed = %d %v, held %q", code, out, held(juno.ID))
	}

	// A narrow applies at once, unsigned.
	if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", grant("24000")); code != http.StatusOK || held(juno.ID) != "search 24000 EUR" {
		t.Fatalf("a narrow = %d %v, held %q; want 200 at once", code, out, held(juno.ID))
	}

	// Change is refused until it opens (B69.6 opened book): neither granted nor used. Search is used only where it was given.
	if code, out := call(ownerA, http.MethodPut, onA+"/sandbox", `{"abilities":["search","change"],"limit_minor":24000,"currency":"EUR"}`); code != http.StatusConflict ||
		!strings.HasPrefix(out["error"].(string), "Not yet") || held(juno.ID) != "search 24000 EUR" {
		t.Fatalf("granting change = %d %v, held %q; want 409 Not yet and nothing changed", code, out, held(juno.ID))
	}
	if _, err := store.AuthorizeServiceCall(ctx, wsA, juno.ID, "sandbox", economy.ServiceChange); !errors.Is(err, economy.ErrServiceNotYet) {
		t.Fatalf("a change call = %v, want ErrServiceNotYet", err)
	}
	if c, err := store.AuthorizeServiceCall(ctx, wsA, juno.ID, "sandbox", economy.ServiceSearch); err != nil || c.LimitMinor != 24000 {
		t.Fatalf("Juno's search call = %+v %v, want its connection", c, err)
	}
	if _, err := store.AuthorizeServiceCall(ctx, wsA, milo.ID, "sandbox", economy.ServiceSearch); !errors.Is(err, economy.ErrServiceNotGranted) {
		t.Fatalf("Milo's search call, never given the service = %v, want ErrServiceNotGranted", err)
	}

	// An agent's key sees only its own, and connects nothing.
	if code, out := call(junoKey, http.MethodGet, onA, ""); code != http.StatusOK || len(out["services"].([]any)) != 1 {
		t.Fatalf("Juno's key reads its own services = %d %v, want 200 and one", code, out)
	}
	if code, out := call(junoKey, http.MethodGet, "/v1/workspaces/"+wsA+"/agents/"+milo.ID+"/services", ""); code != http.StatusForbidden {
		t.Fatalf("Juno's key reads Milo's services = %d %v, want 403", code, out)
	}
	if code, out := call(junoKey, http.MethodPut, onA+"/sandbox", grant("1")); code != http.StatusForbidden || held(juno.ID) != "search 24000 EUR" {
		t.Fatalf("Juno's key changes its own connection = %d %v, want 403 and nothing changed", code, out)
	}

	// Another workspace finds no such agent.
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, onB, ""}, {http.MethodPut, onB + "/sandbox", grant("1")}, {http.MethodDelete, onB + "/sandbox", ""},
		{http.MethodPost, onB + "/sandbox/challenge", grant("1")},
	} {
		if code, out := call(ownerB, c.method, c.path, c.body); code != http.StatusNotFound || held(juno.ID) != "search 24000 EUR" {
			t.Fatalf("B's owner %s %s = %d %v, want 404 and nothing changed", c.method, c.path, code, out)
		}
	}

	// A disconnect applies at once, unsigned.
	if code, out := call(ownerA, http.MethodDelete, onA+"/sandbox", ""); code != http.StatusNoContent || held(juno.ID) != "" {
		t.Fatalf("a disconnect = %d %v, held %q; want 204 and none", code, out, held(juno.ID))
	}
	if _, err := store.AuthorizeServiceCall(ctx, wsA, juno.ID, "sandbox", economy.ServiceSearch); !errors.Is(err, economy.ErrServiceNotGranted) {
		t.Fatalf("a search call after the disconnect = %v, want ErrServiceNotGranted", err)
	}

	// A service with no door yet connects to nothing; "Tell me when" keeps one row per workspace and service.
	if code, out := call(ownerA, http.MethodPut, onA+"/duffel", grant("1")); code != http.StatusConflict {
		t.Fatalf("connecting Duffel, not yet open = %d %v, want 409", code, out)
	}
	for range 2 {
		if code, out := call(ownerA, http.MethodPost, "/v1/workspaces/"+wsA+"/services/duffel/tell-me-when", ""); code != http.StatusOK || out["tell_me_when"] != true {
			t.Fatalf("tell me when = %d %v", code, out)
		}
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM service_tell_me_when WHERE workspace_id = $1 AND provider_id = 'duffel'`, wsA).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("tell-me-when rows = %d %v, want 1", rows, err)
	}

	// The agent shows a service to connect: a card in its thread, from Lens's list, granting nothing.
	if _, err := store.SuggestServiceConnect(ctx, wsA, juno.ID, "sandbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SuggestServiceConnect(ctx, wsA, juno.ID, "not-on-the-list"); !errors.Is(err, economy.ErrServiceNotFound) {
		t.Fatalf("a suggestion of a service not on the list = %v, want ErrServiceNotFound", err)
	}
	page, err := store.ThreadTimeline(ctx, wsA, juno.ID, "user-ada", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != economy.ThreadItemService || page.Items[0].Service.Service.Name != "Sandbox test service" ||
		page.Items[0].Service.Connection != nil {
		t.Fatalf("Juno's thread = %+v, want one service card for the Sandbox test service, not connected", page.Items)
	}
	if held(juno.ID) != "" {
		t.Fatalf("a suggestion connected the service: %q", held(juno.ID))
	}
}

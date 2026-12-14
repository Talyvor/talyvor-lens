package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/passkey"
)

// b6821Chat is one workspace whose owner has a passkey, with the chat device routes: call is a person of the workspace
// signed in, signPasskey the owner's passkey.
type b6821Chat struct {
	t           *testing.T
	pool        *pgxpool.Pool
	ws          string
	r           chi.Router
	signPasskey func(challenge string) *passkey.Assertion
	tokens      map[string]string // B50.73: each device's session, by its id, opened with its own key
}

func newB6821Chat(t *testing.T, ws string) *b6821Chat {
	t.Helper()
	const rpID, origin = "app.talyvor.test", "https://app.talyvor.test"
	pool := agentRoutesDB(t)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetApprovalAuth(passkey.RelyingParty{ID: rpID, Origins: []string{origin}}, nil)
	r := chi.NewRouter()
	mountChatDeviceRoutes(r, store)
	return &b6821Chat{t: t, pool: pool, ws: ws, r: r, signPasskey: b5018Passkey(t, store, ws, rpID, origin), tokens: map[string]string{}}
}

func (c *b6821Chat) as(actx *auth.AuthContext, method, path, body string) (int, map[string]any) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	c.sign(req, body)
	req = req.WithContext(auth.WithAuthContext(req.Context(), actx))
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (c *b6821Chat) call(user, method, path, body string) (int, map[string]any) {
	c.t.Helper()
	return c.as(&auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: user}, method, path, body)
}

// b6821Device is a phone's chat device: its MLS signature key pair and credential.
type b6821Device struct {
	id   string
	priv ed25519.PrivateKey
	cred []byte
}

// newB6821Device is a new device of user's: like the phone's, its credential names an identity of its own (B50.72).
func newB6821Device(user string) *b6821Device {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &b6821Device{priv: priv, cred: mlskeystest.Credential(user + "/" + b6821b64(priv.Public().(ed25519.PublicKey)[:9]))}
}

var b6821b64 = base64.RawURLEncoding.EncodeToString

func (d *b6821Device) key() []byte { return d.priv.Public().(ed25519.PublicKey) }

func (d *b6821Device) packages(n int, lastResort bool) string {
	var ps []string
	for range n {
		ps = append(ps, `"`+b6821b64(mlskeystest.KeyPackageMessage(d.priv, d.cred, lastResort, time.Now().Add(90*24*time.Hour)))+`"`)
	}
	return `{"key_packages":[` + strings.Join(ps, ",") + `]}`
}

// challenge asks for the challenge adding d as user's device.
func (c *b6821Chat) challenge(user string, d *b6821Device) map[string]any {
	c.t.Helper()
	code, out := c.call(user, http.MethodPost, "/v1/chat/devices/challenge", `{"signature_key":"`+b6821b64(d.key())+`"}`)
	if code != http.StatusOK {
		c.t.Fatalf("challenge = %d %v", code, out)
	}
	return out
}

// register adds d as user's device over challenge with sign's extra fields ("assertion" or "approval").
func (c *b6821Chat) register(user string, d *b6821Device, challenge, sign string) (int, map[string]any) {
	c.t.Helper()
	body := `{"name":"Ada's phone","ciphersuite":1,"signature_key":"` + b6821b64(d.key()) + `","credential":"` + b6821b64(d.cred) +
		`","challenge":"` + challenge + `"` + sign + `}`
	code, out := c.call(user, http.MethodPost, "/v1/chat/devices", body)
	if code == http.StatusCreated {
		d.id = out["device"].(map[string]any)["id"].(string)
		c.own(user, d)
	}
	return code, out
}

// own opens a session for user's device d with its own key over a fresh challenge (B50.73), as the phone does, and
// keeps its token, so every call naming d carries it. A device whose session can't be opened has none.
func (c *b6821Chat) own(user string, d *b6821Device) {
	c.t.Helper()
	code, out := c.call(user, http.MethodPost, "/v1/chat/devices/"+d.id+"/session/challenge", "")
	ch, _ := out["challenge"].(string)
	if code != http.StatusOK || ch == "" {
		return
	}
	sig := ed25519.Sign(d.priv, economy.ChatDeviceSessionMessage(ch, d.id))
	code, out = c.call(user, http.MethodPost, "/v1/chat/devices/"+d.id+"/session", `{"challenge":"`+ch+`","signature":"`+b6821b64(sig)+`"}`)
	if token, _ := out["token"].(string); code == http.StatusCreated && token != "" {
		c.tokens[d.id] = token
	}
}

// sign sets req's Chat-Device-Token to the session of the device it names — in its device_id query, its
// /v1/chat/devices/{id}/ path or its body's device_id — when this chat opened one.
func (c *b6821Chat) sign(req *http.Request, body string) {
	id := req.URL.Query().Get("device_id")
	if rest, ok := strings.CutPrefix(req.URL.Path, "/v1/chat/devices/"); ok && id == "" {
		id, _, _ = strings.Cut(rest, "/")
	}
	if id == "" {
		var in struct {
			DeviceID string `json:"device_id"`
		}
		_ = json.Unmarshal([]byte(body), &in)
		id = in.DeviceID
	}
	if token := c.tokens[id]; token != "" {
		req.Header.Set(economy.ChatDeviceTokenHeader, token)
	}
}

// approval is approver's signature approving d over challenge, as the field the route takes.
func b6821Approval(approver, d *b6821Device, challenge string) string {
	sig := ed25519.Sign(approver.priv, economy.ChatDeviceApprovalMessage(challenge, d.key()))
	return `,"approval":{"device_id":"` + approver.id + `","signature":"` + b6821b64(sig) + `"}`
}

func (c *b6821Chat) devices(user string) int {
	c.t.Helper()
	var n int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_devices WHERE user_id = $1`, user).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

// firstDevice adds d as user's first device, with the owner's passkey.
func (c *b6821Chat) firstDevice(user string, d *b6821Device) {
	c.t.Helper()
	ch := c.challenge(user, d)["challenge"].(string)
	assertion, _ := json.Marshal(c.signPasskey(ch))
	if code, out := c.register(user, d, ch, `,"assertion":`+string(assertion)); code != http.StatusCreated {
		c.t.Fatalf("first device with the passkey = %d %v", code, out)
	}
}

// B68.21 — a person's first chat device is approved with the passkey; a second is refused unsigned, with the passkey,
// or signed by a device not theirs, and accepted with a signature by their first device over the new device's key.
func TestB6821_FirstDeviceWithThePasskeySecondOnlyWithAnExistingDevicesSignature(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-register")
	ada, bob := "user-ada", "user-bob"
	first, second := newB6821Device(ada), newB6821Device(ada)

	ch := c.challenge(ada, first)
	if ch["first"] != true || len(ch["credential_ids"].([]any)) != 1 {
		t.Fatalf("first challenge = %v, want first with the workspace's passkey", ch)
	}
	if code, out := c.register(ada, first, ch["challenge"].(string), ""); code != http.StatusForbidden || c.devices(ada) != 0 {
		t.Fatalf("first device unsigned = %d %v, %d devices; want 403 and none", code, out, c.devices(ada))
	}
	c.firstDevice(ada, first)
	code, out := c.call(ada, http.MethodGet, "/v1/chat/devices", "")
	if got := out["devices"].([]any); code != http.StatusOK || len(got) != 1 || out["version"] != float64(1) ||
		got[0].(map[string]any)["approved_with"] != "passkey" || got[0].(map[string]any)["signature_key"] != b6821b64(first.key()) {
		t.Fatalf("my devices = %d %v; want the first, approved with the passkey, version 1", code, out)
	}

	ch = c.challenge(ada, second)
	if ch["first"] != false || ch["approving_devices"].([]any)[0] != first.id {
		t.Fatalf("second challenge = %v, want approved by %s", ch, first.id)
	}
	challenge := ch["challenge"].(string)
	assertion, _ := json.Marshal(c.signPasskey(challenge))
	bobs := newB6821Device(bob)
	c.firstDevice(bob, bobs)
	other := newB6821Device(ada)
	for name, sign := range map[string]string{
		"unsigned":                      "",
		"with the passkey":              `,"assertion":` + string(assertion),
		"signed by another person's":    b6821Approval(bobs, second, challenge),
		"signed over another key":       b6821Approval(first, other, challenge),
		"signed with another challenge": b6821Approval(first, second, "not-"+challenge),
	} {
		if code, out := c.register(ada, second, challenge, sign); code != http.StatusForbidden || c.devices(ada) != 1 {
			t.Fatalf("second device %s = %d %v, %d devices; want 403 and one", name, code, out, c.devices(ada))
		}
	}
	code, out = c.register(ada, second, challenge, b6821Approval(first, second, challenge))
	if code != http.StatusCreated || out["version"] != float64(2) || out["device"].(map[string]any)["approved_by_device"] != first.id {
		t.Fatalf("second device signed by the first = %d %v; want 201, approved by %s, version 2", code, out, first.id)
	}
	if code, out := c.register(ada, newB6821Device(ada), challenge, b6821Approval(first, second, challenge)); code != http.StatusForbidden {
		t.Fatalf("the challenge used again = %d %v; want 403", code, out)
	}

	// Only the person signed in: an API key or a role session gets 403.
	for name, actx := range map[string]*auth.AuthContext{
		"an API key":     {WorkspaceID: c.ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-1"},
		"a role session": {WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: ada, Role: "admin"},
	} {
		if code, _ := c.as(actx, http.MethodGet, "/v1/chat/devices", ""); code != http.StatusForbidden {
			t.Fatalf("%s lists devices = %d, want 403", name, code)
		}
	}
}

// B50.72 — a credential is one device's: another person registering their own key under a credential copied from a
// device in the directory is 409 and adds nothing, and so is the same person's re-registration of a revoked device's
// credential; only a new identity is taken.
func TestB5072_ACredentialAnotherDeviceHoldsIsRefused(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b5072-credential")
	ada, bob := "user-ada", "user-bob"
	adas := newB6821Device(ada)
	c.firstDevice(ada, adas)
	var before []byte
	if err := c.pool.QueryRow(context.Background(), `SELECT credential FROM chat_devices WHERE id = $1`, adas.id).Scan(&before); err != nil {
		t.Fatal(err)
	}
	firstWithPasskey := func(user string, d *b6821Device) (int, map[string]any) {
		ch := c.challenge(user, d)["challenge"].(string)
		assertion, _ := json.Marshal(c.signPasskey(ch))
		return c.register(user, d, ch, `,"assertion":`+string(assertion))
	}

	impostor := newB6821Device(bob)
	impostor.cred = adas.cred
	if code, out := firstWithPasskey(bob, impostor); code != http.StatusConflict || c.devices(bob) != 0 {
		t.Fatalf("bob's key under ada's credential = %d %v, %d devices; want 409 and none", code, out, c.devices(bob))
	}
	var key, cred []byte
	var revoked *time.Time
	if err := c.pool.QueryRow(context.Background(), `SELECT signature_key, credential, revoked_at FROM chat_devices WHERE id = $1`,
		adas.id).Scan(&key, &cred, &revoked); err != nil || string(key) != string(adas.key()) || string(cred) != string(before) || revoked != nil {
		t.Fatalf("ada's device after the copy = %x %x %v, %v; want unchanged and live", key, cred, revoked, err)
	}

	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+adas.id+"/revoke", ""); code != http.StatusOK {
		t.Fatalf("revoke = %d %v", code, out)
	}
	again := newB6821Device(ada)
	again.cred = adas.cred
	if code, out := firstWithPasskey(ada, again); code != http.StatusConflict || c.devices(ada) != 1 {
		t.Fatalf("ada's new key under her revoked device's credential = %d %v, %d devices; want 409 and one", code, out, c.devices(ada))
	}
	if code, out := firstWithPasskey(ada, newB6821Device(ada)); code != http.StatusCreated || c.devices(ada) != 2 {
		t.Fatalf("ada's new key with a new identity = %d %v, %d devices; want 201 and two", code, out, c.devices(ada))
	}
}

// A workspace with no passkey or phone key cannot approve a first device.
func TestB6821_FirstDeviceNeedsAWorkspaceKey(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-has-key")
	c.ws = "ws-b6821-no-key"
	d := newB6821Device("user-cy")
	ch := c.challenge("user-cy", d)
	if code, out := c.register("user-cy", d, ch["challenge"].(string), ""); code != http.StatusForbidden || c.devices("user-cy") != 0 {
		t.Fatalf("first device in a workspace with no key = %d %v; want 403 and none", code, out)
	}
}

// Revoking a device is at once and unsigned: it approves nothing more, its unclaimed packages go, the version moves.
func TestB6821_RevokeAtOnce(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-revoke")
	ada := "user-ada"
	first, second := newB6821Device(ada), newB6821Device(ada)
	c.firstDevice(ada, first)
	ch := c.challenge(ada, second)["challenge"].(string)
	if code, out := c.register(ada, second, ch, b6821Approval(first, second, ch)); code != http.StatusCreated {
		t.Fatalf("second device = %d %v", code, out)
	}
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+first.id+"/key-packages", first.packages(3, false)); code != http.StatusOK || out["held"] != float64(3) {
		t.Fatalf("upload = %d %v", code, out)
	}
	if code, out := c.call("user-bob", http.MethodPost, "/v1/chat/devices/"+first.id+"/revoke", ""); code != http.StatusNotFound {
		t.Fatalf("another person revokes it = %d %v; want 404", code, out)
	}
	code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+first.id+"/revoke", "")
	if code != http.StatusOK || out["version"] != float64(3) || out["devices"].([]any)[0].(map[string]any)["revoked_at"] == nil {
		t.Fatalf("revoke = %d %v; want 200, revoked, version 3", code, out)
	}
	var open int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_key_packages WHERE device_id = $1`, first.id).Scan(&open); err != nil || open != 0 {
		t.Fatalf("the revoked device's packages = %d, %v; want none", open, err)
	}
	third := newB6821Device(ada)
	ch = c.challenge(ada, third)["challenge"].(string)
	if code, out := c.register(ada, third, ch, b6821Approval(first, third, ch)); code != http.StatusForbidden {
		t.Fatalf("approved by the revoked device = %d %v; want 403", code, out)
	}
	if code, _ := c.call(ada, http.MethodPost, "/v1/chat/devices/"+first.id+"/key-packages", first.packages(1, false)); code != http.StatusNotFound {
		t.Fatalf("upload to the revoked device = %d, want 404", code)
	}
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/people/"+ada+"/key-packages/claim", ""); code != http.StatusOK ||
		len(out["devices"].([]any)) != 1 || out["devices"].([]any)[0].(map[string]any)["device_id"] != second.id {
		t.Fatalf("claim after the revoke = %d %v; want only %s", code, out, second.id)
	}
}

// Key packages: only ones signed by the device's own key are kept, at most 100 held.
func TestB6821_KeyPackagesAreTheDevicesOwnAndCapped(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-upload")
	ada := "user-ada"
	d := newB6821Device(ada)
	c.firstDevice(ada, d)
	stranger := newB6821Device(ada)
	stranger.cred = d.cred
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", stranger.packages(1, false)); code != http.StatusBadRequest {
		t.Fatalf("a package signed by another key = %d %v; want 400", code, out)
	}
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", d.packages(100, false)); code != http.StatusOK || out["held"] != float64(100) {
		t.Fatalf("100 packages = %d %v", code, out)
	}
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", d.packages(1, false)); code != http.StatusConflict {
		t.Fatalf("the 101st = %d %v; want 409", code, out)
	}
}

// Under eight claims at once, each of a device's three one-time packages is handed out exactly once; the other five
// claims get its last-resort package.
func TestB6821_AOneTimePackageIsClaimedOnceUnderConcurrentClaims(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-claim")
	ada := "user-ada"
	d := newB6821Device(ada)
	c.firstDevice(ada, d)
	for _, body := range []string{d.packages(3, false), d.packages(1, true)} {
		if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", body); code != http.StatusOK {
			t.Fatalf("upload = %d %v", code, out)
		}
	}
	const claims = 8
	got := make([]map[string]any, claims)
	codes := make([]int, claims)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range claims {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i], got[i] = c.call(ada, http.MethodPost, "/v1/chat/people/"+ada+"/key-packages/claim", "")
		}()
	}
	close(start)
	wg.Wait()
	oneTime, lastResort := map[string]int{}, 0
	for i := range claims {
		if codes[i] != http.StatusOK {
			t.Fatalf("claim %d = %d %v", i, codes[i], got[i])
		}
		dev := got[i]["devices"].([]any)[0].(map[string]any)
		if dev["last_resort"] == true {
			lastResort++
		} else {
			oneTime[dev["key_package"].(string)]++
		}
	}
	if len(oneTime) != 3 || lastResort != claims-3 {
		t.Fatalf("one-time packages handed out %v, last resort %d; want each of 3 once and 5 last resort", oneTime, lastResort)
	}
	for kp, n := range oneTime {
		if n != 1 {
			t.Fatalf("one-time package %s… handed out %d times", kp[:12], n)
		}
	}
	var claimed int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_key_packages WHERE device_id = $1 AND claimed_at IS NOT NULL`, d.id).Scan(&claimed); err != nil || claimed != 3 {
		t.Fatalf("claimed rows = %d, %v; want 3", claimed, err)
	}
}

// A package another claim holds right now is passed over, neither waited for nor handed out a second time.
func TestB6821_AClaimPassesOverAPackageAnotherClaimHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newB6821Chat(t, "ws-b6821-held")
	ada := "user-ada"
	d := newB6821Device(ada)
	c.firstDevice(ada, d)
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", d.packages(2, false)); code != http.StatusOK {
		t.Fatalf("upload = %d %v", code, out)
	}
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var held []byte
	if err := tx.QueryRow(ctx, `SELECT key_package FROM chat_key_packages WHERE device_id = $1 ORDER BY id LIMIT 1 FOR UPDATE`, d.id).Scan(&held); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]any, 1)
	go func() {
		_, out := c.call(ada, http.MethodPost, "/v1/chat/people/"+ada+"/key-packages/claim", "")
		done <- out
	}()
	select {
	case out := <-done:
		dev := out["devices"].([]any)[0].(map[string]any)
		if dev["key_package"] == "" || dev["key_package"] == b6821b64(held) || dev["last_resort"] == true {
			t.Fatalf("claim while another holds the first package = %v; want the second one-time package", dev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the claim waited for the package another claim holds")
	}
}

// A stranger can neither read a person's devices nor claim their packages: 404, as for nobody, and nothing is used up.
func TestB6821_AStrangerCannotClaim(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-stranger")
	ada := "user-ada"
	d := newB6821Device(ada)
	c.firstDevice(ada, d)
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", d.packages(2, false)); code != http.StatusOK {
		t.Fatalf("upload = %d %v", code, out)
	}
	for _, r := range [][2]string{{http.MethodPost, "/key-packages/claim"}, {http.MethodGet, "/devices"}} {
		if code, out := c.call("user-mallory", r[0], "/v1/chat/people/"+ada+r[1], ""); code != http.StatusNotFound || out["devices"] != nil {
			t.Fatalf("a stranger %s %s = %d %v; want 404 and nothing", r[0], r[1], code, out)
		}
	}
	var claimed int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_key_packages WHERE claimed_at IS NOT NULL`).Scan(&claimed); err != nil || claimed != 0 {
		t.Fatalf("claimed after the stranger = %d, %v; want 0", claimed, err)
	}
}

// The directory is rate limited per caller: ChatDirectoryPerMinute reads a minute, then 429; another caller is not.
func TestB6821_DirectoryRateLimit(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6821-rate")
	ada := "user-ada"
	for i := range economy.ChatDirectoryPerMinute {
		if code, out := c.call(ada, http.MethodGet, "/v1/chat/people/"+ada+"/devices", ""); code != http.StatusOK {
			t.Fatalf("read %d = %d %v", i, code, out)
		}
	}
	if code, out := c.call(ada, http.MethodPost, "/v1/chat/people/"+ada+"/key-packages/claim", ""); code != http.StatusTooManyRequests {
		t.Fatalf("read %d = %d %v; want 429", economy.ChatDirectoryPerMinute+1, code, out)
	}
	if code, out := c.call("user-bob", http.MethodGet, "/v1/chat/people/user-bob/devices", ""); code != http.StatusOK {
		t.Fatalf("another caller = %d %v; want 200", code, out)
	}
}

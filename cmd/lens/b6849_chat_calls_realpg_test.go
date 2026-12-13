package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/talyvor/lens/internal/calls"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/nativepush"
)

// b6849Ring is one push as Apple's or Google's push service received it.
type b6849Ring struct {
	header http.Header
	path   string
	body   map[string]any
}

// b6849Rings stands in for APNs and FCM over HTTP, so the push is checked as it leaves Lens.
type b6849Rings struct {
	mu         sync.Mutex
	apns, fcm  []b6849Ring
	senders    nativepush.Senders
	apnsServer *httptest.Server
}

func newB6849Rings(t *testing.T) *b6849Rings {
	t.Helper()
	r := &b6849Rings{}
	record := func(into *[]b6849Ring, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		r.mu.Lock()
		*into = append(*into, b6849Ring{req.Header.Clone(), req.URL.Path, body})
		r.mu.Unlock()
	}
	apnsServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { record(&r.apns, req) }))
	t.Cleanup(apnsServer.Close)
	fcmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"access_token":"ya29.test","expires_in":3600}`))
			return
		}
		record(&r.fcm, req)
		_, _ = w.Write([]byte(`{"name":"projects/talyvor-test/messages/1"}`))
	}))
	t.Cleanup(fcmServer.Close)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p8, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	apns, err := nativepush.NewAPNs(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}), "KEY123", "TEAM456", "com.talyvor.app", apnsServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(rsaKey)
	creds, _ := json.Marshal(map[string]string{"project_id": "talyvor-test", "client_email": "push@talyvor-test.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": fcmServer.URL + "/token"})
	fcm, err := nativepush.NewFCM(creds)
	if err != nil {
		t.Fatal(err)
	}
	fcm.Host = fcmServer.URL
	r.senders = nativepush.Senders{APNs: apns, FCM: fcm}
	return r
}

// settle waits until at least want rings went, and a moment more for any that should not have.
func (r *b6849Rings) settle(want int) (apns, fcm []b6849Ring) {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		r.mu.Lock()
		n := len(r.apns) + len(r.fcm)
		r.mu.Unlock()
		if n >= want {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]b6849Ring(nil), r.apns...), append([]b6849Ring(nil), r.fcm...)
}

const b6849Secret = "b6849-livekit-api-secret-32-characters-or-more"

// b6849Token checks tok is LiveKit's token for device in call's room, valid 60 seconds from its start, granting
// audio, video and data and nothing else, and answers its claims.
func b6849Token(t *testing.T, server calls.Server, tok, call, device string) *calls.Claims {
	t.Helper()
	claims := &calls.Claims{}
	parsed, err := jwt.ParseWithClaims(tok, claims, func(*jwt.Token) (any, error) { return []byte(b6849Secret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(server.APIKey), jwt.WithSubject(device))
	if err != nil || !parsed.Valid {
		t.Fatalf("the call token does not verify with the API secret: %v", err)
	}
	if got := claims.ExpiresAt.Sub(claims.NotBefore.Time); got != 60*time.Second {
		t.Fatalf("the token is good for %v; want 60 seconds to join", got)
	}
	want := calls.Grant{Room: server.Room(call), RoomJoin: true, CanPublish: true, CanSubscribe: true, CanPublishData: true,
		CanPublishSources: []string{"camera", "microphone"}}
	if g := claims.Video; g.Room != want.Room || !g.RoomJoin || !g.CanPublish || !g.CanSubscribe || !g.CanPublishData ||
		!slices.Equal(g.CanPublishSources, want.CanPublishSources) || g.RoomRecord || g.RoomAdmin || g.RoomList || g.RoomCreate ||
		g.IngressAdmin || g.Hidden || g.Recorder || g.CanUpdateOwnMetadata {
		t.Fatalf("the token grants %+v; want only joining the call's room with audio, video and data", g)
	}
	if strings.Contains(claims.Video.Room, call) {
		t.Fatalf("the room %q shows the call's id", claims.Video.Room)
	}
	// Nothing in the token besides: the issuer, the device, its window and the grant.
	raw, _ := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[1])
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if keys := slices.Sorted(maps.Keys(body)); !slices.Equal(keys, []string{"exp", "iss", "nbf", "sub", "video"}) {
		t.Fatalf("the token carries %v; want exp, iss, nbf, sub and video alone", keys)
	}
	// And it expires: a minute and a second later it no longer verifies.
	_, err = jwt.ParseWithClaims(tok, &calls.Claims{}, func(*jwt.Token) (any, error) { return []byte(b6849Secret), nil },
		jwt.WithTimeFunc(func() time.Time { return claims.NotBefore.Add(61 * time.Second) }))
	if !errors.Is(err, jwt.ErrTokenExpired) {
		t.Fatalf("61 seconds on, the token = %v; want expired", err)
	}
	return claims
}

// B68.49 — a call in Ada and Bob's chat: Ada's device gets a token, Bob's iPhone and Android tablet are rung with
// "call" and the call's id alone, and Bob's phone joins with a token of its own. Carol, no member of the chat, gets
// 403 for both; once Bob blocked Ada, her call is 403 too. The record keeps only the chat, the start, the end and
// whether it was answered.
func TestB6849_MemberDevicesGetTokensRingCarriesNothingNonMemberAndBlockedCaller403(t *testing.T) {
	c := newB6823People(t, "ws-b6849-calls")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) }))
	t.Cleanup(up.Close)
	server := calls.Server{Enabled: true, URL: "wss://calls.talyvor.test", InternalURL: up.URL, APIKey: "APIb6849", APISecret: b6849Secret}
	rings := newB6849Rings(t)
	c.store.SetCallRinger(rings.senders)
	mountChatPushRoutes(c.r, c.store)
	mountChatCallRoutes(c.r, server, c.store)

	adaID, bobID := c.id(c.ada), c.id(c.bob)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+bobID+`"}`); code != http.StatusOK {
		t.Fatalf("Ada asks Bob = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/contacts/"+adaID+"/accept", ""); code != http.StatusOK {
		t.Fatalf("Bob accepts = %d %v", code, out)
	}
	adaDev, phone, tablet, carolDev := newB6821Device(c.ada), newB6821Device(c.bob), newB6821Device(c.bob), newB6821Device(c.carol)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, phone)
	c.firstDevice(c.carol, carolDev)
	ch := c.challenge(c.bob, tablet)["challenge"].(string)
	if code, out := c.register(c.bob, tablet, ch, b6821Approval(phone, tablet, ch)); code != http.StatusCreated {
		t.Fatalf("Bob's tablet = %d %v", code, out)
	}
	voip, fcmToken := strings.Repeat("c3", 32), "fcm-token:APA91bH_b6849-registration.token"
	if code, out := c.call(c.bob, http.MethodPut, "/v1/chat/devices/"+phone.id+"/voip", `{"token":"`+voip+`"}`); code != http.StatusOK || out["has_token"] != true {
		t.Fatalf("Bob's phone's VoIP token = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPut, "/v1/chat/devices/"+tablet.id+"/push", `{"platform":"android","token":"`+fcmToken+`"}`); code != http.StatusOK {
		t.Fatalf("Bob's tablet's push token = %d %v", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPut, "/v1/chat/devices/"+adaDev.id+"/voip", `{"token":"`+strings.Repeat("d4", 32)+`"}`); code != http.StatusOK {
		t.Fatalf("Ada's VoIP token = %d %v", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		t.Fatalf("make the chat = %d %v", code, out)
	}
	kpPhone, kpTablet := c.keyPackage(phone), c.keyPackage(tablet)
	if code, out := c.post(c.ada, adaDev, mlskeystest.Commit(c.group, 0, 0, [][]byte{kpPhone, kpTablet}, nil, nil), mlskeystest.Welcome(kpPhone, kpTablet)); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob's devices = %d %v", code, out)
	}
	startBody := func(d *b6821Device) string {
		return `{"device_id":"` + d.id + `","group_id":"` + b6821b64(c.group) + `"}`
	}

	// Ada calls: her device gets its token, and Bob's two devices are rung, with nothing but "call" and the id.
	code, out := c.call(c.ada, http.MethodPost, "/v1/chat/calls", startBody(adaDev))
	if code != http.StatusCreated || out["url"] != server.URL {
		t.Fatalf("Ada calls = %d %v; want 201 with where to join", code, out)
	}
	callID := out["call"].(map[string]any)["call_id"].(string)
	b6849Token(t, server, out["token"].(string), callID, adaDev.id)
	apns, fcm := rings.settle(2)
	if len(apns) != 1 || len(fcm) != 1 {
		t.Fatalf("the call rang %d iPhones and %d Android phones; want Bob's phone and tablet, not Ada's", len(apns), len(fcm))
	}
	if a := apns[0]; a.path != "/3/device/"+voip || a.header.Get("apns-push-type") != "voip" || a.header.Get("apns-topic") != "com.talyvor.app.voip" ||
		a.header.Get("apns-priority") != "10" || len(a.body) != 2 || a.body["type"] != "call" || a.body["call_id"] != callID {
		t.Fatalf("the iPhone's ring = %s %v %v; want a VoIP push carrying only \"call\" and the id", a.path, a.header, a.body)
	}
	msg, _ := fcm[0].body["message"].(map[string]any)
	data, _ := msg["data"].(map[string]any)
	android, _ := msg["android"].(map[string]any)
	if keys := slices.Sorted(maps.Keys(msg)); !slices.Equal(keys, []string{"android", "data", "token"}) || msg["token"] != fcmToken ||
		len(data) != 2 || data["type"] != "call" || data["call_id"] != callID || android["priority"] != "HIGH" {
		t.Fatalf("the Android ring = %v; want a high-priority data push carrying only \"call\" and the id", fcm[0].body)
	}

	// Bob's phone joins with its own token; Carol, no member of the chat, can neither call nor join.
	code, out = c.call(c.bob, http.MethodPost, "/v1/chat/calls/"+callID+"/join", `{"device_id":"`+phone.id+`"}`)
	if code != http.StatusOK || out["call"].(map[string]any)["answered"] != true {
		t.Fatalf("Bob's phone joins = %d %v; want 200, answered", code, out)
	}
	b6849Token(t, server, out["token"].(string), callID, phone.id)
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/calls", startBody(carolDev)); code != http.StatusForbidden || out["token"] != nil {
		t.Fatalf("Carol calls a chat she is not in = %d %v; want 403", code, out)
	}
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/calls/"+callID+"/join", `{"device_id":"`+carolDev.id+`"}`); code != http.StatusForbidden || out["token"] != nil {
		t.Fatalf("Carol joins a call in a chat she is not in = %d %v; want 403", code, out)
	}
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/calls/"+callID+"/join", `{"device_id":"`+phone.id+`"}`); code != http.StatusNotFound {
		t.Fatalf("Carol joins as Bob's phone = %d %v; want 404", code, out)
	}

	// Ending it ends it for everyone; the record is all Lens keeps.
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/calls/"+callID+"/end", `{"device_id":"`+tablet.id+`"}`); code != http.StatusOK || out["ended_at"] == nil {
		t.Fatalf("end = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/calls/"+callID+"/join", `{"device_id":"`+tablet.id+`"}`); code != http.StatusGone {
		t.Fatalf("join an ended call = %d %v; want 410", code, out)
	}
	code, out = c.call(c.bob, http.MethodGet, "/v1/chat/groups/"+b6821b64(c.group)+"/calls?device_id="+tablet.id, "")
	if list, _ := out["calls"].([]any); code != http.StatusOK || len(list) != 1 || list[0].(map[string]any)["answered"] != true {
		t.Fatalf("the chat's calls = %d %v; want the one, answered", code, out)
	}
	var columns []string
	rows, err := c.pool.Query(context.Background(), `SELECT column_name FROM information_schema.columns WHERE table_name = 'chat_calls' ORDER BY column_name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var col string
		_ = rows.Scan(&col)
		columns = append(columns, col)
	}
	rows.Close()
	if !slices.Equal(columns, []string{"answered", "ended_at", "group_id", "id", "started_at"}) {
		t.Fatalf("a call record keeps %v; want only the chat, the start, the end and whether it was answered", columns)
	}

	// Bob blocks Ada: she can no longer call him, and nothing rings.
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/blocks", `{"person":"`+adaID+`"}`); code != http.StatusOK {
		t.Fatalf("Bob blocks Ada = %d %v", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/calls", startBody(adaDev)); code != http.StatusForbidden || out["token"] != nil {
		t.Fatalf("Ada calls after Bob blocked her = %d %v; want 403", code, out)
	}
	if apns, fcm := rings.settle(3); len(apns)+len(fcm) != 2 {
		t.Fatalf("a refused call rang %d devices; want none more", len(apns)+len(fcm)-2)
	}

	var stored int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_calls WHERE group_id = $1`, c.group).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("%d call records (%v); want the one call, none for the refused one", stored, err)
	}
}

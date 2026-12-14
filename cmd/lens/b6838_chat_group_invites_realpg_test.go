package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/workspace"
)

// b6838Invites is B68.37's chat, made by Ada, with the invite routes mounted too.
type b6838Invites struct {
	*b6837Group
}

func newB6838Invites(t *testing.T, ws string) *b6838Invites {
	t.Helper()
	c := &b6838Invites{b6837Group: newB6837Group(t, ws)}
	mountChatGroupInviteRoutes(c.r, c.store)
	return c
}

// stranger is someone on Talyvor whose identity check stands, with a handle and a chat device, and no contact of anyone.
func (c *b6838Invites) stranger(name string) (string, *b6821Device) {
	c.t.Helper()
	user := workspace.FirstAccountID("test|" + c.ws + "-" + name)
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspace_verifications (workspace_id, level, subject, method, status,
		evidence_ref, verified_name) VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, user, "ev-"+user, name+" Smith"); err != nil {
		c.t.Fatal(err)
	}
	if code, out := c.call(user, http.MethodPut, "/v1/chat/me", `{"handle":"`+name+`","name":"`+name+`"}`); code != http.StatusOK {
		c.t.Fatalf("%s takes a handle = %d %v", name, code, out)
	}
	d := newB6821Device(user)
	c.firstDevice(user, d)
	return user, d
}

// link has Ada's device make a link for uses people over days, and answers its token and id.
func (c *b6838Invites) link(days, uses int) (string, float64) {
	c.t.Helper()
	code, out := c.call(c.ada, http.MethodPost, c.path+"/invites",
		`{"device_id":"`+c.adaDev.id+`","days":`+strconv.Itoa(days)+`,"uses":`+strconv.Itoa(uses)+`}`)
	token, _ := out["token"].(string)
	if code != http.StatusCreated || len(token) != 32 {
		c.t.Fatalf("Ada makes a link = %d %v; want 201 with a 32-character token", code, out)
	}
	return token, out["id"].(float64)
}

func (c *b6838Invites) open(user, token string) (int, string) {
	c.t.Helper()
	return c.raw(user, http.MethodPost, "/v1/chat/invites/open", `{"token":"`+token+`"}`)
}

func (c *b6838Invites) join(user, token string) (int, map[string]any) {
	c.t.Helper()
	return c.call(user, http.MethodPost, "/v1/chat/invites/join", `{"token":"`+token+`"}`)
}

// asks is the ids of the people waiting to join, as Ada's device reads them.
func (c *b6838Invites) asks() []string {
	c.t.Helper()
	code, out := c.call(c.ada, http.MethodGet, c.path+"/join-requests?device_id="+url.QueryEscape(c.adaDev.id), "")
	if code != http.StatusOK {
		c.t.Fatalf("Ada reads the asks to join = %d %v", code, out)
	}
	var ids []string
	for _, r := range out["requests"].([]any) {
		ids = append(ids, r.(map[string]any)["person"].(map[string]any)["id"].(string))
	}
	return ids
}

// B68.38 — Ada, the chat's admin, makes a link for one person; Bob, a member, can't make one. Erin, a stranger to
// Ada, opens it and sees only how many people the chat has and Ada's name, never who they are. Until Erin asks, Ada
// can't claim her key packages; once she does, Ada's device claims them and adds Erin with a Commit, and Erin reads the
// chat. The link, used once, answers 404 to Frank; and a link past its expiry answers 404 to open and to join.
func TestB6838_ALinkWorksForItsUsesAndExpiresTheOpenPageNeverListsMembers(t *testing.T) {
	t.Parallel()
	c := newB6838Invites(t, "ws-b6838-uses")
	if code, out := c.add(c.ada, c.adaDev, 0, 0, c.bobDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, c.path+"/invites", `{"device_id":"`+c.bobDev.id+`"}`); code != http.StatusForbidden {
		t.Fatalf("Bob, a member, makes a link = %d %v; want 403", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, c.path+"/invites", `{"device_id":"`+c.adaDev.id+`","days":31}`); code != http.StatusBadRequest {
		t.Fatalf("a link for 31 days = %d %v; want 400", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, c.path+"/invites", `{"device_id":"`+c.adaDev.id+`","uses":249}`); code != http.StatusBadRequest {
		t.Fatalf("a link for more people than the chat has places = %d %v; want 400", code, out)
	}
	token, _ := c.link(0, 0)

	erin, erinDev := c.stranger("erin")
	frank, _ := c.stranger("frank")
	code, body := c.open(erin, token)
	if code != http.StatusOK || !strings.Contains(body, `"members":2`) || !strings.Contains(body, `"inviter":"Ada"`) {
		t.Fatalf("Erin opens the link = %d %s; want the chat's 2 members and Ada's name", code, body)
	}
	for _, private := range []string{c.adaID, c.bobID, "bob", "people", c.ada, c.bob} {
		if strings.Contains(body, private) {
			t.Fatalf("the link's page shows %q: %s", private, body)
		}
	}

	erinID := c.id(erin)
	if code, out := c.call(erin, http.MethodPost, "/v1/chat/devices/"+erinDev.id+"/key-packages", erinDev.packages(1, false)); code != http.StatusOK {
		t.Fatalf("Erin's key package = %d %v", code, out)
	}
	claim := "/v1/chat/people/" + erinID + "/key-packages/claim"
	if code, out := c.call(c.ada, http.MethodPost, claim, ""); code != http.StatusNotFound {
		t.Fatalf("Ada claims Erin's key package before she asks = %d %v; want 404", code, out)
	}
	if code, out := c.join(erin, token); code != http.StatusAccepted || out["status"] != "waiting" {
		t.Fatalf("Erin asks to join = %d %v; want 202 waiting", code, out)
	}
	if asks := c.asks(); len(asks) != 1 || asks[0] != erinID {
		t.Fatalf("the asks to join = %v; want Erin's", asks)
	}
	if code, out := c.join(frank, token); code != http.StatusNotFound {
		t.Fatalf("Frank uses the link Erin used up = %d %v; want 404", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, claim, ""); code != http.StatusOK {
		t.Fatalf("Ada claims Erin's key package once she asked = %d %v; want 200", code, out)
	}
	if code, out := c.add(c.ada, c.adaDev, 1, 0, erinDev); code != http.StatusCreated {
		t.Fatalf("Ada's device adds Erin = %d %v; want 201", code, out)
	}
	if code, roles := c.people(erin, erinDev); code != http.StatusOK || len(roles) != 3 || roles[erinID] != "member" {
		t.Fatalf("Erin reads the chat = %d %v; want 3 people, she a member", code, roles)
	}
	if asks := c.asks(); len(asks) != 0 {
		t.Fatalf("the asks to join after Erin was added = %v; want none", asks)
	}

	expired, _ := c.link(1, 2)
	if _, err := c.pool.Exec(context.Background(), `UPDATE chat_group_invites SET expires_at = now() - interval '1 second'
		WHERE token_sha256 = sha256($1::bytea)`, []byte(expired)); err != nil {
		t.Fatal(err)
	}
	if code, body := c.open(frank, expired); code != http.StatusNotFound {
		t.Fatalf("Frank opens an expired link = %d %s; want 404", code, body)
	}
	if code, out := c.join(frank, expired); code != http.StatusNotFound {
		t.Fatalf("Frank uses an expired link = %d %v; want 404", code, out)
	}
}

// B68.38 — a link Ada switches off answers 404 at once, to open and to join, and leaves her list of live links. A
// person Ada blocked finds her links as if they did not exist, and someone whose identity check has not passed can't
// ask to join (403).
func TestB6838_ASwitchedOffLinkIs404AndABlockedPersonCantUseTheAdminsLinks(t *testing.T) {
	t.Parallel()
	c := newB6838Invites(t, "ws-b6838-off")
	frank, _ := c.stranger("frank")
	gina, _ := c.stranger("gina")
	token, id := c.link(7, 2)
	if code, body := c.open(frank, token); code != http.StatusOK {
		t.Fatalf("Frank opens the link = %d %s", code, body)
	}
	list := c.path + "/invites?device_id=" + url.QueryEscape(c.adaDev.id)
	if code, out := c.call(c.ada, http.MethodGet, list, ""); code != http.StatusOK || len(out["invites"].([]any)) != 1 {
		t.Fatalf("Ada's live links = %d %v; want one", code, out)
	}
	if code, out := c.call(c.ada, http.MethodDelete, c.path+"/invites/"+strconv.Itoa(int(id))+"?device_id="+url.QueryEscape(c.adaDev.id), ""); code != http.StatusOK {
		t.Fatalf("Ada switches the link off = %d %v", code, out)
	}
	if code, body := c.open(frank, token); code != http.StatusNotFound {
		t.Fatalf("Frank opens the switched-off link = %d %s; want 404", code, body)
	}
	if code, out := c.join(frank, token); code != http.StatusNotFound {
		t.Fatalf("Frank uses the switched-off link = %d %v; want 404", code, out)
	}
	if code, out := c.call(c.ada, http.MethodGet, list, ""); code != http.StatusOK || len(out["invites"].([]any)) != 0 {
		t.Fatalf("Ada's live links after switching it off = %d %v; want none", code, out)
	}

	token, _ = c.link(7, 2)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/blocks", `{"person":"`+c.id(gina)+`"}`); code != http.StatusOK {
		t.Fatalf("Ada blocks Gina = %d %v", code, out)
	}
	if code, body := c.open(gina, token); code != http.StatusNotFound {
		t.Fatalf("Gina, blocked by Ada, opens Ada's link = %d %s; want 404", code, body)
	}
	if code, out := c.join(gina, token); code != http.StatusNotFound {
		t.Fatalf("Gina, blocked by Ada, uses Ada's link = %d %v; want 404", code, out)
	}
	if code, out := c.join(c.carol, token); code != http.StatusForbidden {
		t.Fatalf("Carol, unchecked, asks to join = %d %v; want 403", code, out)
	}
	if asks := c.asks(); len(asks) != 0 {
		t.Fatalf("the asks to join = %v; want none", asks)
	}
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/workspace"
)

// b6823People is B68.22's chat with the people routes mounted too, and three people: Ada and Bob, whose identity
// checks passed, and Carol, whose has not. Each is their own account, as a session names it.
type b6823People struct {
	*b6822Chat
	ada, bob, carol string
}

const b6823BobPhone = "+447700900123"

func newB6823People(t *testing.T, ws string) *b6823People {
	t.Helper()
	c := &b6823People{b6822Chat: newB6822Chat(t, ws)}
	mountChatPeopleRoutes(c.r, c.store)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := c.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	person := func(id, verifiedName string) string {
		user := workspace.FirstAccountID("test|" + ws + "-" + id)
		if verifiedName != "" {
			exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
				VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, user, "ev-"+user, verifiedName)
		}
		return user
	}
	c.ada, c.bob, c.carol = person("ada", "Ada Lovelace"), person("bob", "Robert Jones"), person("carol", "")
	exec(`INSERT INTO people (id, phone, identity, phone_sandbox, phone_confirmed_at) VALUES ($1, $2, $3, true, now())`,
		"person-"+ws+"-bob", b6823BobPhone, "test|"+ws+"-bob")
	for user, me := range map[string]string{c.ada: `{"handle":"ada","name":"Ada"}`, c.bob: `{"handle":"@Bob.J","name":"Bob"}`,
		c.carol: `{"handle":"carol","name":"Carol"}`} {
		if code, out := c.call(user, http.MethodPut, "/v1/chat/me", me); code != http.StatusOK {
			t.Fatalf("take a handle %s = %d %v", me, code, out)
		}
	}
	return c
}

// raw calls the route as user and answers the body as it was sent.
func (c *b6823People) raw(user, method, path, body string) (int, string) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	c.sign(req, body)
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: user}))
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// find looks up body as user and answers the ids found.
func (c *b6823People) find(user, body string) (int, []string) {
	c.t.Helper()
	code, out := c.call(user, http.MethodPost, "/v1/chat/people/find", body)
	var ids []string
	if people, ok := out["people"].([]any); ok {
		for _, p := range people {
			ids = append(ids, p.(map[string]any)["id"].(string))
		}
	}
	return code, ids
}

// findableByPhone has Bob say yes to being found by his number (B61.32).
func (c *b6823People) findableByPhone() {
	c.t.Helper()
	identity := "test|" + c.ws + "-bob"
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO people_found (person_id, person_key, first_workspace_id, by_phone)
		VALUES ($1, $2, $3, true)`, "person-"+c.ws+"-bob", workspace.PersonKey(identity), workspace.FirstAccountID(identity)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *b6823People) id(user string) string {
	c.t.Helper()
	code, out := c.call(user, http.MethodGet, "/v1/chat/me", "")
	if code != http.StatusOK {
		c.t.Fatalf("my profile = %d %v", code, out)
	}
	return out["id"].(string)
}

// B68.23 — a person is found by their exact handle and by one phone number, sent as it is or as its SHA-256, and the
// result holds only the id, the name they chose, the handle and "Identity checked": never their account, number, email
// or the name their identity check confirmed. An account whose identity check has not passed is not found. Handles
// that read alike are refused, and a handle changes at most once a month. Each person's finds stop at the limit an
// hour, and another person's do not.
func TestB6823_FindByHandleAndPhoneNothingPrivateAnUncheckedAccountNotFoundRateLimited(t *testing.T) {
	t.Parallel()
	c := newB6823People(t, "ws-b6823-find")
	c.store.SetPersonLookupsPerHour(6)
	bobID := c.id(c.bob)

	code, body := c.raw(c.ada, http.MethodPost, "/v1/chat/people/find", `{"handle":"@BOB.J"}`)
	var found struct {
		People []map[string]any `json:"people"`
	}
	if err := json.Unmarshal([]byte(body), &found); err != nil || code != http.StatusOK || len(found.People) != 1 {
		t.Fatalf("find by handle = %d %s; want Bob", code, body)
	}
	var keys []string
	for k := range found.People[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "handle,id,identity_checked,name" || found.People[0]["id"] != bobID ||
		found.People[0]["name"] != "Bob" || found.People[0]["handle"] != "bob.j" || found.People[0]["identity_checked"] != true {
		t.Fatalf("the result = %v; want only Bob's id, chosen name, handle and identity_checked", found.People[0])
	}
	for _, private := range []string{c.bob, c.ws, b6823BobPhone, "7700900123", "Robert", "Jones"} {
		if strings.Contains(body, private) {
			t.Fatalf("the result %s holds %q", body, private)
		}
	}

	if code, ids := c.find(c.ada, `{"phone":"`+b6823BobPhone+`"}`); code != http.StatusNotFound || len(ids) != 0 {
		t.Fatalf("find by the number of someone who has not said yes to being found by it = %d %v; want 404", code, ids)
	}
	c.findableByPhone()
	sum := sha256.Sum256([]byte(b6823BobPhone))
	for _, q := range []string{`{"phone":"+44 7700 900123"}`, `{"phone_sha256":"` + hex.EncodeToString(sum[:]) + `"}`} {
		if code, ids := c.find(c.ada, q); code != http.StatusOK || len(ids) != 1 || ids[0] != bobID {
			t.Fatalf("find by %s = %d %v; want Bob", q, code, ids)
		}
	}
	if code, ids := c.find(c.ada, `{"handle":"carol"}`); code != http.StatusNotFound || len(ids) != 0 {
		t.Fatalf("find an account whose identity check has not passed = %d %v; want 404", code, ids)
	}

	if code, out := c.call(c.carol, http.MethodPut, "/v1/chat/me", `{"handle":"b0b_j"}`); code != http.StatusConflict {
		t.Fatalf("a handle reading like Bob's = %d %v; want 409", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPut, "/v1/chat/me", `{"handle":"ada.l"}`); code != http.StatusConflict {
		t.Fatalf("a second handle within the month = %d %v; want 409", code, out)
	}

	// Five finds made: the limit is six an hour.
	if code, _ := c.find(c.ada, `{"handle":"nobody_here"}`); code != http.StatusNotFound {
		t.Fatalf("the sixth find = %d; want 404 under the limit", code)
	}
	if code, ids := c.find(c.ada, `{"handle":"bob.j"}`); code != http.StatusTooManyRequests || len(ids) != 0 {
		t.Fatalf("the seventh find in the hour = %d %v; want 429", code, ids)
	}
	if code, ids := c.find(c.bob, `{"handle":"ada"}`); code != http.StatusOK || len(ids) != 1 {
		t.Fatalf("another person's find = %d %v; want Ada: the limit is each person's", code, ids)
	}
}

// fetchAs reads d's messages after after, as user: their sequence numbers.
func (c *b6823People) fetchAs(user string, d *b6821Device, after int) (int, []int) {
	c.t.Helper()
	q := url.Values{"device_id": {d.id}, "after": {strconv.Itoa(after)}}
	code, out := c.call(user, http.MethodGet, "/v1/chat/groups/"+b6821b64(c.group)+"/messages?"+q.Encode(), "")
	var seqs []int
	if msgs, ok := out["messages"].([]any); ok {
		for _, m := range msgs {
			seqs = append(seqs, int(m.(map[string]any)["seq"].(float64)))
		}
	}
	return code, seqs
}

// B68.23 — a stranger's key directory stays shut; once Bob accepts Ada's ask she claims his key package and adds his
// device to a chat, and her message reaches him. When Bob blocks Ada, neither finds the other, she can't ask again or
// read his directory, and what she sends no longer reaches him.
func TestB6823_ContactsOpenTheKeyDirectoryABlockHidesBothAndStopsDelivery(t *testing.T) {
	t.Parallel()
	c := newB6823People(t, "ws-b6823-block")
	adaID, bobID := c.id(c.ada), c.id(c.bob)
	c.findableByPhone()
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/contacts", `{"person":"`+bobID+`"}`); code != http.StatusForbidden {
		t.Fatalf("Carol, unchecked, asks Bob = %d %v; want 403", code, out)
	}
	adaDev, bobDev := newB6821Device(c.ada), newB6821Device(c.bob)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, bobDev)
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/devices/"+bobDev.id+"/key-packages", bobDev.packages(1, false)); code != http.StatusOK {
		t.Fatalf("Bob's key package = %d %v", code, out)
	}
	claim := "/v1/chat/people/" + bobID + "/key-packages/claim"
	if code, out := c.call(c.ada, http.MethodPost, claim, ""); code != http.StatusNotFound {
		t.Fatalf("a stranger claims Bob's key package = %d %v; want 404", code, out)
	}

	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+bobID+`"}`); code != http.StatusOK || out["status"] != "asked" {
		t.Fatalf("Ada asks Bob = %d %v; want asked", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, claim, ""); code != http.StatusNotFound {
		t.Fatalf("claim before Bob accepts = %d %v; want 404", code, out)
	}
	code, out := c.call(c.bob, http.MethodGet, "/v1/chat/contacts", "")
	if asked, _ := out["asked_me"].([]any); code != http.StatusOK || len(asked) != 1 || asked[0].(map[string]any)["id"] != adaID {
		t.Fatalf("Bob's contacts = %d %v; want Ada's ask waiting", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/contacts/"+adaID+"/accept", ""); code != http.StatusOK {
		t.Fatalf("Bob accepts = %d %v", code, out)
	}
	code, out = c.call(c.ada, http.MethodPost, claim, "")
	devs, _ := out["devices"].([]any)
	if code != http.StatusOK || out["user_id"] != bobID || len(devs) != 1 || devs[0].(map[string]any)["key_package"] == "" {
		t.Fatalf("Ada claims her contact's key package = %d %v; want his one device with its package", code, out)
	}

	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		t.Fatalf("make the chat = %d %v", code, out)
	}
	kp := c.keyPackage(bobDev)
	if code, out := c.post(c.ada, adaDev, mlskeystest.Commit(c.group, 0, 0, [][]byte{kp}, nil, nil), mlskeystest.Welcome(kp)); code != http.StatusCreated {
		t.Fatalf("Ada adds her contact's device = %d %v; want 201", code, out)
	}
	if code, out := c.post(c.ada, adaDev, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated || out["seq"] != float64(2) {
		t.Fatalf("Ada's message = %d %v", code, out)
	}
	if code, seqs := c.fetchAs(c.bob, bobDev, 0); code != http.StatusOK || len(seqs) != 1 || seqs[0] != 2 {
		t.Fatalf("Bob fetches %d %v; want Ada's message (seq 2)", code, seqs)
	}

	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/blocks", `{"person":"`+adaID+`"}`); code != http.StatusOK {
		t.Fatalf("Bob blocks Ada = %d %v", code, out)
	}
	if code, out := c.post(c.ada, adaDev, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated || out["seq"] != float64(3) {
		t.Fatalf("Ada's message after the block = %d %v", code, out)
	}
	if code, seqs := c.fetchAs(c.bob, bobDev, 2); code != http.StatusOK || len(seqs) != 0 {
		t.Fatalf("Bob fetches %d %v after blocking Ada; want nothing of hers", code, seqs)
	}
	if code, ids := c.find(c.ada, `{"handle":"bob.j"}`); code != http.StatusNotFound || len(ids) != 0 {
		t.Fatalf("Ada finds Bob, who blocked her = %d %v; want 404", code, ids)
	}
	if code, ids := c.find(c.ada, `{"phone":"`+b6823BobPhone+`"}`); code != http.StatusNotFound || len(ids) != 0 {
		t.Fatalf("Ada finds Bob by his number = %d %v; want 404", code, ids)
	}
	if code, ids := c.find(c.bob, `{"handle":"ada"}`); code != http.StatusNotFound || len(ids) != 0 {
		t.Fatalf("Bob finds Ada, whom he blocked = %d %v; want 404", code, ids)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+bobID+`"}`); code != http.StatusNotFound {
		t.Fatalf("Ada asks Bob again = %d %v; want 404", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, claim, ""); code != http.StatusNotFound {
		t.Fatalf("Ada claims Bob's key package after the block = %d %v; want 404", code, out)
	}
	code, out = c.call(c.bob, http.MethodGet, "/v1/chat/contacts", "")
	if contacts, blocked := out["contacts"].([]any), out["blocked"].([]any); code != http.StatusOK || len(contacts) != 0 ||
		len(blocked) != 1 || blocked[0].(map[string]any)["id"] != adaID {
		t.Fatalf("Bob's contacts after the block = %d %v; want no contacts and Ada blocked", code, out)
	}
}

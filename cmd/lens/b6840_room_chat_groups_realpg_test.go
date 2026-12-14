package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/market"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.40 — a Room's messages move onto its encrypted group. Ada opens a public room and Bob joins it; Carol, whom
// neither has as a contact, is not in it. Before the room has a group a post is still ROOM_MESSAGES_LATER. Bob can't
// make the room's group (403) and Carol can't see it (404); Ada's device makes it, once (409 the second time). Her
// device adds Bob, and Carol is refused until she joins the room, contact or not. Bob's MLS message reaches Ada and
// Carol; a plain-text post is now ROOM_MESSAGES_ENCRYPTED, a page is empty and marked encrypted, and the plain message
// stored before is untouched. Carol reports Bob's message: the report holds the text she sent and its place, nothing
// more. Bob, removed from the room, reads and sends nothing, and Ada's device is told to remove him; made an editor,
// Carol is an admin of the group, whose roles and links follow the room (409); muted, she sends nothing.
func TestB6840_ARoomsMessagesMoveOntoItsEncryptedGroupAndItsPeopleFollowTheRoom(t *testing.T) {
	t.Parallel()
	c := newB6823People(t, "ws-b6840-room")
	ctx := context.Background()
	mountChatGroupRoutes(c.r, c.store)
	mountRoomChatGroupRoutes(c.r, c.store)
	mountChatGroupInviteRoutes(c.r, c.store)
	store := rooms.NewStore(c.pool, 3000) // as Lens runs it: LENS_ROOM_MESSAGES unset
	store.SetMarket(market.NewStore(c.pool))
	store.SetKeys(tenant.NewStore(c.pool))
	mountRoomRoutes(c.r, store)
	wsOf := map[string]string{}
	for name, user := range map[string]string{"ada": c.ada, "bob": c.bob, "carol": c.carol} {
		wsOf[user] = "ws-b6840-" + name
		if _, err := c.pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, wsOf[user]); err != nil {
			t.Fatal(err)
		}
	}
	// inRoom calls a room route as user, for their own workspace.
	inRoom := func(user, method, path, body string) (int, map[string]any) {
		t.Helper()
		return c.as(&auth.AuthContext{WorkspaceID: wsOf[user], AuthMethod: auth.MethodJWT, UserID: user, Scopes: []string{auth.ScopeKeys}}, method, path, body)
	}
	adaID, bobID, carolID := c.id(c.ada), c.id(c.bob), c.id(c.carol)
	adaDev, bobDev, carolDev := newB6821Device(c.ada), newB6821Device(c.bob), newB6821Device(c.carol)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, bobDev)
	c.firstDevice(c.carol, carolDev)

	room, err := store.Create(ctx, wsOf[c.ada], c.ada, rooms.Draft{Title: "Launch copy", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Join(ctx, wsOf[c.bob], c.bob, room.ID, 1); err != nil {
		t.Fatal(err)
	}
	other, err := store.Create(ctx, wsOf[c.ada], c.ada, rooms.Draft{Title: "No group", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	before := rooms.NewStore(c.pool, 3000)
	before.SetMessages(true)
	stored, err := before.Post(ctx, wsOf[c.bob], c.bob, room.ID, "posted in plain text before the group")
	if err != nil {
		t.Fatal(err)
	}
	base := "/v1/rooms/" + room.ID
	for _, id := range []string{room.ID, other.ID} {
		if code, out := inRoom(c.bob, http.MethodPost, "/v1/rooms/"+id+"/messages", `{"body":"hello"}`); code != http.StatusForbidden ||
			out["code"] != "ROOM_MESSAGES_LATER" {
			t.Fatalf("a post to a room without its group = %d %v; want 403 ROOM_MESSAGES_LATER", code, out)
		}
	}

	c.group = []byte("talyvor-room-" + room.ID)
	makeGroup := func(user string, d *b6821Device, group []byte) (int, map[string]any) {
		return c.call(user, http.MethodPost, base+"/chat", `{"device_id":"`+d.id+`","group_id":"`+b6821b64(group)+`"}`)
	}
	if code, out := makeGroup(c.bob, bobDev, c.group); code != http.StatusForbidden {
		t.Fatalf("Bob, a member, makes the room's group = %d %v; want 403", code, out)
	}
	if code, out := makeGroup(c.carol, carolDev, c.group); code != http.StatusNotFound {
		t.Fatalf("Carol, not in the room, makes its group = %d %v; want 404", code, out)
	}
	if code, out := makeGroup(c.ada, adaDev, c.group); code != http.StatusCreated {
		t.Fatalf("Ada's device makes the room's group = %d %v; want 201", code, out)
	}
	if code, out := makeGroup(c.ada, adaDev, []byte("a second group")); code != http.StatusConflict {
		t.Fatalf("Ada makes a second group = %d %v; want 409", code, out)
	}
	if code, out := inRoom(c.bob, http.MethodGet, base, ""); code != http.StatusOK || out["chat_group_id"] != b6821b64(c.group) {
		t.Fatalf("Bob reads the room = %d %v; want its chat_group_id", code, out["chat_group_id"])
	}
	people := func(list any) []string {
		var out []string
		for _, p := range list.([]any) {
			p := p.(map[string]any)
			out = append(out, fmt.Sprintf("%v %v", p["person"], p["leaves"]))
		}
		return out
	}
	code, out := c.call(c.ada, http.MethodGet, base+"/chat", "")
	if code != http.StatusOK || out["admin"] != true || fmt.Sprint(people(out["to_add"])) != fmt.Sprint([]string{bobID + " <nil>"}) ||
		len(out["to_remove"].([]any)) != 0 {
		t.Fatalf("Ada reads the room's group = %d %v; want Bob to add", code, out)
	}
	if code, out := c.call(c.carol, http.MethodGet, base+"/chat", ""); code != http.StatusNotFound {
		t.Fatalf("Carol reads the room's group = %d %v; want 404", code, out)
	}

	add := func(epoch uint64, d *b6821Device) (int, map[string]any) {
		kp := c.keyPackage(d)
		return c.post(c.ada, adaDev, mlskeystest.Commit(c.group, epoch, 0, [][]byte{kp}, nil, nil), mlskeystest.Welcome(kp))
	}
	if code, out := add(0, carolDev); code != http.StatusForbidden {
		t.Fatalf("Ada adds Carol, not in the room = %d %v; want 403", code, out)
	}
	if code, out := add(0, bobDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob = %d %v", code, out)
	}
	if _, _, err := store.Join(ctx, wsOf[c.carol], c.carol, room.ID, 1); err != nil {
		t.Fatal(err)
	}
	if code, out := add(1, carolDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Carol, in the room now, no contact of hers = %d %v", code, out)
	}
	hello := mlskeystest.Application(c.group, 2)
	if code, out := c.post(c.bob, bobDev, hello, nil); code != http.StatusCreated || out["seq"] != float64(3) {
		t.Fatalf("Bob sends a message = %d %v; want 201 at seq 3", code, out)
	}
	for _, who := range []struct {
		user string
		d    *b6821Device
		want string
	}{{c.ada, adaDev, "[1 2 3]"}, {c.carol, carolDev, "[3]"}} {
		if code, seqs := c.fetchAs(who.user, who.d, 0); code != http.StatusOK || fmt.Sprint(seqs) != who.want {
			t.Fatalf("%s fetches = %d %v; want %s", who.user, code, seqs, who.want)
		}
	}

	if code, out := inRoom(c.bob, http.MethodPost, base+"/messages", `{"body":"hello"}`); code != http.StatusForbidden ||
		out["code"] != "ROOM_MESSAGES_ENCRYPTED" {
		t.Fatalf("a plain post to the room with its group = %d %v; want 403 ROOM_MESSAGES_ENCRYPTED", code, out)
	}
	if code, out := inRoom(c.ada, http.MethodDelete, base+"/messages/"+stored.ID, ""); code != http.StatusForbidden ||
		out["code"] != "ROOM_MESSAGES_ENCRYPTED" {
		t.Fatalf("deleting the old message = %d %v; want 403 ROOM_MESSAGES_ENCRYPTED", code, out)
	}
	if code, out := inRoom(c.bob, http.MethodGet, base+"/messages", ""); code != http.StatusOK || out["encrypted"] != true ||
		len(out["messages"].([]any)) != 0 {
		t.Fatalf("the room's plain page = %d %v; want empty and encrypted", code, out)
	}
	var body string
	var deleted bool
	if err := c.pool.QueryRow(ctx, `SELECT body, deleted_at IS NOT NULL FROM room_messages WHERE id = $1`, stored.ID).Scan(&body, &deleted); err != nil ||
		body != "posted in plain text before the group" || deleted {
		t.Fatalf("the old message = %q deleted %v (%v); want it untouched", body, deleted, err)
	}

	const said = "Bob's message, as Carol's app opened it"
	if code, out := inRoom(c.carol, http.MethodPost, base+"/reports", `{"reason":"harassment","seq":1,"text":"`+said+`"}`); code != http.StatusNotFound {
		t.Fatalf("Carol reports a Commit = %d %v; want 404", code, out)
	}
	if code, out := inRoom(c.carol, http.MethodPost, base+"/reports", `{"reason":"harassment","seq":3,"text":"`+said+`"}`); code != http.StatusCreated ||
		out["text"] != said || out["message_id"] != "mls:3" {
		t.Fatalf("Carol reports Bob's message = %d %v; want 201 with what she sent", code, out)
	}
	var cols string
	if err := c.pool.QueryRow(ctx, `SELECT concat_ws('|', message_id, reason, details, group_seq, reported_text) FROM room_reports
		WHERE room_id = $1 AND reporter_workspace_id = $2`, room.ID, wsOf[c.carol]).Scan(&cols); err != nil ||
		cols != "mls:3|harassment||3|"+said {
		t.Fatalf("the report row = %q (%v); want only what Carol sent", cols, err)
	}
	queue, err := store.ReportQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queue {
		if q.Room.ID == room.ID && (len(q.Reports) != 1 || q.Reports[0].MessageBody != said) {
			t.Fatalf("the operator's queue = %+v; want the text Carol sent", q.Reports)
		}
	}

	if _, err := store.ChangeMember(ctx, wsOf[c.ada], room.ID, wsOf[c.bob], rooms.MemberChange{Remove: true}); err != nil {
		t.Fatal(err)
	}
	if code, seqs := c.fetchAs(c.bob, bobDev, 0); code != http.StatusForbidden {
		t.Fatalf("Bob, removed from the room, fetches = %d %v; want 403", code, seqs)
	}
	if code, out := c.post(c.bob, bobDev, mlskeystest.Application(c.group, 2), nil); code != http.StatusForbidden {
		t.Fatalf("Bob, removed from the room, sends = %d %v; want 403", code, out)
	}
	code, out = c.call(c.ada, http.MethodGet, base+"/chat", "")
	if code != http.StatusOK || fmt.Sprint(people(out["to_remove"])) != fmt.Sprint([]string{bobID + " [1]"}) {
		t.Fatalf("Ada reads the room's group = %d %v; want Bob at leaf 1 to remove", code, out)
	}
	if code, out := c.post(c.ada, adaDev, mlskeystest.Commit(c.group, 2, 0, nil, []uint32{1}, nil), nil); code != http.StatusCreated {
		t.Fatalf("Ada removes Bob's device = %d %v", code, out)
	}
	if code, out := c.call(c.ada, http.MethodGet, base+"/chat", ""); code != http.StatusOK || len(out["to_remove"].([]any)) != 0 {
		t.Fatalf("after the Commit = %d %v; want no one to remove", code, out)
	}

	editor := rooms.RoleEditor
	if _, err := store.ChangeMember(ctx, wsOf[c.ada], room.ID, wsOf[c.carol], rooms.MemberChange{Role: &editor}); err != nil {
		t.Fatal(err)
	}
	code, out = c.call(c.carol, http.MethodGet, "/v1/chat/groups/"+b6821b64(c.group)+"?device_id="+url.QueryEscape(carolDev.id), "")
	roles := map[string]any{}
	for _, p := range out["people"].([]any) {
		roles[fmt.Sprint(p.(map[string]any)["person"])] = p.(map[string]any)["role"]
	}
	if code != http.StatusOK || roles[adaID] != "admin" || roles[carolID] != "admin" || len(roles) != 2 {
		t.Fatalf("the group after Carol is made an editor = %d %v; want Ada and Carol admins", code, roles)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups/"+b6821b64(c.group)+"/roles",
		`{"device_id":"`+adaDev.id+`","person":"`+carolID+`","role":"member"}`); code != http.StatusConflict {
		t.Fatalf("a role changed in the group, not the room = %d %v; want 409", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups/"+b6821b64(c.group)+"/invites",
		`{"device_id":"`+adaDev.id+`","days":1,"uses":1}`); code != http.StatusConflict {
		t.Fatalf("an invite link to the room's group = %d %v; want 409: people join the room", code, out)
	}
	muted := true
	if _, err := store.ChangeMember(ctx, wsOf[c.ada], room.ID, wsOf[c.carol], rooms.MemberChange{Muted: &muted}); err != nil {
		t.Fatal(err)
	}
	if code, out := c.post(c.carol, carolDev, mlskeystest.Application(c.group, 3), nil); code != http.StatusForbidden ||
		!strings.Contains(fmt.Sprint(out["error"]), "can't send messages in this room") {
		t.Fatalf("Carol, muted, sends = %d %v; want 403", code, out)
	}
}

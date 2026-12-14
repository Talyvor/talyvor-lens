package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/workspace"
)

// b6837Group is B68.23's people with the group routes mounted too, Dan (identity checked) besides Ada and Bob, all
// three each other's contacts, and one chat device each.
type b6837Group struct {
	*b6823People
	dan                       string
	adaDev, bobDev, danDev    *b6821Device
	adaID, bobID, danID, path string
}

func newB6837Group(t *testing.T, ws string) *b6837Group {
	t.Helper()
	c := &b6837Group{b6823People: newB6823People(t, ws)}
	mountChatGroupRoutes(c.r, c.store)
	c.dan = workspace.FirstAccountID("test|" + ws + "-dan")
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspace_verifications (workspace_id, level, subject, method, status,
		evidence_ref, verified_name) VALUES ($1, 2, 'person', 'test', 'completed', $2, 'Daniel Smith')`, c.dan, "ev-"+c.dan); err != nil {
		t.Fatal(err)
	}
	if code, out := c.call(c.dan, http.MethodPut, "/v1/chat/me", `{"handle":"dan","name":"Dan"}`); code != http.StatusOK {
		t.Fatalf("Dan takes a handle = %d %v", code, out)
	}
	c.adaID, c.bobID, c.danID = c.id(c.ada), c.id(c.bob), c.id(c.dan)
	for _, pair := range [][2]string{{c.ada, c.bob}, {c.ada, c.dan}, {c.bob, c.dan}} {
		if code, out := c.call(pair[0], http.MethodPost, "/v1/chat/contacts", `{"person":"`+c.id(pair[1])+`"}`); code != http.StatusOK {
			t.Fatalf("ask = %d %v", code, out)
		}
		if code, out := c.call(pair[1], http.MethodPost, "/v1/chat/contacts/"+c.id(pair[0])+"/accept", ""); code != http.StatusOK {
			t.Fatalf("accept = %d %v", code, out)
		}
	}
	c.adaDev, c.bobDev, c.danDev = newB6821Device(c.ada), newB6821Device(c.bob), newB6821Device(c.dan)
	c.firstDevice(c.ada, c.adaDev)
	c.firstDevice(c.bob, c.bobDev)
	c.firstDevice(c.dan, c.danDev)
	c.path = "/v1/chat/groups/" + b6821b64(c.group)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+c.adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		t.Fatalf("Ada makes the chat = %d %v", code, out)
	}
	return c
}

// add has user's device d, at leaf, commit adding added's device at epoch.
func (c *b6837Group) add(user string, d *b6821Device, epoch uint64, leaf uint32, added *b6821Device) (int, map[string]any) {
	c.t.Helper()
	kp := c.keyPackage(added)
	return c.post(user, d, mlskeystest.Commit(c.group, epoch, leaf, [][]byte{kp}, nil, nil), mlskeystest.Welcome(kp))
}

// leave has user's device d, at leaf, propose its own Remove at epoch, and committer's device at committerLeaf commit
// it by reference.
func (c *b6837Group) leave(user string, d *b6821Device, leaf uint32, epoch uint64, committer string, cd *b6821Device, committerLeaf uint32) (int, map[string]any) {
	c.t.Helper()
	proposal := mlskeystest.RemoveProposal(c.group, epoch, leaf, leaf)
	if code, out := c.post(user, d, proposal, nil); code != http.StatusCreated {
		c.t.Fatalf("propose leaving = %d %v", code, out)
	}
	m, err := mlskeys.ReadMessage(proposal)
	if err != nil {
		c.t.Fatal(err)
	}
	return c.post(committer, cd, mlskeystest.Commit(c.group, epoch, committerLeaf, nil, nil, [][]byte{m.ProposalRef}), nil)
}

// people is the chat as user's device d reads it: each person's id and role.
func (c *b6837Group) people(user string, d *b6821Device) (int, map[string]string) {
	c.t.Helper()
	code, out := c.call(user, http.MethodGet, c.path+"?device_id="+url.QueryEscape(d.id), "")
	roles := map[string]string{}
	if ps, ok := out["people"].([]any); ok {
		for i, p := range ps {
			p := p.(map[string]any)
			id, _ := p["person"].(string)
			if id == "" {
				id = fmt.Sprintf("no profile %d", i) // the seats B68.37's full chat sets without a profile
			}
			roles[id] = p["role"].(string)
		}
	}
	return code, roles
}

// B68.37 — Ada makes a chat and is its admin: she adds Bob, and Bob, a member, can neither add Dan nor remove Ada (403).
// Ada adds and removes Dan; removed, Dan's device reads neither the chat nor its events. Dan, added again, leaves by
// proposing his own Remove, which Bob commits. When Ada, the last admin, leaves the same way, Bob, the longest-standing
// person left, is made admin. Each add, remove, leave and role change is an event the members read, naming people only
// by their chat profile's id; and someone who never was a member reads nothing.
func TestB6837_AnAdminAddsAndRemovesAMembersAddIs403AMemberLeavesTheLastAdminLeavingPromotesOne(t *testing.T) {
	t.Parallel()
	c := newB6837Group(t, "ws-b6837-admins")
	if code, roles := c.people(c.ada, c.adaDev); code != http.StatusOK || len(roles) != 1 || roles[c.adaID] != "admin" {
		t.Fatalf("the new chat = %d %v; want Ada its one admin", code, roles)
	}
	if code, out := c.add(c.ada, c.adaDev, 0, 0, c.bobDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob = %d %v", code, out)
	}

	code, out := c.add(c.bob, c.bobDev, 1, 1, c.danDev)
	if msg, _ := out["error"].(string); code != http.StatusForbidden || !strings.Contains(strings.ToLower(msg), "only an admin") {
		t.Fatalf("Bob, a member, adds Dan = %d %v; want 403, only an admin", code, out)
	}
	if code, out := c.post(c.bob, c.bobDev, mlskeystest.Commit(c.group, 1, 1, nil, []uint32{0}, nil), nil); code != http.StatusForbidden {
		t.Fatalf("Bob, a member, removes Ada = %d %v; want 403", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, c.path+"/roles", `{"device_id":"`+c.bobDev.id+`","person":"`+c.bobID+`","role":"admin"}`); code != http.StatusForbidden {
		t.Fatalf("Bob makes himself admin = %d %v; want 403", code, out)
	}

	if code, out := c.add(c.ada, c.adaDev, 1, 0, c.danDev); code != http.StatusCreated || out["epoch"] != float64(2) {
		t.Fatalf("Ada adds Dan = %d %v; want 201 at epoch 2", code, out)
	}
	if code, out := c.post(c.ada, c.adaDev, mlskeystest.Commit(c.group, 2, 0, nil, []uint32{2}, nil), nil); code != http.StatusCreated {
		t.Fatalf("Ada removes Dan = %d %v; want 201", code, out)
	}
	if code, roles := c.people(c.dan, c.danDev); code != http.StatusForbidden || len(roles) != 0 {
		t.Fatalf("Dan, removed, reads the chat = %d %v; want 403", code, roles)
	}
	if code, out := c.call(c.dan, http.MethodGet, c.path+"/events?device_id="+url.QueryEscape(c.danDev.id), ""); code != http.StatusForbidden {
		t.Fatalf("Dan, removed, reads its events = %d %v; want 403", code, out)
	}

	if code, out := c.add(c.ada, c.adaDev, 3, 0, c.danDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Dan again = %d %v", code, out)
	}
	if code, out := c.leave(c.dan, c.danDev, 2, 4, c.bob, c.bobDev, 1); code != http.StatusCreated {
		t.Fatalf("Dan leaves, Bob commits it = %d %v; want 201", code, out)
	}
	if code, roles := c.people(c.bob, c.bobDev); code != http.StatusOK || len(roles) != 2 || roles[c.danID] != "" {
		t.Fatalf("the chat after Dan left = %d %v; want Ada and Bob", code, roles)
	}

	if code, out := c.add(c.ada, c.adaDev, 5, 0, c.danDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Dan a third time = %d %v", code, out)
	}
	if code, out := c.leave(c.ada, c.adaDev, 0, 6, c.dan, c.danDev, 2); code != http.StatusCreated {
		t.Fatalf("Ada, the last admin, leaves, Dan commits it = %d %v; want 201", code, out)
	}
	if code, roles := c.people(c.dan, c.danDev); code != http.StatusOK || len(roles) != 2 || roles[c.bobID] != "admin" || roles[c.danID] != "member" {
		t.Fatalf("the chat after its last admin left = %d %v; want Bob, the longest-standing, admin and Dan a member", code, roles)
	}
	if code, out := c.call(c.bob, http.MethodPost, c.path+"/roles", `{"device_id":"`+c.bobDev.id+`","person":"`+c.bobID+`","role":"member"}`); code != http.StatusConflict {
		t.Fatalf("Bob, the last admin, makes himself a member = %d %v; want 409", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, c.path+"/roles", `{"device_id":"`+c.bobDev.id+`","person":"`+c.danID+`","role":"admin"}`); code != http.StatusOK {
		t.Fatalf("Bob makes Dan admin = %d %v", code, out)
	}

	code, out = c.call(c.bob, http.MethodGet, c.path+"/events?device_id="+url.QueryEscape(c.bobDev.id), "")
	events, _ := out["events"].([]any)
	var got []string
	for _, e := range events {
		e := e.(map[string]any)
		by, _ := e["by"].(string)
		got = append(got, fmt.Sprintf("%s %v by %s", e["kind"], e["person"], by))
	}
	want := []string{
		"added " + c.bobID + " by " + c.adaID,
		"added " + c.danID + " by " + c.adaID,
		"removed " + c.danID + " by " + c.adaID,
		"added " + c.danID + " by " + c.adaID,
		"left " + c.danID + " by " + c.bobID,
		"added " + c.danID + " by " + c.adaID,
		"left " + c.adaID + " by " + c.danID,
		"made_admin " + c.bobID + " by ",
		"made_admin " + c.danID + " by " + c.bobID,
	}
	if code != http.StatusOK || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Bob reads the chat's events = %d\n%s\nwant\n%s", code, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if body := fmt.Sprint(out); strings.Contains(body, c.ada) || strings.Contains(body, c.bob) || strings.Contains(body, c.dan) {
		t.Fatalf("the events name an account: %s", body)
	}

	carolDev := newB6821Device(c.carol)
	c.firstDevice(c.carol, carolDev)
	if code, _ := c.people(c.carol, carolDev); code != http.StatusForbidden {
		t.Fatalf("Carol, never a member, reads the chat = %d; want 403", code)
	}
	if code, out := c.call(c.carol, http.MethodGet, c.path+"/events?device_id="+url.QueryEscape(carolDev.id), ""); code != http.StatusForbidden {
		t.Fatalf("Carol reads its events = %d %v; want 403", code, out)
	}
	if code, _ := c.fetchAs(c.carol, carolDev, 0); code != http.StatusForbidden {
		t.Fatalf("Carol fetches its messages = %d; want 403", code)
	}
}

// B68.37 — a chat holds 250 people: Ada's 250th, Bob, is added; once he is removed and someone else joins in his place,
// adding him as the 251st is refused (409) and the chat stays at its epoch.
func TestB6837_The251stPersonIsRefused(t *testing.T) {
	t.Parallel()
	c := newB6837Group(t, "ws-b6837-full")
	seat := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			if _, err := c.pool.Exec(context.Background(), `INSERT INTO chat_group_roles (group_id, user_id, role) VALUES ($1, $2, 'member')`,
				c.group, fmt.Sprintf("seat-%03d", i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	seat(0, 248)
	if code, out := c.add(c.ada, c.adaDev, 0, 0, c.bobDev); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob as the 250th = %d %v; want 201", code, out)
	}
	if code, out := c.post(c.ada, c.adaDev, mlskeystest.Commit(c.group, 1, 0, nil, []uint32{1}, nil), nil); code != http.StatusCreated {
		t.Fatalf("Ada removes Bob = %d %v", code, out)
	}
	seat(248, 249)
	code, out := c.add(c.ada, c.adaDev, 2, 0, c.bobDev)
	if msg, _ := out["error"].(string); code != http.StatusConflict || !strings.Contains(msg, "250") {
		t.Fatalf("Ada adds Bob as the 251st = %d %v; want 409", code, out)
	}
	if code, roles := c.people(c.ada, c.adaDev); code != http.StatusOK || len(roles) != 250 || roles[c.bobID] != "" {
		t.Fatalf("the full chat = %d with %d people; want 250 without Bob", code, len(roles))
	}
	if code, out := c.post(c.ada, c.adaDev, mlskeystest.Application(c.group, 2), nil); code != http.StatusCreated || out["epoch"] != float64(2) {
		t.Fatalf("a message after the refused add = %d %v; want the chat still at epoch 2", code, out)
	}
}

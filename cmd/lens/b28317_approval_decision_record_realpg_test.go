package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/ap2"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B28.317 — every decision on an approval keeps its record: who approved or declined it, and the note they wrote. The
// approval as the approvals list and the one-approval read answer it carries decided_by and decision_note, from the
// row: the owner approving one, an Approver declining one (the decline's reason stays deny_reason, the agent's), the
// owner deciding several at once, and the owner approving with their passkey. A note over 200 characters is refused
// 400 and decides nothing.
func TestB28317_AnApprovalRecordsWhoDecidedAndTheirNote(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28317"
	store, ag := b501Agents(t, pool, ws)
	if _, err := store.SetAgentRules(ctx, ws, ag[0].ID, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	approver := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ana", Role: workspace.RoleApprover}
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	base := "/v1/workspaces/" + ws + "/agents/approvals"
	file := func(memo string) string {
		t.Helper()
		a, err := store.RequestPaymentApproval(ctx, ws, ag[0].ID, ag[1].ID, 5_000_000, memo, "hosting")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	// record is the approval's row, and the approval as the list and the one-approval read answer it.
	type rec struct{ status, by, note, denyReason string }
	record := func(id string) rec {
		t.Helper()
		var row rec
		if err := pool.QueryRow(ctx, `SELECT status, decided_by, decision_note, deny_reason FROM agent_approvals WHERE id = $1`, id).
			Scan(&row.status, &row.by, &row.note, &row.denyReason); err != nil {
			t.Fatal(err)
		}
		_, body := call(owner, http.MethodGet, base+"/"+id, "")
		var one economy.AgentApproval
		if err := json.Unmarshal([]byte(body), &one); err != nil {
			t.Fatalf("read %s: %s", id, body)
		}
		_, body = call(owner, http.MethodGet, base, "")
		var list struct{ Approvals []economy.AgentApproval }
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatal(err)
		}
		for _, a := range append(list.Approvals, one) {
			if a.ID == id && (a.DecidedBy != row.by || a.DecisionNote != row.note) {
				t.Errorf("%s answered decided_by %q, decision_note %q; the row has %q, %q", id, a.DecidedBy, a.DecisionNote, row.by, row.note)
			}
		}
		return row
	}

	// The owner approves one, with a note.
	id := file("march")
	if got := record(id); got.by != "" || got.note != "" {
		t.Errorf("pending: decided_by %q, decision_note %q; want neither before a decision", got.by, got.note)
	}
	if code, body := call(owner, http.MethodPost, base+"/"+id+"/approve", `{"note": "  checked the March invoice  "}`); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}
	if got := record(id); got != (rec{"approved", "jwt:user:user-owner", "checked the March invoice", ""}) {
		t.Errorf("approved by the owner: %+v", got)
	}

	// An Approver declines one, with a reason the agent is told and a note for the record.
	id = file("april")
	if code, body := call(approver, http.MethodPost, base+"/"+id+"/deny", `{"reason": "not this month", "note": "duplicate of march"}`); code != http.StatusOK {
		t.Fatalf("deny: %d %s", code, body)
	}
	if got := record(id); got != (rec{"denied", "jwt:user:user-ana:role:" + workspace.RoleApprover, "duplicate of march", "not this month"}) {
		t.Errorf("declined by the Approver: %+v", got)
	}

	// The owner approves two at once, with one note on both.
	two := []string{file("may"), file("june")}
	if code, body := call(owner, http.MethodPost, base+"/decide", `{"approval_ids": ["`+two[0]+`", "`+two[1]+`"], "decision": "approve", "note": "quarterly hosting"}`); code != http.StatusOK {
		t.Fatalf("decide: %d %s", code, body)
	}
	for _, id := range two {
		if got := record(id); got != (rec{"approved", "jwt:user:user-owner", "quarterly hosting", ""}) {
			t.Errorf("approved in a batch: %+v", got)
		}
	}

	// A note over 200 characters is refused, and the approval stays pending with no record.
	id = file("july")
	if code, body := call(owner, http.MethodPost, base+"/"+id+"/approve", `{"note": "`+strings.Repeat("n", 201)+`"}`); code != http.StatusBadRequest {
		t.Errorf("a 201-character note: %d %s, want 400", code, body)
	}
	if got := record(id); got != (rec{"pending", "", "", ""}) {
		t.Errorf("after the refused note: %+v, want it pending with no record", got)
	}
}

// B28.317 — approving with the owner's passkey, which keeps the owner's closed mandate, keeps the decision record too.
func TestB28317_ASignedApprovalRecordsWhoDecidedAndTheirNote(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, rpID, origin = "ws-b28317-signed", "app.talyvor.com", "https://app.talyvor.com"
	store, ag := b501Agents(t, pool, ws)
	store.SetApprovalAuth(passkey.RelyingParty{ID: rpID, Origins: []string{origin}}, nil)
	store.SetMandateSigner(ap2.NewSigner([]byte("b28.317 test seed, thirty-two b."), "https://lens.test"))
	if _, err := store.SetAgentRules(ctx, ws, ag[0].ID, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	call := func(path string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var m map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m
	}
	b64 := base64.RawURLEncoding.EncodeToString
	base := "/v1/workspaces/" + ws + "/agents"

	// The owner registers a passkey; this test is the authenticator.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	credID := make([]byte, 16)
	_, _ = rand.Read(credID)
	rpHash := sha256.Sum256([]byte(rpID))
	authData := func(flags byte, count uint32, attested bool) []byte {
		d := append(append([]byte{}, rpHash[:]...), flags)
		d = binary.BigEndian.AppendUint32(d, count)
		if attested {
			d = append(d, make([]byte, 16)...)
			d = binary.BigEndian.AppendUint16(d, uint16(len(credID)))
			d = append(append(d, credID...), 0xa0)
		}
		return d
	}
	clientData := func(typ, challenge string) []byte {
		return []byte(`{"type":"` + typ + `","challenge":"` + challenge + `","origin":"` + origin + `","crossOrigin":false}`)
	}
	_, ch := call(base+"/passkeys/challenge", nil)
	if code, body := call(base+"/passkeys", map[string]string{"credential_id": b64(credID), "name": "phone", "public_key": b64(spki),
		"client_data_json": b64(clientData("webauthn.create", ch["challenge"].(string))), "authenticator_data": b64(authData(0x45, 0, true))}); code != http.StatusCreated {
		t.Fatalf("register passkey = %d %v", code, body)
	}

	a, err := store.RequestPaymentApproval(ctx, ws, ag[0].ID, ag[1].ID, 5_000_000, "invoice", "hosting")
	if err != nil {
		t.Fatal(err)
	}
	_, ch = call(base+"/approvals/"+a.ID+"/challenge", nil)
	cdj := clientData("webauthn.get", ch["challenge"].(string))
	ad := authData(0x05, 1, false)
	h := sha256.Sum256(cdj)
	signed := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, key, signed[:])
	if code, body := call(base+"/approvals/"+a.ID+"/approve", map[string]any{"note": "signed off", "assertion": map[string]string{
		"credential_id": b64(credID), "client_data_json": b64(cdj), "authenticator_data": b64(ad), "signature": b64(sig)}}); code != http.StatusOK {
		t.Fatalf("signed approve = %d %v", code, body)
	}
	var status, by, note string
	var mandate bool
	if err := pool.QueryRow(ctx, `SELECT status, decided_by, decision_note, owner_mandate IS NOT NULL AND owner_mandate <> ''
		FROM agent_approvals WHERE id = $1`, a.ID).Scan(&status, &by, &note, &mandate); err != nil {
		t.Fatal(err)
	}
	if status != "approved" || by != "jwt:user:user-owner" || note != "signed off" || !mandate {
		t.Errorf("signed approval: status %q, decided_by %q, decision_note %q, mandate %v; want approved by jwt:user:user-owner, "+
			"\"signed off\", with the owner's mandate", status, by, note, mandate)
	}
}

// B28.317 — the decision record is the workspace's, never the agent's: an agent's own key reads the approvals list, its
// CSV and the one approval without decided_by or decision_note, while the owner's read of the same approval shows both.
// The decline's reason, which the agent is told (B55.18), still reaches it.
func TestB28317_AnAgentsKeyNeverReadsTheDecisionRecord(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28317-agent"
	store, ag := b501Agents(t, pool, ws)
	if _, err := store.SetAgentRules(ctx, ws, ag[0].ID, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	agentKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "k-agent", Scopes: []string{auth.ScopeProxy}}
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	base := "/v1/workspaces/" + ws + "/agents/approvals"
	a, err := store.RequestPaymentApproval(ctx, ws, ag[0].ID, ag[1].ID, 5_000_000, "invoice", "hosting")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := call(owner, http.MethodPost, base+"/"+a.ID+"/deny", `{"reason": "not this month", "note": "private note for the books"}`); code != http.StatusOK {
		t.Fatalf("deny: %d %s", code, body)
	}

	for _, path := range []string{base, base + "?format=csv", base + "/" + a.ID} {
		code, body := call(agentKey, http.MethodGet, path, "")
		if code != http.StatusOK {
			t.Fatalf("agent's key reads %s: %d %s", path, code, body)
		}
		if strings.Contains(body, "private note for the books") || strings.Contains(body, "user-owner") {
			t.Errorf("agent's key reads %s with the decision record: %s", path, body)
		}
		if !strings.Contains(body, "not this month") {
			t.Errorf("agent's key reads %s without the decline's reason, which it is told: %s", path, body)
		}
	}
	_, body := call(owner, http.MethodGet, base+"/"+a.ID, "")
	var one economy.AgentApproval
	if err := json.Unmarshal([]byte(body), &one); err != nil {
		t.Fatal(err)
	}
	if one.DecidedBy != "jwt:user:user-owner" || one.DecisionNote != "private note for the books" {
		t.Errorf("owner reads decided_by %q, decision_note %q; want the record", one.DecidedBy, one.DecisionNote)
	}
}

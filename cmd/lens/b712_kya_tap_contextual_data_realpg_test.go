package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/agentsig"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/kya"
	"github.com/talyvor/lens/internal/kyatap"
)

// B71.2 — the Agentic Consumer Recognition Object carries contextualData, as Visa's Trusted Agent Protocol
// specification lists it between idToken and kid, and it is always empty: Talyvor sends no device, location or other
// consumer data in it. The object's signature covers it, so one changed after signing is refused. Read and sent as
// raw JSON, the way a merchant sees it.
func TestB712_TheConsumerObjectCarriesContextualDataEmptyAndSigned(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b712"
	store := economy.NewDualTokenStore(nil, pool, nil)
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, account_type) VALUES ($1, $1, $1, 'business')`, ws); err != nil {
		t.Fatal(err)
	}
	agent, err := store.CreateAgent(ctx, ws, "Buyer bot", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref,
		verified_name, country, company_number) VALUES ($1, 1, 'contact', 'test', 'completed', 'ref-b712-1', '', '', ''),
		($1, 2, 'company', 'kyb-partner', 'completed', 'ref-b712-2', 'Acme Ltd', 'GB', '01234567')`,
		ws); err != nil {
		t.Fatal(err)
	}
	key, _, err := kya.ParseKey("")
	if err != nil {
		t.Fatal(err)
	}
	svc := kya.New(store, key, time.Hour)
	tap := kyatap.New(svc, key.Derive, agentsig.Store{Pool: pool}, time.Now)
	r := chi.NewRouter()
	mountKYATAPPublicRoutes(r, tap)
	mountKYATAPAgentRoutes(r, tap, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, path string, body []byte) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		if who != nil {
			req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s = %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	tapPath := "/v1/workspaces/" + ws + "/agents/" + agent.ID + "/credential/tap"
	type presented struct {
		SignatureInput  string          `json:"signature_input"`
		Signature       string          `json:"signature"`
		AgenticConsumer json.RawMessage `json:"agentic_consumer"`
	}
	present := func() presented {
		t.Helper()
		body, _ := json.Marshal(kyatap.Request{Authority: "shop.example", Path: "/checkout", Tag: agentsig.TAPTagPay})
		var p presented
		if err := json.Unmarshal(call(owner, tapPath, body), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// verify sends the object with its contextualData replaced by data, as raw JSON.
	verify := func(p presented, data string) kyatap.Result {
		t.Helper()
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(p.AgenticConsumer, &obj); err != nil {
			t.Fatal(err)
		}
		obj["contextualData"] = json.RawMessage(data)
		body, _ := json.Marshal(map[string]any{"authority": "shop.example", "path": "/checkout",
			"signature_input": p.SignatureInput, "signature": p.Signature, "agentic_consumer": obj})
		var res kyatap.Result
		if err := json.Unmarshal(call(nil, kyatap.VerifyPath, body), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}

	p := present()
	raw := string(p.AgenticConsumer)
	t.Run("present and empty", func(t *testing.T) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(p.AgenticConsumer, &obj); err != nil {
			t.Fatal(err)
		}
		data, ok := obj["contextualData"]
		if !ok {
			t.Fatalf("the object has no contextualData, only %d fields", len(obj))
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, data); err != nil || compact.String() != "{}" {
			t.Fatalf("contextualData = %s, want {} (nothing about the person)", data)
		}
	})
	t.Run("in the specification's order", func(t *testing.T) {
		last := -1
		for _, field := range []string{"nonce", "idToken", "contextualData", "kid", "alg", "signature"} {
			at := strings.Index(raw, `"`+field+`":`)
			if at <= last {
				t.Fatalf("%s is at %d, want after %d: out of the specification's order", field, at, last)
			}
			last = at
		}
	})
	t.Run("signed, verifies empty as the specification writes it", func(t *testing.T) {
		if res := verify(p, "{ }"); !res.Valid || res.Tag != agentsig.TAPTagPay {
			t.Fatalf("verify = %+v, want valid", res)
		}
	})
	t.Run("changed after signing is refused", func(t *testing.T) {
		if res := verify(present(), `{"deviceData":{"ip":"203.0.113.7"}}`); res.Valid || !strings.Contains(res.Reason, "signature does not verify") {
			t.Fatalf("verify = %+v, want the object's signature refused", res)
		}
	})
}

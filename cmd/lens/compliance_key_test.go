package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/compliance"
	"github.com/talyvor/lens/internal/stepup"
)

// B30.125 — the web app's compliance key (LENS_COMPLIANCE_KEY) reads the compliance cases and a case file, and takes
// a case action with the operator's name and a fresh step-up code, exactly as the admin key does; every other admin
// route refuses it 403. Driven through the real auth.Manager and the gates main.go mounts.

const testComplianceKey = "narrow-compliance-key-value"

func TestComplianceKey_ReadsCasesAndFreezesBehindStepUp(t *testing.T) {
	pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	am := auth.NewManager(testGlobalKey, pk, nil, nil).
		WithOperatorReadKey(testOperatorReadKey).
		WithComplianceKey(testComplianceKey)
	secret := []byte("0123456789abcdef0123")
	v, err := stepup.New(base32.StdEncoding.EncodeToString(secret), nil)
	if err != nil {
		t.Fatal(err)
	}
	unset, _ := stepup.New("", nil)

	cf := &fakeCaseFile{}
	other := &opSentinel{}
	r := chi.NewRouter()
	r.Get("/v1/admin/compliance/cases", requireAdminOrCompliance(am, newComplianceCasesHandler(cf)))
	r.Get("/v1/admin/compliance/cases/{caseID}", requireAdminOrCompliance(am, newComplianceCaseHandler(cf)))
	r.Post("/v1/admin/compliance/cases/{caseID}/freeze", requireComplianceStepUp(am, v, newComplianceActionHandler(cf, compliance.ActionFreeze)))
	r.Post("/unset/{caseID}/freeze", requireComplianceStepUp(am, unset, newComplianceActionHandler(cf, compliance.ActionFreeze)))
	r.Post("/v1/admin/lxc/grant", requireAdmin(am, other))
	r.Get("/v1/admin/reconciliation", requireAdminOrOperatorRead(am, other))
	r.Post("/v1/admin/money/suspense/{entryID}/assign", requireStepUp(am, v, other))

	do := func(method, path, bearer, code string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"reason":"pending the owner's explanation"}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set(moderatorOperatorHeader, "nicolai")
		if code != "" {
			req.Header.Set(stepUpHeader, code)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	if got, body := do(http.MethodGet, "/v1/admin/compliance/cases", testComplianceKey, ""); got != http.StatusOK || !strings.Contains(body, `"cases"`) {
		t.Fatalf("the compliance key lists the cases: %d %s", got, body)
	}
	if got, body := do(http.MethodGet, "/v1/admin/compliance/cases/cc_1", testComplianceKey, ""); got != http.StatusOK || !strings.Contains(body, `cc_1`) {
		t.Fatalf("the compliance key reads a case file: %d %s", got, body)
	}
	if got, body := do(http.MethodGet, "/v1/admin/compliance/cases", testOperatorReadKey, ""); got == http.StatusOK {
		t.Fatalf("the operator read key reads the cases: %d %s", got, body)
	}

	const freeze = "/v1/admin/compliance/cases/cc_1/freeze"
	if got, body := do(http.MethodPost, freeze, testComplianceKey, ""); got != http.StatusForbidden {
		t.Fatalf("the compliance key freezes with no step-up code: %d %s; want 403", got, body)
	}
	if got, body := do(http.MethodPost, freeze, testComplianceKey, "000000"); got != http.StatusForbidden {
		t.Fatalf("the compliance key freezes with a wrong code: %d %s; want 403", got, body)
	}
	if cf.frozenBy != "" {
		t.Fatalf("a refused request froze the workspace, as %q", cf.frozenBy)
	}
	t0 := time.Now()
	code := stepup.CodeAt(secret, t0)
	got, body := do(http.MethodPost, freeze, testComplianceKey, code)
	if got != http.StatusOK {
		t.Fatalf("the compliance key with a current code: %d %s", got, body)
	}
	var file compliance.File
	if err := json.Unmarshal([]byte(body), &file); err != nil || file.Freeze == nil || file.Freeze.FrozenBy != "nicolai" {
		t.Fatalf("the case file answered = %s (%v); frozen by %q", body, err, cf.frozenBy)
	}
	if got, _ := do(http.MethodPost, freeze, testComplianceKey, code); got != http.StatusForbidden {
		t.Fatalf("the same code again: %d; want 403", got)
	}
	if got, _ := do(http.MethodPost, "/unset/cc_1/freeze", testComplianceKey, code); got != http.StatusServiceUnavailable {
		t.Fatalf("no step-up secret set: %d; want 503", got)
	}

	// Every other admin route refuses it 403: an admin-only write, an operator read, and a step-up action that is not
	// the case file's.
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/admin/lxc/grant"},
		{http.MethodGet, "/v1/admin/reconciliation"},
		{http.MethodPost, "/v1/admin/money/suspense/s_1/assign"},
	} {
		if got, body := do(c.method, c.path, testComplianceKey, "123456"); got != http.StatusForbidden || other.reached {
			t.Fatalf("the compliance key on %s %s: %d %s (reached %v); want 403", c.method, c.path, got, body, other.reached)
		}
	}

	// The admin key still freezes.
	cf.frozenBy = ""
	if got, body := do(http.MethodPost, freeze, testGlobalKey, stepup.CodeAt(secret, t0.Add(30*time.Second))); got != http.StatusOK || cf.frozenBy != "nicolai" {
		t.Fatalf("the admin key with a current code: %d %s; frozen by %q", got, body, cf.frozenBy)
	}
}

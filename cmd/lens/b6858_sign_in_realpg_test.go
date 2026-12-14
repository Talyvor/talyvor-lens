package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/ratelimit"
)

// b6858SignIn is B68.23's people (Ada checked, Carol not) with a phone device each, and a business account that
// registers sites for Sign in with Talyvor, with real sites switched off.
type b6858SignIn struct {
	*b6823People
	biz      string
	keys     signInKeys
	adaPhone *b6821Device
	issuer   string
}

func newB6858SignIn(t *testing.T, ws string) *b6858SignIn {
	t.Helper()
	c := &b6858SignIn{b6823People: newB6823People(t, ws), biz: ws + "-biz", issuer: "https://lens.talyvor.test/signin"}
	_, root, _ := ed25519.GenerateKey(nil)
	c.keys = signInKeys{derive: func(info string) ed25519.PrivateKey {
		sum := sha256.Sum256(append(root.Seed(), info...))
		return ed25519.NewKeyFromSeed(sum[:])
	}, now: time.Now}
	mountSignInPublicRoutes(c.r, c.store, c.keys, signInOpening{limiter: ratelimit.New(nil, nil), livePerSite: 100}, "https://lens.talyvor.test", false)
	mountSignInPersonRoutes(c.r, c.store, false)
	mountSignInOwnerRoutes(c.r, c.store, false)
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspaces (id, name, cache_prefix, account_type) VALUES ($1, 'Paperly Ltd', $1, 'business')`, c.biz); err != nil {
		t.Fatal(err)
	}
	// Ada's identity check confirmed a date of birth 18 years or more before it (StartVerification keeps that yes or no).
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspace_verifications (workspace_id, level, subject, method, status,
		evidence_ref, verified_name, adult) VALUES ($1, 2, 'person', 'test', 'completed', $2, 'Ada Lovelace', true)`, c.ada, "ev-"+c.ada); err != nil {
		t.Fatal(err)
	}
	c.adaPhone = newB6821Device(c.ada)
	c.firstDevice(c.ada, c.adaPhone)
	return c
}

// owner calls as the business account's owner, signed in.
func (c *b6858SignIn) owner(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	return c.as(&auth.AuthContext{WorkspaceID: c.biz, AuthMethod: auth.MethodJWT, UserID: "owner-" + c.biz, Scopes: []string{auth.ScopeKeys}}, method, path, body)
}

func (c *b6858SignIn) site(redirect string) string {
	c.t.Helper()
	code, out := c.owner(http.MethodPost, "/v1/workspaces/"+c.biz+"/signin-sites", `{"name":"Paperly","redirect_uris":["`+redirect+`"]}`)
	if code != http.StatusCreated || out["test"] != true {
		c.t.Fatalf("register a test site = %d %v", code, out)
	}
	return out["client_id"].(string)
}

// public calls an unauthenticated route and answers the code, the Location and the body.
func (c *b6858SignIn) public(method, path, contentType, body string) (int, string, map[string]any) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, w.Header().Get("Location"), out
}

type b6858Flow struct{ request, wait, verifier, redirect string }

// authorize is the site sending a browser to Lens, with a fresh PKCE verifier.
func (c *b6858SignIn) authorize(site, redirect string) b6858Flow {
	c.t.Helper()
	f := b6858Flow{verifier: strings.Repeat("v", 30) + site[4:24], redirect: redirect}
	sum := sha256.Sum256([]byte(f.verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {site}, "redirect_uri": {redirect}, "scope": {"openid profile"},
		"state": {"st-1"}, "nonce": {"n-1"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	code, loc, out := c.public(http.MethodGet, "/signin/authorize?"+q.Encode(), "", "")
	page, frag, _ := strings.Cut(loc, "#")
	params, _ := url.ParseQuery(frag)
	f.request, f.wait = params.Get("request"), params.Get("wait")
	if code != http.StatusFound || page != signInPageBase || !strings.HasPrefix(f.request, "sir_") || f.wait == "" {
		c.t.Fatalf("authorize = %d %q %v, want the page with the request and the wait token in its fragment", code, loc, out)
	}
	return f
}

func (c *b6858SignIn) approve(user string, d *b6821Device, f b6858Flow, site string) (int, map[string]any) {
	c.t.Helper()
	sig := ed25519.Sign(d.priv, economy.SignInApprovalMessage(f.request, site, f.redirect))
	return c.call(user, http.MethodPost, "/v1/signin/requests/"+f.request+"/approve",
		`{"device_id":"`+d.id+`","signature":"`+base64.RawURLEncoding.EncodeToString(sig)+`"}`)
}

func (c *b6858SignIn) waitOn(f b6858Flow) map[string]any {
	c.t.Helper()
	code, _, out := c.public(http.MethodPost, "/signin/requests/"+f.request+"/wait", "application/json", `{"wait":"`+f.wait+`"}`)
	if code != http.StatusOK {
		c.t.Fatalf("wait = %d %v", code, out)
	}
	return out
}

// code runs a sign-in to site through Ada's approval and answers the code the browser is sent back with.
func (c *b6858SignIn) code(site, redirect string) (b6858Flow, string) {
	c.t.Helper()
	f := c.authorize(site, redirect)
	if code, out := c.approve(c.ada, c.adaPhone, f, site); code != http.StatusOK {
		c.t.Fatalf("approve = %d %v", code, out)
	}
	back, err := url.Parse(c.waitOn(f)["redirect_to"].(string))
	if err != nil || back.Query().Get("code") == "" {
		c.t.Fatalf("redirect_to = %v", back)
	}
	return f, back.Query().Get("code")
}

func (c *b6858SignIn) token(site string, f b6858Flow, code, verifier string) (int, map[string]any) {
	c.t.Helper()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {site}, "redirect_uri": {f.redirect}}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	status, _, out := c.public(http.MethodPost, "/signin/token", "application/x-www-form-urlencoded", form.Encode())
	return status, out
}

func (c *b6858SignIn) userinfo(access string) int {
	c.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/signin/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	return w.Code
}

// idClaims checks idToken's ES256 signature against the published keys and answers its claims.
func (c *b6858SignIn) idClaims(idToken string) jwt.MapClaims {
	c.t.Helper()
	keys, err := c.keys.published()
	if err != nil {
		c.t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(idToken, claims, func(tok *jwt.Token) (any, error) {
		key, err := c.keys.key(c.keys.period())
		if err != nil || tok.Header["kid"] != keys[0]["kid"] {
			return nil, err
		}
		return &key.priv.PublicKey, nil
	}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(c.issuer), jwt.WithExpirationRequired())
	if err != nil {
		c.t.Fatalf("the ID token does not verify against the published key: %v", err)
	}
	return claims
}

// B68.58 — a registered test site gets a code only after the person's signed approval on the phone; the phone reads
// exactly what the site gets; a wrong redirect is refused without a redirect; the token holds only the name and the
// checked-adult yes or no under a subject of that site's own, signed with the published key.
func TestB6858_ATestSiteGetsACodeOnlyAfterTheSignedApproval(t *testing.T) {
	t.Parallel()
	c := newB6858SignIn(t, "ws-b6858-flow")
	const back = "https://paperly.example/auth/talyvor"
	site := c.site(back)

	q := url.Values{"response_type": {"code"}, "client_id": {site}, "redirect_uri": {"https://evil.example/cb"}, "scope": {"openid"},
		"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"}}
	if code, loc, out := c.public(http.MethodGet, "/signin/authorize?"+q.Encode(), "", ""); code != http.StatusBadRequest || loc != "" || out["error"] != "invalid_client" {
		t.Fatalf("a redirect the site did not register = %d %q %v, want 400 invalid_client and no redirect", code, loc, out)
	}
	q.Set("redirect_uri", back)
	q.Set("scope", "openid email")
	if code, _, out := c.public(http.MethodGet, "/signin/authorize?"+q.Encode(), "", ""); code != http.StatusBadRequest || out["error"] != "invalid_scope" {
		t.Fatalf("asking for an email = %d %v, want 400 invalid_scope", code, out)
	}

	f := c.authorize(site, back)
	if out := c.waitOn(f); out["status"] != "waiting" || out["redirect_to"] != nil {
		t.Fatalf("the browser before the approval = %v, want waiting with no code", out)
	}
	code, ask := c.call(c.ada, http.MethodGet, "/v1/signin/requests/"+f.request, "")
	gets, _ := ask["gets"].(map[string]any)
	if code != http.StatusOK || ask["site"] != "Paperly" || ask["host"] != "paperly.example" || gets["name"] != "Ada" || gets["checked_adult"] != true {
		t.Fatalf("the phone reads the scanned sign-in = %d %v", code, ask)
	}
	wrong := f
	wrong.redirect = "https://paperly.example/elsewhere"
	if code, out := c.approve(c.ada, c.adaPhone, wrong, site); code != http.StatusForbidden {
		t.Fatalf("a signature over another address = %d %v, want 403", code, out)
	}
	if out := c.waitOn(f); out["status"] != "waiting" {
		t.Fatalf("the browser after a refused signature = %v, want still waiting", out)
	}
	if code, out := c.approve(c.ada, c.adaPhone, f, site); code != http.StatusOK {
		t.Fatalf("approve with the phone's signature = %d %v", code, out)
	}
	if code, out := c.approve(c.ada, c.adaPhone, f, site); code != http.StatusGone {
		t.Fatalf("approve the same sign-in again = %d %v, want 410", code, out)
	}
	if out := c.waitOn(f); out["status"] != "approved" || !strings.HasPrefix(out["redirect_to"].(string), back+"?code=sic_") {
		t.Fatalf("the browser after the approval = %v, want its code", out)
	}
	if out := c.waitOn(f); out["status"] != "done" || out["redirect_to"] != nil {
		t.Fatalf("the browser looking again = %v, want done and no second code", out)
	}
	if code, _, out := c.public(http.MethodPost, "/signin/requests/"+f.request+"/wait", "application/json", `{"wait":"siw_someone-else"}`); code != http.StatusNotFound {
		t.Fatalf("another browser waiting on the code it saw = %d %v, want 404", code, out)
	}

	f2, sic := c.code(site, back)
	status, tok := c.token(site, f2, sic, f2.verifier)
	if status != http.StatusOK || tok["token_type"] != "Bearer" {
		t.Fatalf("swap the code = %d %v", status, tok)
	}
	claims := c.idClaims(tok["id_token"].(string))
	if claims["aud"] != site || claims["name"] != "Ada" || claims["checked_adult"] != true || claims["nonce"] != "n-1" || claims["sub"] == "" {
		t.Fatalf("ID token = %v", claims)
	}
	for k := range claims {
		if !map[string]bool{"iss": true, "sub": true, "aud": true, "exp": true, "iat": true, "auth_time": true, "nonce": true, "name": true, "checked_adult": true}[k] {
			t.Fatalf("the ID token carries %q: a site gets only the name and the checked-adult yes or no", k)
		}
	}
	if strings.Contains(claims["sub"].(string), c.ada) {
		t.Fatalf("sub %q names the person's own id", claims["sub"])
	}

	other := c.site("http://localhost:3000/cb")
	f3, sic3 := c.code(other, "http://localhost:3000/cb")
	_, tok3 := c.token(other, f3, sic3, f3.verifier)
	if sub3 := c.idClaims(tok3["id_token"].(string))["sub"]; sub3 == claims["sub"] || sub3 == "" {
		t.Fatalf("two sites got the same subject %v for one person", sub3)
	}
}

// B68.58 — a reused code and a missing PKCE verifier are refused, and a reused code revokes what the first swap gave.
func TestB6858_AReusedCodeAndAMissingVerifierAreRefused(t *testing.T) {
	t.Parallel()
	c := newB6858SignIn(t, "ws-b6858-code")
	const back = "https://paperly.example/cb"
	site := c.site(back)

	f, sic := c.code(site, back)
	if status, out := c.token(site, f, sic, ""); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("swap without the code_verifier = %d %v, want invalid_grant", status, out)
	}
	if status, out := c.token(site, f, sic, f.verifier); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("the same code after a refused swap = %d %v, want invalid_grant: a code is used once", status, out)
	}

	f, sic = c.code(site, back)
	status, tok := c.token(site, f, sic, f.verifier)
	if status != http.StatusOK || c.userinfo(tok["access_token"].(string)) != http.StatusOK {
		t.Fatalf("swap the code = %d %v", status, tok)
	}
	if status, out := c.token(site, f, sic, f.verifier); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("swap the code again = %d %v, want invalid_grant", status, out)
	}
	if code := c.userinfo(tok["access_token"].(string)); code != http.StatusUnauthorized {
		t.Fatalf("userinfo after the code was reused = %d, want 401", code)
	}
}

// B68.58 — the person removes a site from You at once: its access token and a code not yet swapped stop working.
// While real sites are switched off, a real site is neither registered nor signed in to.
func TestB6858_RemovingTheSiteRevokesAndRealSitesAreRefused(t *testing.T) {
	t.Parallel()
	c := newB6858SignIn(t, "ws-b6858-remove")
	const back = "https://paperly.example/cb"
	site := c.site(back)

	f, sic := c.code(site, back)
	_, tok := c.token(site, f, sic, f.verifier)
	pending, pendingCode := c.code(site, back)
	code, list := c.call(c.ada, http.MethodGet, "/v1/signin/sites", "")
	if sites := list["sites"].([]any); code != http.StatusOK || len(sites) != 1 || sites[0].(map[string]any)["host"] != "paperly.example" {
		t.Fatalf("You lists the sites = %d %v", code, list)
	}
	if code, out := c.call(c.ada, http.MethodDelete, "/v1/signin/sites/"+site, ""); code != http.StatusNoContent {
		t.Fatalf("remove the site = %d %v", code, out)
	}
	if code := c.userinfo(tok["access_token"].(string)); code != http.StatusUnauthorized {
		t.Fatalf("userinfo after the person removed the site = %d, want 401", code)
	}
	if status, out := c.token(site, pending, pendingCode, pending.verifier); status != http.StatusBadRequest {
		t.Fatalf("a code not yet swapped when the site was removed = %d %v, want invalid_grant", status, out)
	}
	if _, list = c.call(c.ada, http.MethodGet, "/v1/signin/sites", ""); len(list["sites"].([]any)) != 0 {
		t.Fatalf("You after removing = %v, want no sites", list)
	}

	code, out := c.owner(http.MethodPost, "/v1/workspaces/"+c.biz+"/signin-sites", `{"name":"Paperly","redirect_uris":["https://paperly.com/cb"]}`)
	if code != http.StatusForbidden {
		t.Fatalf("register a real site while real sites are off = %d %v, want 403", code, out)
	}
	// A real site registered while they were on is refused once they are off again.
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO sign_in_sites (id, workspace_id, name, redirect_uris, test, pairwise_salt)
		VALUES ('sis_real', $1, 'Paperly', ARRAY['https://paperly.com/cb'], false, '\x00')`, c.biz); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"response_type": {"code"}, "client_id": {"sis_real"}, "redirect_uri": {"https://paperly.com/cb"}, "scope": {"openid"},
		"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"}}
	if code, loc, out := c.public(http.MethodGet, "/signin/authorize?"+q.Encode(), "", ""); code != http.StatusForbidden || loc != "" {
		t.Fatalf("sign in to a real site while real sites are off = %d %q %v, want 403", code, loc, out)
	}
}

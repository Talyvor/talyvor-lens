package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/ratelimit"
)

// sign_in_handler.go — B68.58: SIGN IN WITH TALYVOR FOR OTHER SITES (internal/economy/sign_in.go).
//
// Lens is an OpenID Connect provider at the issuer <public URL>/signin: authorization code with PKCE (S256) only, a
// public client (token_endpoint_auth_method none), a pairwise subject per site, ID tokens signed ES256 with a key Lens
// derives anew every signInKeyPeriod and publishes at its jwks_uri with the one before it.
//
//	GET  /signin/.well-known/openid-configuration  discovery
//	GET  /signin/jwks                              the keys ID tokens are signed with
//	GET  /signin/authorize                         a site's authorization request: opens a sign-in and sends the
//	                                               browser to the page that shows its code; an error is answered here,
//	                                               never by a redirect before the person approved (B67.1); 429 over
//	                                               the public limiter for the caller's address, or while the site has
//	                                               as many sign-ins waiting as it may (B68.93)
//	POST /signin/requests/{requestID}/wait         the asking browser: {"wait"} — waiting, refused or expired, or
//	                                               approved with redirect_to carrying the code, once
//	POST /signin/token                             the site: the code, its client_id and redirect_uri and the PKCE
//	                                               code_verifier — an ID token and an access token for userinfo
//	GET  /signin/userinfo                          the access token: sub, name and checked_adult
//
// The person, signed in with their own session (their phone):
//
//	GET    /v1/signin/requests/{requestID}          the scanned sign-in: the site, its host and logo, the asking
//	                                                device, where and when, and exactly what the site gets
//	POST   /v1/signin/requests/{requestID}/approve  {"device_id", "signature"}: their phone's chat device over
//	                                                economy.SignInApprovalMessage (Face ID); used or expired 410
//	POST   /v1/signin/requests/{requestID}/refuse   "Cancel": the browser goes back to the site told no
//	GET    /v1/signin/sites                         the sites they signed in to (You)
//	DELETE /v1/signin/sites/{siteID}                removes one at once: its codes and tokens stop
//
// A business account's owner, signed in: POST, GET /v1/workspaces/{wsID}/signin-sites and DELETE …/{siteID}.
// Logs counts and ids only, never a name, a code or a token.

// signInPageBase is the page on the web that shows a sign-in's code for the phone to scan, and waits on it.
var signInPageBase = "https://app.talyvor.com/sign-in-with-talyvor"

const (
	signInKeyPeriod = 30 * 24 * time.Hour
	signInIDTTL     = 5 * time.Minute
)

// signInScopes is every scope a site may ask for: openid, and profile for the name. Never an email or a phone.
var signInScopes = []string{"openid", "profile"}

type signInBank interface {
	RegisterSignInSite(ctx context.Context, workspaceID string, in economy.SignInSiteRequest, realSites bool) (economy.SignInSite, error)
	ListSignInSites(ctx context.Context, workspaceID string) ([]economy.SignInSite, error)
	RemoveSignInSite(ctx context.Context, workspaceID, siteID string) error
	BeginSignIn(ctx context.Context, in economy.SignInBegin, realSites bool) (string, string, error)
	SignInRequestFor(ctx context.Context, userID, requestID string) (economy.SignInAsk, error)
	ApproveSignIn(ctx context.Context, workspaceID, userID, requestID string, approval economy.ChatDeviceApproval, realSites bool) error
	RefuseSignIn(ctx context.Context, workspaceID, userID, requestID string) error
	WaitSignIn(ctx context.Context, requestID, waitToken string) (economy.SignInWait, error)
	RedeemSignInCode(ctx context.Context, code, clientID, redirectURI, verifier string, realSites bool) (economy.SignInGrant, error)
	SignInUserinfo(ctx context.Context, accessToken string, realSites bool) (economy.SignInGrant, error)
	PersonSignInSites(ctx context.Context, userID string) ([]economy.PersonSignInSite, error)
	RemovePersonSignInSite(ctx context.Context, workspaceID, userID, siteID string) error
}

// signInKeys are the ES256 keys ID tokens are signed with: one per signInKeyPeriod, each derived from Lens's signing
// key (kya.Key.Derive), so none is stored and a new one takes over on its own.
type signInKeys struct {
	derive func(info string) ed25519.PrivateKey
	now    func() time.Time
}

type signInKey struct {
	kid  string
	priv *ecdsa.PrivateKey
	jwk  map[string]string
}

func (k signInKeys) key(period int64) (signInKey, error) {
	for try := 0; try < 8; try++ {
		seed := k.derive("talyvor/sign-in/es256/v1/" + strconv.FormatInt(period, 10) + "/" + strconv.Itoa(try)).Seed()
		priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seed)
		if err != nil {
			continue // a seed at or past the curve's order, about once in 2^32
		}
		pub, err := priv.PublicKey.Bytes()
		if err != nil {
			return signInKey{}, err
		}
		x, y := base64.RawURLEncoding.EncodeToString(pub[1:33]), base64.RawURLEncoding.EncodeToString(pub[33:])
		sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + x + `","y":"` + y + `"}`)) // RFC 7638
		kid := base64.RawURLEncoding.EncodeToString(sum[:])
		return signInKey{kid: kid, priv: priv, jwk: map[string]string{"kty": "EC", "crv": "P-256", "x": x, "y": y, "kid": kid, "alg": "ES256", "use": "sig"}}, nil
	}
	return signInKey{}, errors.New("sign-in: no signing key for this period")
}

func (k signInKeys) period() int64 { return k.now().Unix() / int64(signInKeyPeriod/time.Second) }

// published is the key signing now, then the one before it, whose tokens may still be read.
func (k signInKeys) published() ([]map[string]string, error) {
	out := []map[string]string{}
	for _, p := range []int64{k.period(), k.period() - 1} {
		key, err := k.key(p)
		if err != nil {
			return nil, err
		}
		out = append(out, key.jwk)
	}
	return out, nil
}

// idToken is the ID token for g, issued by issuer to the site g is for.
func (k signInKeys) idToken(issuer string, g economy.SignInGrant) (string, error) {
	key, err := k.key(k.period())
	if err != nil {
		return "", err
	}
	now := k.now()
	claims := jwt.MapClaims{"iss": issuer, "sub": g.Subject, "aud": g.SiteID, "iat": now.Unix(), "exp": now.Add(signInIDTTL).Unix(),
		"auth_time": g.AuthTime.Unix(), "name": g.Name, "checked_adult": g.CheckedAdult}
	if g.Nonce != "" {
		claims["nonce"] = g.Nonce
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = key.kid
	return tok.SignedString(key.priv)
}

func writeSignInErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrSignInSiteInvalid):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrSignInRealSitesOff), errors.Is(err, economy.ErrSignInBusinessOnly):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrSignInSiteNotFound), errors.Is(err, economy.ErrSignInRequestNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrSignInRequestGone):
		writeJSONErr(w, http.StatusGone, err.Error())
	case errors.Is(err, economy.ErrChatProfileNeeded):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writeChatDeviceErr(w, err)
	}
}

// signInRedirect is redirectURI with params added to its query, and iss (RFC 9207).
func signInRedirect(redirectURI string, params url.Values) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return ""
	}
	q := u.Query()
	for k, v := range params {
		if v[0] != "" {
			q.Set(k, v[0])
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// signInOpening limits how sign-ins are opened (B68.93): each /signin/authorize counts against the public limiter in a
// bucket of its own for the caller's address, and a site has at most livePerSite waiting at once.
type signInOpening struct {
	limiter     *ratelimit.Limiter
	livePerSite int
}

func mountSignInPublicRoutes(r chi.Router, bank signInBank, keys signInKeys, open signInOpening, publicURL string, realSites bool) {
	issuer := strings.TrimRight(publicURL, "/") + "/signin"
	r.Get("/signin/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		writeJSONOK(w, http.StatusOK, map[string]any{
			"issuer":                                         issuer,
			"authorization_endpoint":                         issuer + "/authorize",
			"token_endpoint":                                 issuer + "/token",
			"userinfo_endpoint":                              issuer + "/userinfo",
			"jwks_uri":                                       issuer + "/jwks",
			"response_types_supported":                       []string{"code"},
			"response_modes_supported":                       []string{"query"},
			"grant_types_supported":                          []string{"authorization_code"},
			"subject_types_supported":                        []string{"pairwise"},
			"id_token_signing_alg_values_supported":          []string{"ES256"},
			"scopes_supported":                               signInScopes,
			"claims_supported":                               []string{"iss", "sub", "aud", "exp", "iat", "auth_time", "nonce", "name", "checked_adult"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	r.Get("/signin/jwks", func(w http.ResponseWriter, _ *http.Request) {
		set, err := keys.published()
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		writeJSONOK(w, http.StatusOK, map[string]any{"keys": set})
	})

	r.Get("/signin/authorize", func(w http.ResponseWriter, req *http.Request) {
		if res := open.limiter.Check(req.Context(), "", "signin-authorize:ip:"+ratelimit.ClientIP(req)); !res.Allowed {
			ratelimit.WriteRejected(w, "", res) // never a redirect
			return
		}
		q := req.URL.Query()
		scopes := strings.Fields(q.Get("scope"))
		switch {
		case q.Get("response_type") != "code":
			oauthErr(w, http.StatusBadRequest, "unsupported_response_type", "only response_type=code")
			return
		case !slices.Contains(scopes, "openid"):
			oauthErr(w, http.StatusBadRequest, "invalid_scope", "scope must include openid")
			return
		case slices.ContainsFunc(scopes, func(s string) bool { return !slices.Contains(signInScopes, s) }):
			oauthErr(w, http.StatusBadRequest, "invalid_scope", "a site gets only the person's name and whether they are a checked adult: scope is openid, with profile")
			return
		case q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43:
			oauthErr(w, http.StatusBadRequest, "invalid_request", "PKCE with code_challenge_method=S256 is required")
			return
		case q.Get("request") != "" || q.Get("request_uri") != "":
			oauthErr(w, http.StatusBadRequest, "request_not_supported", "request objects are not supported")
			return
		}
		id, wait, err := bank.BeginSignIn(req.Context(), economy.SignInBegin{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"),
			State: q.Get("state"), Nonce: q.Get("nonce"), CodeChallenge: q.Get("code_challenge"), Device: browserDevice(req.UserAgent()),
			Where: clientIP(req), LivePerSite: open.livePerSite}, realSites)
		switch {
		case errors.Is(err, economy.ErrSignInClient):
			oauthErr(w, http.StatusBadRequest, "invalid_client", err.Error()) // never redirect to an address the site did not register
			return
		case errors.Is(err, economy.ErrSignInBusy):
			w.Header().Set("Retry-After", strconv.Itoa(int(economy.SignInRequestTTL.Seconds())))
			oauthErr(w, http.StatusTooManyRequests, "temporarily_unavailable", err.Error())
			return
		case errors.Is(err, economy.ErrSignInRealSitesOff):
			oauthErr(w, http.StatusForbidden, "access_denied", err.Error())
			return
		case errors.Is(err, economy.ErrSignInSiteInvalid):
			oauthErr(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		case err != nil:
			oauthErr(w, http.StatusInternalServerError, "server_error", "the sign-in could not be opened")
			return
		}
		slog.Info("sign in with talyvor: asked", "site", q.Get("client_id"))
		// Both ride in the fragment: the browser's page reads them, and no server log ever does.
		http.Redirect(w, req, signInPageBase+"#request="+url.QueryEscape(id)+"&wait="+url.QueryEscape(wait), http.StatusFound)
	})

	r.Post("/signin/requests/{requestID}/wait", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Wait string `json:"wait"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10)).Decode(&in); err != nil || in.Wait == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"wait": "<the token from the page's address>"}`)
			return
		}
		st, err := bank.WaitSignIn(req.Context(), chi.URLParam(req, "requestID"), in.Wait)
		if err != nil {
			writeSignInErr(w, err)
			return
		}
		out := map[string]any{"status": st.Status}
		switch st.Status {
		case "approved":
			out["redirect_to"] = signInRedirect(st.RedirectURI, url.Values{"code": {st.Code}, "state": {st.State}, "iss": {issuer}})
		case "refused":
			out["redirect_to"] = signInRedirect(st.RedirectURI, url.Values{"error": {"access_denied"}, "state": {st.State}, "iss": {issuer}})
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONOK(w, http.StatusOK, out)
	})

	r.Post("/signin/token", func(w http.ResponseWriter, req *http.Request) {
		req.Body = http.MaxBytesReader(w, req.Body, 16<<10)
		if err := req.ParseForm(); err != nil {
			oauthErr(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
			return
		}
		f := req.PostForm
		if f.Get("grant_type") != "authorization_code" {
			oauthErr(w, http.StatusBadRequest, "unsupported_grant_type", "only grant_type=authorization_code")
			return
		}
		g, err := bank.RedeemSignInCode(req.Context(), f.Get("code"), f.Get("client_id"), f.Get("redirect_uri"), f.Get("code_verifier"), realSites)
		if errors.Is(err, economy.ErrSignInGrant) {
			slog.Info("sign in with talyvor: code refused", "site", f.Get("client_id"))
			oauthErr(w, http.StatusBadRequest, "invalid_grant", err.Error())
			return
		}
		if err != nil {
			oauthErr(w, http.StatusInternalServerError, "server_error", "the code could not be swapped")
			return
		}
		idToken, err := keys.idToken(issuer, g)
		if err != nil {
			oauthErr(w, http.StatusInternalServerError, "server_error", "the ID token could not be signed")
			return
		}
		slog.Info("sign in with talyvor: signed in", "site", g.SiteID)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeJSONOK(w, http.StatusOK, map[string]any{"access_token": g.AccessToken, "token_type": "Bearer",
			"expires_in": int(economy.SignInAccessTTL.Seconds()), "id_token": idToken, "scope": strings.Join(signInScopes, " ")})
	})

	userinfo := func(w http.ResponseWriter, req *http.Request) {
		tok, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			w.Header().Set("WWW-Authenticate", `Bearer`)
			writeJSONErr(w, http.StatusUnauthorized, "an access token from /signin/token is required")
			return
		}
		g, err := bank.SignInUserinfo(req.Context(), tok, realSites)
		if errors.Is(err, economy.ErrSignInToken) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeJSONErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "userinfo could not be read")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONOK(w, http.StatusOK, map[string]any{"sub": g.Subject, "name": g.Name, "checked_adult": g.CheckedAdult})
	}
	r.Get("/signin/userinfo", userinfo)
	r.Post("/signin/userinfo", userinfo)
}

func mountSignInPersonRoutes(r chi.Router, bank signInBank, realSites bool) {
	r.Get("/v1/signin/requests/{requestID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		a, err := bank.SignInRequestFor(req.Context(), user, chi.URLParam(req, "requestID"))
		if err != nil {
			writeSignInErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, a)
	}))
	r.Post("/v1/signin/requests/{requestID}/approve", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in economy.ChatDeviceApproval
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil || in.DeviceID == "" || in.Signature == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "signature"}, base64url`)
			return
		}
		if err := bank.ApproveSignIn(req.Context(), ws, user, chi.URLParam(req, "requestID"), in, realSites); err != nil {
			slog.Info("sign in with talyvor: approval refused", "workspace_id", ws, "status", "refused")
			writeSignInErr(w, err)
			return
		}
		slog.Info("sign in with talyvor: approved", "workspace_id", ws)
		writeJSONOK(w, http.StatusOK, map[string]string{"status": "approved"})
	}))
	r.Post("/v1/signin/requests/{requestID}/refuse", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		if err := bank.RefuseSignIn(req.Context(), ws, user, chi.URLParam(req, "requestID")); err != nil {
			writeSignInErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]string{"status": "refused"})
	}))
	r.Get("/v1/signin/sites", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		sites, err := bank.PersonSignInSites(req.Context(), user)
		if err != nil {
			writeSignInErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"sites": sites})
	}))
	r.Delete("/v1/signin/sites/{siteID}", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		if err := bank.RemovePersonSignInSite(req.Context(), ws, user, chi.URLParam(req, "siteID")); err != nil {
			writeSignInErr(w, err)
			return
		}
		slog.Info("sign in with talyvor: site removed by its person", "workspace_id", ws)
		w.WriteHeader(http.StatusNoContent)
	}))
}

// mountSignInOwnerRoutes is the business account's owner registering, listing and removing its sites: their own
// signed-in session only, as for keys (keyOwnerOnly), since a site is given its people's names.
func mountSignInOwnerRoutes(r chi.Router, bank signInBank, realSites bool) {
	const base = "/v1/workspaces/{wsID}/signin-sites"
	own := func(next func(w http.ResponseWriter, req *http.Request, ws string)) http.HandlerFunc {
		return keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
			ws := chi.URLParam(req, "wsID")
			if actx := auth.GetAuthContext(req.Context()); actx == nil || actx.WorkspaceID != ws {
				writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, signed in, registers its sites")
				return
			}
			next(w, req, ws)
		})
	}
	r.Post(base, own(func(w http.ResponseWriter, req *http.Request, ws string) {
		var in economy.SignInSiteRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"name", "logo_url", "redirect_uris"}`)
			return
		}
		site, err := bank.RegisterSignInSite(req.Context(), ws, in, realSites)
		if err != nil {
			writeSignInErr(w, err)
			return
		}
		slog.Info("sign in with talyvor: site registered", "workspace_id", ws, "site", site.ID, "test", site.Test)
		writeJSONOK(w, http.StatusCreated, site)
	}))
	r.Get(base, own(func(w http.ResponseWriter, req *http.Request, ws string) {
		sites, err := bank.ListSignInSites(req.Context(), ws)
		if err != nil {
			writeSignInErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"sites": sites, "real_sites": realSites})
	}))
	r.Delete(base+"/{siteID}", own(func(w http.ResponseWriter, req *http.Request, ws string) {
		if err := bank.RemoveSignInSite(req.Context(), ws, chi.URLParam(req, "siteID")); err != nil {
			writeSignInErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

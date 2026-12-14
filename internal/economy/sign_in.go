package economy

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// sign_in.go — B68.58: SIGN IN WITH TALYVOR FOR OTHER SITES (an OpenID Connect provider, Talyvor Chat Phase 5).
//
// A business account's owner registers a site: its name, its logo and the exact addresses a sign-in returns to. The
// site sends a person's browser to Lens with a PKCE challenge; Lens opens a sign-in request, valid SignInRequestTTL,
// and the browser shows its id as a code. The person scans it with their phone, which reads the site, the device and
// where it asked from, and exactly what the site gets: their name, and whether they are a checked adult (a yes or no
// from the identity check, never a document, a date or a number). They approve with a signature by their phone's chat
// device over SignInApprovalMessage (Face ID unlocks it), or refuse. Only then does the asking browser — and only it,
// by a token of its own — get a code, good once and for SignInCodeTTL, which the site swaps with its PKCE verifier for
// an ID token. The person is named to each site by a subject of that site's own, so two sites can't match a person.
// The person removes a site from You at once: its codes and tokens stop working there and then.
//
// Real sites stay switched off until the privacy text covers giving another company a person's name and adult status:
// while they are, a site is registered and signed in to only when every address it returns to is on a loopback or a
// reserved test host (signInTestHost).

const (
	// SignInRequestTTL is how long a sign-in can be approved: the code on the browser's 2 minutes, as B68.55's.
	SignInRequestTTL = 2 * time.Minute
	// SignInCodeTTL is how long the code the browser is sent back with can be swapped, once.
	SignInCodeTTL = 60 * time.Second
	// SignInAccessTTL is how long the access token beside the ID token reads userinfo.
	SignInAccessTTL = 5 * time.Minute

	signInSiteNameMax  = 60
	signInURLMax       = 512
	signInRedirectsMax = 10
	signInParamMax     = 512
)

var (
	// ErrSignInSiteInvalid is a site that can't be registered as given.
	ErrSignInSiteInvalid = errors.New("economy: sign-in site")
	// ErrSignInRealSitesOff is a real site while real sites are switched off.
	ErrSignInRealSitesOff = errors.New("economy: Sign in with Talyvor works only for test sites for now: every address must be on localhost or a test domain (.test, .example, .localhost)")
	// ErrSignInBusinessOnly is a personal account registering a site.
	ErrSignInBusinessOnly = errors.New("economy: only a business account registers a site for Sign in with Talyvor")
	// ErrSignInSiteNotFound is no such site of the caller's.
	ErrSignInSiteNotFound = errors.New("economy: no such site")
	// ErrSignInBusy is a site with as many sign-ins waiting as it may have at once (B68.93): never redirected to.
	ErrSignInBusy = errors.New("economy: this site has as many sign-ins waiting as it may have at once; try again in a few minutes")
	// ErrSignInClient is an unknown or removed site, or an address it did not register: never redirected to.
	ErrSignInClient = errors.New("economy: unknown site, or an address it did not register")
	// ErrSignInRequestNotFound is no such sign-in request.
	ErrSignInRequestNotFound = errors.New("economy: no such sign-in")
	// ErrSignInRequestGone is a sign-in already approved or refused, or whose 2 minutes are over.
	ErrSignInRequestGone = errors.New("economy: this sign-in was used or has expired: start again on the site")
	// ErrSignInGrant is a code that is unknown, used, expired, for another site or address, or without its verifier.
	ErrSignInGrant = errors.New("economy: the code is not valid")
	// ErrSignInToken is an access token that is unknown, expired or revoked.
	ErrSignInToken = errors.New("economy: the access token is not valid")
)

// SignInSite is a site registered by a business account, as its owner reads it.
type SignInSite struct {
	ID           string     `json:"client_id"`
	Name         string     `json:"name"`
	LogoURL      string     `json:"logo_url"`
	RedirectURIs []string   `json:"redirect_uris"`
	Test         bool       `json:"test"`
	CreatedAt    time.Time  `json:"created_at"`
	RemovedAt    *time.Time `json:"removed_at,omitempty"`
}

// SignInSiteRequest is a site to register.
type SignInSiteRequest struct {
	Name         string   `json:"name"`
	LogoURL      string   `json:"logo_url"`
	RedirectURIs []string `json:"redirect_uris"`
}

// SignInBegin is what a site's authorization request asked for, and the browser that asked.
type SignInBegin struct {
	ClientID, RedirectURI, State, Nonce, CodeChallenge string
	Device, Where                                      string
	// LivePerSite is how many of a site's sign-ins may wait at once, unexpired and undecided (B68.93,
	// LENS_SIGN_IN_LIVE_PER_SITE): one more is refused with ErrSignInBusy, and none at all when it is 0.
	LivePerSite int
}

// SignInAsk is a sign-in request as the person's phone reads it after scanning: the site, the asking browser, and
// exactly what the site gets.
type SignInAsk struct {
	ID     string `json:"request_id"`
	SiteID string `json:"client_id"`
	Site   string `json:"site"` // the name its owner registered
	Host   string `json:"host"` // where the browser goes back to, as "paperly.example"
	// RedirectURI is that address exactly as the site registered and asked for it: the phone shows Host and signs
	// this, in SignInApprovalMessage (B68.97).
	RedirectURI string    `json:"redirect_uri"`
	LogoURL     string    `json:"logo_url"` // "" when none
	Device      string    `json:"device"`   // the browser and computer that asked
	Where       string    `json:"where"`    // the address it asked from, as Lens saw it
	AskedAt     time.Time `json:"asked_at"` // when
	ExpiresAt   time.Time `json:"expires_at"`
	Status      string    `json:"status"` // waiting, approved, refused or expired
	Gets        struct {
		Name         string `json:"name"`          // the name the person shows; "" while they have none
		CheckedAdult bool   `json:"checked_adult"` // whether their identity check confirmed them 18 or over
	} `json:"gets"`
}

// SignInWait is what the asking browser reads: waiting, refused, expired, or approved with the code it goes back with.
type SignInWait struct {
	Status      string `json:"status"` // waiting, approved, refused, expired or done (the code was handed out already)
	RedirectURI string `json:"-"`
	State       string `json:"-"`
	Code        string `json:"-"`
}

// SignInGrant is what a site learns of the person, once per code or access token.
type SignInGrant struct {
	SiteID       string
	Subject      string // the person, as this site alone names them
	Name         string
	CheckedAdult bool
	Nonce        string
	AuthTime     time.Time
	AccessToken  string // only from RedeemSignInCode
}

// PersonSignInSite is a site the person signed in to, as You lists it.
type PersonSignInSite struct {
	ID      string    `json:"client_id"`
	Name    string    `json:"name"`
	Host    string    `json:"host"`
	LogoURL string    `json:"logo_url"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

// SignInApprovalMessage is what the phone's chat device signs, with its MLS signature key (Ed25519), to sign its person
// in to siteID through request requestID, sent back to redirectURI.
func SignInApprovalMessage(requestID, siteID, redirectURI string) []byte {
	return []byte("talyvor-sign-in-v1:" + requestID + ":" + siteID + ":" + redirectURI)
}

// signInTestHost reports whether host is a loopback or a reserved test name (RFC 2606, RFC 6761): the only addresses a
// site may return to while real sites are switched off.
func signInTestHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	if host == "localhost" || host == "example.com" || host == "example.net" || host == "example.org" {
		return true
	}
	for _, tld := range []string{".localhost", ".test", ".example", ".invalid", ".example.com", ".example.net", ".example.org"} {
		if strings.HasSuffix(host, tld) {
			return true
		}
	}
	return false
}

// signInURL checks raw as an address a site returns to or shows its logo from: https, or http on a loopback only; no
// user, no fragment. It answers its host.
func signInURL(raw string) (string, error) {
	bad := func(msg string) (string, error) { return "", fmt.Errorf("%w: %s", ErrSignInSiteInvalid, msg) }
	if raw == "" || len(raw) > signInURLMax {
		return bad("an address is 1 to 512 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return bad(raw + " is not an absolute address")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	switch {
	case u.User != nil || u.Fragment != "" || strings.Contains(raw, "#"):
		return bad(raw + ": an address has no user and no fragment")
	case u.Scheme == "https":
	case u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback()):
	default:
		return bad(raw + ": an address is https, or http on localhost")
	}
	return host, nil
}

func signInHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func signInToken(prefix string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + b64url.EncodeToString(raw), nil
}

// signInSubject names userID to the site whose salt is salt, and to no other.
func signInSubject(salt []byte, userID string) string {
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(userID))
	return b64url.EncodeToString(m.Sum(nil))
}

func signInHostOf(redirect string) string {
	u, err := url.Parse(redirect)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// RegisterSignInSite registers a site for workspaceID, a business account. While realSites is false, only a test site.
func (s *DualTokenStore) RegisterSignInSite(ctx context.Context, workspaceID string, in SignInSiteRequest, realSites bool) (SignInSite, error) {
	name := strings.Join(strings.Fields(in.Name), " ")
	if n := utf8.RuneCountInString(name); n == 0 || n > signInSiteNameMax {
		return SignInSite{}, fmt.Errorf("%w: a site's name is 1 to %d characters", ErrSignInSiteInvalid, signInSiteNameMax)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return SignInSite{}, fmt.Errorf("%w: a site's name has no control characters", ErrSignInSiteInvalid)
		}
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > signInRedirectsMax {
		return SignInSite{}, fmt.Errorf("%w: a site has 1 to %d addresses to return to", ErrSignInSiteInvalid, signInRedirectsMax)
	}
	test := true
	seen := map[string]bool{}
	for _, r := range in.RedirectURIs {
		host, err := signInURL(r)
		if err != nil {
			return SignInSite{}, err
		}
		if seen[r] {
			return SignInSite{}, fmt.Errorf("%w: %s is given twice", ErrSignInSiteInvalid, r)
		}
		seen[r] = true
		test = test && signInTestHost(host)
	}
	if in.LogoURL != "" {
		host, err := signInURL(in.LogoURL)
		if err != nil {
			return SignInSite{}, err
		}
		test = test && signInTestHost(host)
	}
	if !test && !realSites {
		return SignInSite{}, ErrSignInRealSitesOff
	}
	var kind string
	err := s.pool.QueryRow(ctx, `SELECT account_type FROM workspaces WHERE id = $1`, workspaceID).Scan(&kind)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SignInSite{}, fmt.Errorf("economy: sign-in site: %w", err)
	}
	if kind != "business" {
		return SignInSite{}, ErrSignInBusinessOnly
	}
	id, err := randomID("sis_")
	if err != nil {
		return SignInSite{}, err
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return SignInSite{}, err
	}
	site := SignInSite{ID: id, Name: name, LogoURL: in.LogoURL, RedirectURIs: in.RedirectURIs, Test: test}
	err = s.pool.QueryRow(ctx, `INSERT INTO sign_in_sites (id, workspace_id, name, logo_url, redirect_uris, test, pairwise_salt)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING created_at`, id, workspaceID, name, in.LogoURL, in.RedirectURIs, test, salt).Scan(&site.CreatedAt)
	if err != nil {
		return SignInSite{}, fmt.Errorf("economy: sign-in site: %w", err)
	}
	return site, nil
}

// ListSignInSites reads workspaceID's sites, oldest first, removed ones included.
func (s *DualTokenStore) ListSignInSites(ctx context.Context, workspaceID string) ([]SignInSite, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, logo_url, redirect_uris, test, created_at, removed_at FROM sign_in_sites
		WHERE workspace_id = $1 ORDER BY created_at, id`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: sign-in sites: %w", err)
	}
	defer rows.Close()
	out := []SignInSite{}
	for rows.Next() {
		var site SignInSite
		if err := rows.Scan(&site.ID, &site.Name, &site.LogoURL, &site.RedirectURIs, &site.Test, &site.CreatedAt, &site.RemovedAt); err != nil {
			return nil, fmt.Errorf("economy: sign-in sites: %w", err)
		}
		out = append(out, site)
	}
	return out, rows.Err()
}

// RemoveSignInSite removes workspaceID's site siteID: no one signs in to it again, and its access tokens stop.
func (s *DualTokenStore) RemoveSignInSite(ctx context.Context, workspaceID, siteID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sign_in_sites SET removed_at = now() WHERE id = $1 AND workspace_id = $2 AND removed_at IS NULL`,
		siteID, workspaceID)
	if err != nil {
		return fmt.Errorf("economy: sign-in site: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSignInSiteNotFound
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM sign_in_access_tokens WHERE site_id = $1`, siteID); err != nil {
		return fmt.Errorf("economy: sign-in site: %w", err)
	}
	return nil
}

// BeginSignIn opens a sign-in request for a site's authorization request: the site live, the address one it
// registered, and a real site only while realSites. It answers the request's id, which the browser shows as a code,
// and the token only the asking browser waits on it with.
func (s *DualTokenStore) BeginSignIn(ctx context.Context, in SignInBegin, realSites bool) (requestID, waitToken string, err error) {
	if len(in.State) > signInParamMax || len(in.Nonce) > signInParamMax {
		return "", "", fmt.Errorf("%w: state and nonce are at most %d characters", ErrSignInSiteInvalid, signInParamMax)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var workspaceID string
	var test, registered bool
	// The site's row is held until the new request is in, so two at once can't both take the last place (B68.93).
	err = tx.QueryRow(ctx, `SELECT workspace_id, test, $2 = ANY (redirect_uris) FROM sign_in_sites WHERE id = $1 AND removed_at IS NULL
		FOR NO KEY UPDATE`, in.ClientID, in.RedirectURI).Scan(&workspaceID, &test, &registered)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !registered {
		return "", "", ErrSignInClient
	}
	if err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	if !test && !realSites {
		return "", "", ErrSignInRealSitesOff
	}
	if requestID, err = randomID("sir_"); err != nil {
		return "", "", err
	}
	if waitToken, err = signInToken("siw_"); err != nil {
		return "", "", err
	}
	// The site's requests that can no longer be approved or swapped are dropped as a new one opens.
	if _, err := tx.Exec(ctx, `DELETE FROM sign_in_requests WHERE site_id = $1 AND expires_at < now() - interval '1 hour'`, in.ClientID); err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	var waiting int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sign_in_requests WHERE site_id = $1 AND expires_at > now() AND decided_at IS NULL`,
		in.ClientID).Scan(&waiting); err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	if waiting >= in.LivePerSite {
		return "", "", ErrSignInBusy
	}
	where := cleanDeviceName(in.Where)
	if len([]rune(where)) > chatWebWhereMax {
		where = string([]rune(where)[:chatWebWhereMax])
	}
	_, err = tx.Exec(ctx, `INSERT INTO sign_in_requests (id, site_id, workspace_id, redirect_uri, state, nonce, code_challenge, wait_hash,
		device, asked_from, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now() + make_interval(secs => $11))`,
		requestID, in.ClientID, workspaceID, in.RedirectURI, in.State, in.Nonce, in.CodeChallenge, signInHash(waitToken),
		cleanDeviceName(in.Device), where, SignInRequestTTL.Seconds())
	if err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", fmt.Errorf("economy: sign-in: %w", err)
	}
	return requestID, waitToken, nil
}

func signInStatus(decided, refused bool, live bool) string {
	switch {
	case refused:
		return "refused"
	case decided:
		return "approved"
	case !live:
		return "expired"
	}
	return "waiting"
}

// SignInRequestFor reads sign-in request requestID for userID, who scanned its code: the site, the asking browser,
// and what the site would get of them.
func (s *DualTokenStore) SignInRequestFor(ctx context.Context, userID, requestID string) (SignInAsk, error) {
	a := SignInAsk{ID: requestID}
	var decided, refused, live bool
	err := s.pool.QueryRow(ctx, `SELECT s.id, s.name, s.logo_url, r.redirect_uri, r.device, r.asked_from, r.asked_at, r.expires_at,
		r.decided_at IS NOT NULL, r.refused, r.expires_at > now()
		FROM sign_in_requests r JOIN sign_in_sites s ON s.id = r.site_id WHERE r.id = $1 AND s.removed_at IS NULL`, requestID).
		Scan(&a.SiteID, &a.Site, &a.LogoURL, &a.RedirectURI, &a.Device, &a.Where, &a.AskedAt, &a.ExpiresAt, &decided, &refused, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return SignInAsk{}, ErrSignInRequestNotFound
	}
	if err != nil {
		return SignInAsk{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	a.Host, a.Status = signInHostOf(a.RedirectURI), signInStatus(decided, refused, live)
	p, err := s.ChatProfile(ctx, userID)
	if err != nil && !errors.Is(err, ErrChatProfileNeeded) {
		return SignInAsk{}, err
	}
	a.Gets.Name = p.Name
	a.Gets.CheckedAdult, err = signInCheckedAdult(ctx, s.pool, userID)
	return a, err
}

// ApproveSignIn signs userID, signed in to workspaceID, in to the site of request requestID, approved by approval: a
// signature by one of their live phone devices over SignInApprovalMessage. Once only, within the request's time, and
// only for a person with a name to give.
func (s *DualTokenStore) ApproveSignIn(ctx context.Context, workspaceID, userID, requestID string, approval ChatDeviceApproval, realSites bool) error {
	p, err := s.ChatProfile(ctx, userID)
	if err != nil {
		return err
	}
	if err := refuseIfLockedDown(ctx, s.pool, workspaceID); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var siteID, siteWorkspace, redirect string
	var test, decided, live bool
	err = tx.QueryRow(ctx, `SELECT r.site_id, r.workspace_id, r.redirect_uri, s.test, r.decided_at IS NOT NULL, r.expires_at > now()
		FROM sign_in_requests r JOIN sign_in_sites s ON s.id = r.site_id WHERE r.id = $1 AND s.removed_at IS NULL FOR UPDATE OF r`, requestID).
		Scan(&siteID, &siteWorkspace, &redirect, &test, &decided, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSignInRequestNotFound
	}
	if err != nil {
		return fmt.Errorf("economy: sign-in: %w", err)
	}
	if decided || !live {
		return ErrSignInRequestGone
	}
	if !test && !realSites {
		return ErrSignInRealSitesOff
	}
	var phoneKey []byte
	err = tx.QueryRow(ctx, `SELECT signature_key FROM chat_devices WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND kind = 'app'`,
		approval.DeviceID, userID).Scan(&phoneKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: not one of your live devices on a phone", passkey.ErrInvalid)
	}
	if err != nil {
		return fmt.Errorf("economy: sign-in: %w", err)
	}
	sig, err := b64url.DecodeString(approval.Signature)
	if err != nil || !ed25519.Verify(phoneKey, SignInApprovalMessage(requestID, siteID, redirect), sig) {
		return fmt.Errorf("%w: the phone's signature does not verify over this sign-in", passkey.ErrInvalid)
	}
	if _, err := tx.Exec(ctx, `UPDATE sign_in_requests SET user_id = $2, person_workspace = $3, approved_by_device = $4, decided_at = now()
		WHERE id = $1`, requestID, userID, workspaceID, approval.DeviceID); err != nil {
		return fmt.Errorf("economy: sign-in: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO sign_in_consents (user_id, site_id, workspace_id) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, site_id) DO UPDATE SET last_at = now(), removed_at = NULL, workspace_id = EXCLUDED.workspace_id`,
		userID, siteID, workspaceID); err != nil {
		return fmt.Errorf("economy: sign-in: %w", err)
	}
	if err := appendAudit(ctx, tx, workspaceID, requestID, "sign_in_approved", map[string]any{"site": siteID, "approved_by_device": approval.DeviceID,
		"gave_name": p.Name != ""}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RefuseSignIn is the person's "Cancel": the asking browser goes back to the site told no.
func (s *DualTokenStore) RefuseSignIn(ctx context.Context, workspaceID, userID, requestID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sign_in_requests SET user_id = $2, person_workspace = $3, decided_at = now(), refused = true
		WHERE id = $1 AND decided_at IS NULL AND expires_at > now()`, requestID, userID, workspaceID)
	if err != nil {
		return fmt.Errorf("economy: sign-in: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sign_in_requests WHERE id = $1)`, requestID).Scan(&exists); err != nil {
			return fmt.Errorf("economy: sign-in: %w", err)
		}
		if !exists {
			return ErrSignInRequestNotFound
		}
		return ErrSignInRequestGone
	}
	return nil
}

// WaitSignIn is the asking browser's look at its request, by the token only it holds. The first look after the person
// approved hands it the code, good once for SignInCodeTTL; a later look answers "done".
func (s *DualTokenStore) WaitSignIn(ctx context.Context, requestID, waitToken string) (SignInWait, error) {
	code, err := signInToken("sic_")
	if err != nil {
		return SignInWait{}, err
	}
	var out SignInWait
	err = s.pool.QueryRow(ctx, `UPDATE sign_in_requests SET code_hash = $3, code_expires_at = now() + make_interval(secs => $4)
		WHERE id = $1 AND wait_hash = $2 AND decided_at IS NOT NULL AND NOT refused AND code_hash IS NULL
		  AND decided_at > now() - make_interval(secs => $5)
		RETURNING redirect_uri, state`, requestID, signInHash(waitToken), signInHash(code), SignInCodeTTL.Seconds(), SignInRequestTTL.Seconds()).
		Scan(&out.RedirectURI, &out.State)
	if err == nil {
		out.Status, out.Code = "approved", code
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SignInWait{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	var hash string
	var decided, refused, live, handed bool
	err = s.pool.QueryRow(ctx, `SELECT wait_hash, redirect_uri, state, decided_at IS NOT NULL, refused, expires_at > now(), code_hash IS NOT NULL
		FROM sign_in_requests WHERE id = $1`, requestID).Scan(&hash, &out.RedirectURI, &out.State, &decided, &refused, &live, &handed)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && subtle.ConstantTimeCompare([]byte(hash), []byte(signInHash(waitToken))) != 1 {
		return SignInWait{}, ErrSignInRequestNotFound
	}
	if err != nil {
		return SignInWait{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	switch {
	case handed:
		out.Status = "done"
	case decided && !refused:
		out.Status = "expired" // approved, but the browser came back too late for its code
	default:
		out.Status = signInStatus(decided, refused, live)
	}
	if out.Status != "refused" {
		out.RedirectURI, out.State = "", ""
	}
	return out, nil
}

// signInPerson is what a site gets of userID: their name and whether they are a checked adult, under salt's subject.
func (s *DualTokenStore) signInPerson(ctx context.Context, salt []byte, userID string) (SignInGrant, error) {
	p, err := s.ChatProfile(ctx, userID)
	if err != nil {
		return SignInGrant{}, err
	}
	adult, err := signInCheckedAdult(ctx, s.pool, userID)
	return SignInGrant{Subject: signInSubject(salt, userID), Name: p.Name, CheckedAdult: adult}, err
}

// signInCheckedAdult reports whether userID's identity check stands, as chatIdentityChecked reads it, and confirmed a
// date of birth 18 years or more before it. A passed check alone says nothing of age.
func signInCheckedAdult(ctx context.Context, q pgxDB, userID string) (bool, error) {
	var adult bool
	err := q.QueryRow(ctx, `SELECT COALESCE(v.adult, false) FROM workspace_verifications v
		WHERE v.workspace_id = $1 AND v.level = 2 AND v.subject = 'person' AND v.status = 'completed' AND v.verified_name <> ''
		  AND v.id = (SELECT max(w.id) FROM workspace_verifications w WHERE w.workspace_id = v.workspace_id AND w.evidence_ref = v.evidence_ref)
		ORDER BY v.id DESC LIMIT 1`, userID).Scan(&adult)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("economy: sign-in: a checked adult: %w", err)
	}
	return adult, nil
}

// RedeemSignInCode swaps code, once, for what clientID learns of the person: only by the site the code was for, sent
// back to the address it was for, with the PKCE verifier whose S256 the request carried. A code is used up by any
// attempt; a second attempt revokes the access token the first was given.
func (s *DualTokenStore) RedeemSignInCode(ctx context.Context, code, clientID, redirectURI, verifier string, realSites bool) (SignInGrant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SignInGrant{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var reqID, siteID, redirect, challenge, nonce, userID, personWS string
	var salt []byte
	var test, siteLive, consented, used, live bool
	var authTime time.Time
	err = tx.QueryRow(ctx, `SELECT r.id, r.site_id, r.redirect_uri, r.code_challenge, r.nonce, r.user_id, r.person_workspace, r.decided_at,
		s.pairwise_salt, s.test, s.removed_at IS NULL, COALESCE(c.removed_at IS NULL, false), r.code_used_at IS NOT NULL, r.code_expires_at > now()
		FROM sign_in_requests r JOIN sign_in_sites s ON s.id = r.site_id
		LEFT JOIN sign_in_consents c ON c.user_id = r.user_id AND c.site_id = r.site_id
		WHERE r.code_hash = $1 FOR UPDATE OF r`, signInHash(code)).
		Scan(&reqID, &siteID, &redirect, &challenge, &nonce, &userID, &personWS, &authTime, &salt, &test, &siteLive, &consented, &used, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return SignInGrant{}, ErrSignInGrant
	}
	if err != nil {
		return SignInGrant{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	if used {
		// A second swap of one code: whatever the first was given stops now (RFC 6749 §4.1.2).
		if _, err := tx.Exec(ctx, `DELETE FROM sign_in_access_tokens WHERE request_id = $1`, reqID); err != nil {
			return SignInGrant{}, fmt.Errorf("economy: sign-in: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return SignInGrant{}, err
		}
		return SignInGrant{}, fmt.Errorf("%w: it was used already", ErrSignInGrant)
	}
	if _, err := tx.Exec(ctx, `UPDATE sign_in_requests SET code_used_at = now() WHERE id = $1`, reqID); err != nil {
		return SignInGrant{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	var why string
	switch {
	case !live:
		why = "it has expired"
	case clientID != siteID:
		why = "it was given to another site"
	case redirectURI != redirect:
		why = "it was given for another address"
	case verifier == "" || subtle.ConstantTimeCompare([]byte(b64url.EncodeToString(sum[:])), []byte(challenge)) != 1:
		why = "the code_verifier does not match the code_challenge"
	case !siteLive || !consented:
		why = "the site was removed"
	case !test && !realSites:
		why = "real sites are switched off"
	}
	if why != "" {
		if err := tx.Commit(ctx); err != nil {
			return SignInGrant{}, err
		}
		return SignInGrant{}, fmt.Errorf("%w: %s", ErrSignInGrant, why)
	}
	g, err := s.signInPerson(ctx, salt, userID)
	if err != nil {
		return SignInGrant{}, err
	}
	if g.AccessToken, err = signInToken("sia_"); err != nil {
		return SignInGrant{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO sign_in_access_tokens (token_hash, site_id, request_id, user_id, workspace_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + make_interval(secs => $6))`, signInHash(g.AccessToken), siteID, reqID, userID, personWS,
		SignInAccessTTL.Seconds()); err != nil {
		return SignInGrant{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	g.SiteID, g.Nonce, g.AuthTime = siteID, nonce, authTime
	return g, tx.Commit(ctx)
}

// SignInUserinfo reads what the site an access token was given to learns of its person, while the site stands and the
// person has not removed it.
func (s *DualTokenStore) SignInUserinfo(ctx context.Context, accessToken string, realSites bool) (SignInGrant, error) {
	var siteID, userID string
	var salt []byte
	var test bool
	err := s.pool.QueryRow(ctx, `SELECT t.site_id, t.user_id, s.pairwise_salt, s.test FROM sign_in_access_tokens t
		JOIN sign_in_sites s ON s.id = t.site_id JOIN sign_in_consents c ON c.user_id = t.user_id AND c.site_id = t.site_id
		WHERE t.token_hash = $1 AND t.expires_at > now() AND s.removed_at IS NULL AND c.removed_at IS NULL`, signInHash(accessToken)).
		Scan(&siteID, &userID, &salt, &test)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !test && !realSites {
		return SignInGrant{}, ErrSignInToken
	}
	if err != nil {
		return SignInGrant{}, fmt.Errorf("economy: sign-in: %w", err)
	}
	g, err := s.signInPerson(ctx, salt, userID)
	g.SiteID = siteID
	return g, err
}

// PersonSignInSites reads the sites userID signed in to and has not removed, most recent first.
func (s *DualTokenStore) PersonSignInSites(ctx context.Context, userID string) ([]PersonSignInSite, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id, s.name, s.redirect_uris[1], s.logo_url, c.first_at, c.last_at
		FROM sign_in_consents c JOIN sign_in_sites s ON s.id = c.site_id
		WHERE c.user_id = $1 AND c.removed_at IS NULL AND s.removed_at IS NULL ORDER BY c.last_at DESC, s.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("economy: sign-in sites: %w", err)
	}
	defer rows.Close()
	out := []PersonSignInSite{}
	for rows.Next() {
		var p PersonSignInSite
		var redirect string
		if err := rows.Scan(&p.ID, &p.Name, &redirect, &p.LogoURL, &p.FirstAt, &p.LastAt); err != nil {
			return nil, fmt.Errorf("economy: sign-in sites: %w", err)
		}
		p.Host = signInHostOf(redirect)
		out = append(out, p)
	}
	return out, rows.Err()
}

// RemovePersonSignInSite removes siteID from userID's sites at once: its access tokens and any code not yet swapped
// stop working, and the next sign-in there asks the person again.
func (s *DualTokenStore) RemovePersonSignInSite(ctx context.Context, workspaceID, userID, siteID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE sign_in_consents SET removed_at = now() WHERE user_id = $1 AND site_id = $2 AND removed_at IS NULL`, userID, siteID)
	if err != nil {
		return fmt.Errorf("economy: sign-in sites: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSignInSiteNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sign_in_access_tokens WHERE user_id = $1 AND site_id = $2`, userID, siteID); err != nil {
		return fmt.Errorf("economy: sign-in sites: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE sign_in_requests SET code_used_at = now() WHERE user_id = $1 AND site_id = $2 AND code_used_at IS NULL`,
		userID, siteID); err != nil {
		return fmt.Errorf("economy: sign-in sites: %w", err)
	}
	if err := appendAudit(ctx, tx, workspaceID, siteID, "sign_in_site_removed", map[string]any{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

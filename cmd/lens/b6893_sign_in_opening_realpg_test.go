package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/talyvor/lens/internal/ratelimit"
)

// B68.93 — /signin/authorize opens a sign-in row for anyone who asks, so it counts every request against the public
// limiter in a bucket of its own for the caller's address, and a site has at most so many sign-ins waiting at once:
// over either it answers 429 and never redirects, and no row is added beyond the cap.
func TestB6893_OpeningSignInsIsLimitedPerAddressAndCappedPerSite(t *testing.T) {
	t.Parallel()
	c := &b6858SignIn{b6823People: newB6823People(t, "ws-b6893"), biz: "ws-b6893-biz"}
	mr := miniredis.RunT(t)
	limiter := ratelimit.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}), []ratelimit.RateRule{{RequestsPerMinute: 5}})
	mountSignInPublicRoutes(c.r, c.store, c.keys, signInOpening{limiter: limiter, livePerSite: 3}, "https://lens.talyvor.test", false)
	mountSignInOwnerRoutes(c.r, c.store, false)
	if _, err := c.pool.Exec(context.Background(), `INSERT INTO workspaces (id, name, cache_prefix, account_type) VALUES ($1, 'Paperly Ltd', $1, 'business')`, c.biz); err != nil {
		t.Fatal(err)
	}
	const redirect = "http://localhost:3000/cb"
	site := c.site(redirect)
	sum := sha256.Sum256([]byte(strings.Repeat("v", 50)))
	q := url.Values{"response_type": {"code"}, "client_id": {site}, "redirect_uri": {redirect}, "scope": {"openid profile"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	authorize := func(ip string) (int, string, string) {
		req := httptest.NewRequest(http.MethodGet, "/signin/authorize?"+q.Encode(), nil)
		req.RemoteAddr = ip + ":40000"
		w := httptest.NewRecorder()
		c.r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		e, _ := out["error"].(string)
		return w.Code, w.Header().Get("Location"), e
	}
	rows := func() (n int) {
		if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM sign_in_requests WHERE site_id = $1`, site).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A burst from one address: the site's 3 places open, the next 2 are the site's cap, then the address's limit.
	want := []struct {
		code int
		err  string
	}{{302, ""}, {302, ""}, {302, ""}, {429, "temporarily_unavailable"}, {429, "temporarily_unavailable"}, {429, "rate limit exceeded"}}
	for i, w := range want {
		code, loc, e := authorize("198.51.100.7")
		if code != w.code || e != w.err || (code == 429) != (loc == "") {
			t.Fatalf("authorize %d from one address = %d %q %q, want %d %q", i+1, code, loc, e, w.code, w.err)
		}
	}
	if n := rows(); n != 3 {
		t.Fatalf("%d sign-in rows for the site after the burst, want its cap of 3", n)
	}
	// Another address is not over its limit, but the site is still full.
	if code, loc, e := authorize("203.0.113.9"); code != 429 || loc != "" || e != "temporarily_unavailable" {
		t.Fatalf("authorize from another address while the site is full = %d %q %q, want 429 and no redirect", code, loc, e)
	}
	if n := rows(); n != 3 {
		t.Fatalf("%d sign-in rows for the site, want 3", n)
	}
}

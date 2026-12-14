package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/talyvor/lens/internal/economy"
)

// B68.97 — the phone builds the message it signs from the ask it read alone: the request, the site and the exact
// address the browser goes back to, which is the one ApproveSignIn verifies against.
func TestB6897_ThePhoneSignsTheAskItReadAndItApprovesOnce(t *testing.T) {
	t.Parallel()
	c := newB6858SignIn(t, "ws-b6897-ask")
	const back = "https://paperly.example/auth/talyvor?from=lens"
	site := c.site(back)
	f := c.authorize(site, back)

	code, ask := c.call(c.ada, http.MethodGet, "/v1/signin/requests/"+f.request, "")
	if code != http.StatusOK || ask["redirect_uri"] != back || ask["host"] != "paperly.example" {
		t.Fatalf("the phone reads the scanned sign-in = %d %v, want redirect_uri %q beside the host", code, ask, back)
	}
	request, _ := ask["request_id"].(string)
	clientID, _ := ask["client_id"].(string)
	redirect, _ := ask["redirect_uri"].(string)
	sig := ed25519.Sign(c.adaPhone.priv, economy.SignInApprovalMessage(request, clientID, redirect))
	body := `{"device_id":"` + c.adaPhone.id + `","signature":"` + base64.RawURLEncoding.EncodeToString(sig) + `"}`
	if code, out := c.call(c.ada, http.MethodPost, "/v1/signin/requests/"+f.request+"/approve", body); code != http.StatusOK {
		t.Fatalf("approve with a signature over the ask as read = %d %v", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/signin/requests/"+f.request+"/approve", body); code != http.StatusGone {
		t.Fatalf("the same signature again = %d %v, want 410", code, out)
	}
	if out := c.waitOn(f); out["status"] != "approved" {
		t.Fatalf("the browser after the approval = %v, want approved", out)
	}
}

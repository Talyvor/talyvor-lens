package partners

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// B61.31 — the real text sender, against a stand-in for Twilio's Messages API.

func twilioStandIn(t *testing.T, status int, body string, got *http.Request, form *map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*got = *r
		*form = map[string]string{"To": r.PostForm.Get("To"), "MessagingServiceSid": r.PostForm.Get("MessagingServiceSid"), "Body": r.PostForm.Get("Body")}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testTwilio(base string) *TwilioTextSender {
	s := NewTwilioTextSender("AC0000000000000000000000000000test", "SK0000000000000000000000000000test", "key-secret-never-logged", "MG0000000000000000000000000000test")
	s.Base = base
	return s
}

func TestTwilioTextSenderSendsTheCode(t *testing.T) {
	var got http.Request
	var form map[string]string
	srv := twilioStandIn(t, http.StatusCreated, `{"sid":"SM1","status":"accepted"}`, &got, &form)
	s := testTwilio(srv.URL)
	if s.Name() != "twilio" || s.Sandbox() {
		t.Fatalf("Name %q Sandbox %v, want twilio and false", s.Name(), s.Sandbox())
	}
	if err := s.SendCode(context.Background(), "+447700900301", "482913"); err != nil {
		t.Fatalf("SendCode: %v", err)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/2010-04-01/Accounts/AC0000000000000000000000000000test/Messages.json" {
		t.Fatalf("request %s %s", got.Method, got.URL.Path)
	}
	if user, pass, ok := got.BasicAuth(); !ok || user != "SK0000000000000000000000000000test" || pass != "key-secret-never-logged" {
		t.Fatalf("basic auth %q %q %v, want the key's SID and secret", user, pass, ok)
	}
	want := "Your Talyvor code is 482913. Never share it.\n@app.talyvor.com #482913"
	if form["To"] != "+447700900301" || form["MessagingServiceSid"] != "MG0000000000000000000000000000test" || form["Body"] != want {
		t.Fatalf("form %q", form)
	}
}

func TestTwilioTextSenderRefusalsAreLensWords(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, c := range []struct {
		status int
		body   string
	}{
		{http.StatusBadRequest, `{"code":21408,"message":"Permission to send an SMS has not been enabled for the region indicated by the 'To' number: +33612345678.","status":400}`},
		{http.StatusServiceUnavailable, `{"code":20503,"message":"Service unavailable","status":503}`},
	} {
		var got http.Request
		var form map[string]string
		srv := twilioStandIn(t, c.status, c.body, &got, &form)
		err := testTwilio(srv.URL).SendCode(context.Background(), "+33612345678", "771204")
		if !errors.Is(err, ErrTextRefused) {
			t.Fatalf("%d: %v, want ErrTextRefused", c.status, err)
		}
		for _, secret := range []string{"key-secret-never-logged", "771204", "+33612345678", "33612345678"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%d: the error %q holds %q", c.status, err, secret)
			}
		}
	}
	if !strings.Contains(logs.String(), "21408") || !strings.Contains(logs.String(), "…78") {
		t.Fatalf("the refusal is not logged with Twilio's code and the number's last 2 digits: %s", logs.String())
	}
	for _, secret := range []string{"key-secret-never-logged", "771204", "+33612345678", "33612345678", "612345678"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("the log holds %q: %s", secret, logs.String())
		}
	}
}

func TestTwilioTextSenderNeedsAllFourValues(t *testing.T) {
	all := [4]string{"AC1", "SK1", "secret", "MG1"}
	for i := range all {
		v := all
		v[i] = ""
		if s := NewTwilioTextSender(v[0], v[1], v[2], v[3]); s != nil {
			t.Fatalf("value %d missing: got a sender", i)
		}
	}
	reg := NewRegistry(nil)
	if s := reg.TextMessages(); s.Name() != "sandbox" || !s.Sandbox() {
		t.Fatalf("unconfigured registry sends with %q (Sandbox %v), want the Sandbox sender", s.Name(), s.Sandbox())
	}
	if err := reg.Configure(ServiceTextMessages, NewTwilioTextSender(all[0], all[1], all[2], all[3])); err != nil {
		t.Fatal(err)
	}
	if s := reg.TextMessages(); s.Name() != "twilio" || s.Sandbox() {
		t.Fatalf("configured registry sends with %q (Sandbox %v), want twilio", s.Name(), s.Sandbox())
	}
}

// B61.31 — Ofcom's drama range, and only it, goes to the Sandbox sender whatever sender is set.
func TestTextSenderForDramaRange(t *testing.T) {
	twilio := NewTwilioTextSender("ACtest", "SKtest", "secret", "MGtest")
	for phone, sandbox := range map[string]bool{
		"+447700900000": true, "+447700900999": true, "+447700900123": true,
		"+447700901000": false, "+447700958311": false, "+44770090012": false, "+4477009001234": false,
		"+447700900a12": false, "+337700900123": false, "+447911123456": false,
	} {
		if got := TextSenderFor(twilio, phone); got.Sandbox() != sandbox {
			t.Errorf("%s: sender %s, want Sandbox %v", phone, got.Name(), sandbox)
		}
	}
}

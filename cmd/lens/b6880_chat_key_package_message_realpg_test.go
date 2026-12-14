package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// B68.80 — the phone's native/mls sends each key package as an MLSMessage of wire format mls_key_package (RFC 9420
// section 6) and its add_members reads claimed ones back the same way. Lens takes them so framed and hands them out
// byte for byte as uploaded; a bare KeyPackage, which no phone could add, and any other wire format are refused.
func TestB6880_KeyPackagesFramedAsTheyAreOnThePhone_RealPG(t *testing.T) {
	t.Parallel()
	c := newB6821Chat(t, "ws-b6880-framed")
	ada := "user-ada"
	d := newB6821Device(ada)
	c.firstDevice(ada, d)
	until := time.Now().Add(90 * 24 * time.Hour)
	bare := mlskeystest.KeyPackage(d.priv, d.cred, false, until)
	framed := append([]byte{0, 1, 0, 5}, bare...) // version mls10, wire format mls_key_package, the KeyPackage
	upload := func(b []byte) (int, map[string]any) {
		return c.call(ada, http.MethodPost, "/v1/chat/devices/"+d.id+"/key-packages", `{"key_packages":["`+b6821b64(b)+`"]}`)
	}
	if code, out := upload(framed); code != http.StatusOK || out["held"] != float64(1) {
		t.Fatalf("framed upload = %d %v", code, out)
	}
	for name, b := range map[string][]byte{"bare": bare, "wire format 1": append([]byte{0, 1, 0, 1}, bare...)} {
		if code, out := upload(b); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "MLSMessage") {
			t.Fatalf("%s upload = %d %v, want 400 naming the MLSMessage framing", name, code, out)
		}
	}
	code, out := c.call(ada, http.MethodPost, "/v1/chat/people/"+ada+"/key-packages/claim", "")
	if code != http.StatusOK {
		t.Fatalf("claim = %d %v", code, out)
	}
	if dev := out["devices"].([]any)[0].(map[string]any); dev["key_package"] != b6821b64(framed) {
		t.Fatalf("claimed %v, want the framed key package byte for byte", dev["key_package"])
	}
}

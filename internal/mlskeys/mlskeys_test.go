package mlskeys_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// Made by OpenMLS 0.6 (openmls_rust_crypto 0.3, basic credential "talyvor-user-1", cipher suite 1): one key package
// and one marked last resort, serialised with tls_serialize_detached, as the phone's native/mls (B68.27) will send them.
const (
	openmlsSignerPublic = "d466347ad1d3b4ef98200448e918122672a9c9efd9d80d28703f4b68694e510b"
	openmlsCredential   = "00010e74616c79766f722d757365722d31"
	openmlsOneTime      = "0001000120cd88e27bdc7ed666ea69e8c798d79e77991dcbc0e78e7f60436232e1775cf973208536757c31a953c272b0c37553ed0e053eace86f25bbf2bd51fb7ce04035f55b20d466347ad1d3b4ef98200448e918122672a9c9efd9d80d28703f4b68694e510b00010e74616c79766f722d757365722d3102000108000100020003004d0a000100020003000400050c00010002000300040005000702000101000000006b0e421e000000006b7d0e2e004040c76834869c4bb7a2cb858f29bf18aa67ec50a5366157971c0adde9b03796aad64af4f0a2f0a9f6ff559eef2728fa25a0835cc5de7989a5035b503ff52d225f0e00404079fcb69ed13e1881e752de897695be3f2b0172f5d63dcf61fa32ded6d91a7c8e3dcea58889e2ba3108f7f448d9f80f311b71e2e61817ed52fba1e60d0e4ab70c"
	openmlsLastResort   = "0001000120131d11ea9da23038255832db8a803e2693ce2b6177a00a5e27d135ac19f5f225206cd63d6b56f3f0b41753e0fbe6068260c12eddd1de6d3537bfe3cfbe7b4bc55e20d466347ad1d3b4ef98200448e918122672a9c9efd9d80d28703f4b68694e510b00010e74616c79766f722d757365722d3102000108000100020003004d0a000100020003000400050c00010002000300040005000702000101000000006b0e421e000000006b7d0e2e004040b55391819022b16c97a8edd424bca8731352872d8cab7b9b0547a081b025c2550e36b640cf9b94ff868a286648f47a646898b83ae9ef6b6c39a16dd3a275260503000a004040b25aa15d79a09f6e5157352f1a5d06aa4c2876c739c1ab3eda47a888f3eccce86c98d73ee0c9d604a1d24044595f80993da57a7d28914d7a0f33cef3ee2c9705"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// B68.21 — Lens reads OpenMLS's own key packages: the leaf's signature key and credential, the last_resort extension,
// and the signature checked with the leaf's key.
func TestB6821_ReadsOpenMLSKeyPackages(t *testing.T) {
	for name, tc := range map[string]struct {
		hex        string
		lastResort bool
	}{"one-time": {openmlsOneTime, false}, "last resort": {openmlsLastResort, true}} {
		kp, err := mlskeys.ReadKeyPackage(unhex(t, tc.hex))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if kp.CipherSuite != mlskeys.SuiteX25519AES128 || hex.EncodeToString(kp.SignatureKey) != openmlsSignerPublic ||
			hex.EncodeToString(kp.Credential) != openmlsCredential || kp.LastResort != tc.lastResort || kp.NotAfter.IsZero() {
			t.Fatalf("%s: read %+v", name, kp)
		}
	}
	if err := mlskeys.ReadCredential(unhex(t, openmlsCredential)); err != nil {
		t.Fatalf("OpenMLS's credential: %v", err)
	}
}

// A key package with one byte changed, cut short or with a byte after it is refused: its signature is checked.
func TestB6821_RefusesAlteredKeyPackages(t *testing.T) {
	good := unhex(t, openmlsOneTime)
	flipped := append([]byte(nil), good...)
	flipped[10] ^= 1 // inside the init key: still parses, the signature no longer verifies
	for name, b := range map[string][]byte{"altered": flipped, "cut short": good[:len(good)-1], "a byte after": append(append([]byte(nil), good...), 0)} {
		if _, err := mlskeys.ReadKeyPackage(b); !errors.Is(err, mlskeys.ErrInvalid) {
			t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

// The tests' own builder makes key packages Lens reads as it reads OpenMLS's.
func TestB6821_TestBuilderMatchesOpenMLS(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	cred := unhex(t, openmlsCredential)
	until := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	kp, err := mlskeys.ReadKeyPackage(mlskeystest.KeyPackage(priv, cred, true, until))
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(ed25519.PublicKey(kp.SignatureKey)) || string(kp.Credential) != string(cred) || !kp.LastResort || !kp.NotAfter.Equal(until) {
		t.Fatalf("read %+v", kp)
	}
}

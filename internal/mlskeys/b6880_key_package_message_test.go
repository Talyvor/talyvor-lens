package mlskeys_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/talyvor/lens/internal/mlskeys"
)

// B68.80 — a chat device's native/mls sends each key package as an MLSMessage (RFC 9420 section 6): version 1, wire
// format mls_key_package (5), then the KeyPackage, and reads claimed ones back the same way. Lens reads that framing,
// and refuses a bare KeyPackage (which the phone could not add) and any other wire format.
func TestB6880_ReadsKeyPackageFramedAsMLSMessage(t *testing.T) {
	bare := unhex(t, openmlsLastResort)
	framed := append([]byte{0, 1, 0, 5}, bare...) // MlsMessageOut::from(key_package), serialised
	kp, err := mlskeys.ReadKeyPackageMessage(framed)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(kp.SignatureKey) != openmlsSignerPublic || hex.EncodeToString(kp.Credential) != openmlsCredential || !kp.LastResort {
		t.Fatalf("read %+v", kp)
	}
	if got := mlskeys.KeyPackageMessage(bare); !bytes.Equal(got, framed) {
		t.Fatalf("KeyPackageMessage = %x, want %x", got, framed)
	}
	for name, b := range map[string][]byte{
		"bare":               bare,
		"wire format 1":      append([]byte{0, 1, 0, 1}, bare...),
		"version 2":          append([]byte{0, 2, 0, 5}, bare...),
		"a byte after":       append(append([]byte(nil), framed...), 0),
		"only the framing":   framed[:4],
		"cut inside framing": framed[:3],
	} {
		if _, err := mlskeys.ReadKeyPackageMessage(b); !errors.Is(err, mlskeys.ErrInvalid) {
			t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

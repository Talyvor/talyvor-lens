// Package mlskeystest builds MLS key packages for tests of Lens's key directory (B68.21), shaped as OpenMLS
// serialises them (mlskeys_test.go reads both).
package mlskeystest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"time"
)

func vec(b *bytes.Buffer, v []byte) {
	n := len(v)
	switch {
	case n < 64:
		b.WriteByte(byte(n))
	case n < 16384:
		b.WriteByte(byte(0x40 | n>>8))
		b.WriteByte(byte(n))
	default:
		b.Write([]byte{byte(0x80 | n>>24), byte(n >> 16), byte(n >> 8), byte(n)})
	}
	b.Write(v)
}

func u16(b *bytes.Buffer, v uint16) { _ = binary.Write(b, binary.BigEndian, v) }

// Credential is a basic credential naming identity, as serialised.
func Credential(identity string) []byte {
	var b bytes.Buffer
	u16(&b, 1)
	vec(&b, []byte(identity))
	return b.Bytes()
}

func signWithLabel(priv ed25519.PrivateKey, label string, content []byte) []byte {
	var b bytes.Buffer
	vec(&b, []byte("MLS 1.0 "+label))
	vec(&b, content)
	return ed25519.Sign(priv, b.Bytes())
}

// KeyPackage is a key package in cipher suite 1 for the device whose signature key is priv, with credential (as
// serialised), valid until notAfter, marked last resort when lastResort.
func KeyPackage(priv ed25519.PrivateKey, credential []byte, lastResort bool, notAfter time.Time) []byte {
	random := func() []byte { k := make([]byte, 32); _, _ = rand.Read(k); return k }
	var leaf bytes.Buffer
	vec(&leaf, random()) // encryption key
	vec(&leaf, priv.Public().(ed25519.PublicKey))
	leaf.Write(credential)
	vec(&leaf, []byte{0, 1})    // versions
	vec(&leaf, []byte{0, 1})    // cipher suites
	vec(&leaf, []byte{0, 0x0a}) // extensions
	vec(&leaf, nil)             // proposals
	vec(&leaf, []byte{0, 1})    // credentials
	leaf.WriteByte(1)           // key_package
	_ = binary.Write(&leaf, binary.BigEndian, uint64(time.Now().Add(-time.Hour).Unix()))
	_ = binary.Write(&leaf, binary.BigEndian, uint64(notAfter.Unix()))
	vec(&leaf, nil) // leaf extensions
	vec(&leaf, signWithLabel(priv, "LeafNodeTBS", leaf.Bytes()))

	var tbs bytes.Buffer
	u16(&tbs, 1) // mls10
	u16(&tbs, 1) // MLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519
	vec(&tbs, random())
	tbs.Write(leaf.Bytes())
	var exts bytes.Buffer
	if lastResort {
		u16(&exts, 0x000a)
		vec(&exts, nil)
	}
	vec(&tbs, exts.Bytes())
	out := bytes.NewBuffer(append([]byte(nil), tbs.Bytes()...))
	vec(out, signWithLabel(priv, "KeyPackageTBS", tbs.Bytes()))
	return out.Bytes()
}

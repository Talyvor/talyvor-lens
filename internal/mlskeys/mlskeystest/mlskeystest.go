// Package mlskeystest builds MLS key packages for tests of Lens's key directory (B68.21), shaped as OpenMLS
// serialises them (mlskeys_test.go reads both).
package mlskeystest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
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

// KeyPackageMessage is KeyPackage framed as an MLSMessage of wire format mls_key_package, as the phone's native/mls
// sends one (B68.80).
func KeyPackageMessage(priv ed25519.PrivateKey, credential []byte, lastResort bool, notAfter time.Time) []byte {
	return append([]byte{0, 1, 0, 5}, KeyPackage(priv, credential, lastResort, notAfter)...)
}

func random(n int) []byte { k := make([]byte, n); _, _ = rand.Read(k); return k }

// publicMessage frames content (a proposal or a commit) from the member at leaf, shaped as OpenMLS sends it. Lens does
// not check a handshake message's signature or tags (it holds no group secret), so they are random here.
func publicMessage(group []byte, epoch uint64, leaf uint32, contentType byte, content []byte) []byte {
	var b bytes.Buffer
	u16(&b, 1) // mls10
	u16(&b, 1) // public message
	vec(&b, group)
	_ = binary.Write(&b, binary.BigEndian, epoch)
	b.WriteByte(1) // member
	_ = binary.Write(&b, binary.BigEndian, leaf)
	vec(&b, nil) // authenticated data
	b.WriteByte(contentType)
	b.Write(content)
	vec(&b, random(64)) // signature
	if contentType == 3 {
		vec(&b, random(32)) // confirmation tag
	}
	vec(&b, random(32)) // membership tag
	return b.Bytes()
}

// RemoveProposal is the member at leaf proposing to remove the member at removed (themselves, to leave).
func RemoveProposal(group []byte, epoch uint64, leaf, removed uint32) []byte {
	var p bytes.Buffer
	u16(&p, 3)
	_ = binary.Write(&p, binary.BigEndian, removed)
	return publicMessage(group, epoch, leaf, 2, p.Bytes())
}

// Commit is the member at leaf committing, at epoch, Adds of the key packages adds and Removes of the leaves removes,
// by value, and the proposals refs by reference, with no update path.
func Commit(group []byte, epoch uint64, leaf uint32, adds [][]byte, removes []uint32, refs [][]byte) []byte {
	var ps bytes.Buffer
	for _, r := range refs {
		ps.WriteByte(2)
		vec(&ps, r)
	}
	for _, r := range removes {
		ps.WriteByte(1)
		u16(&ps, 3)
		_ = binary.Write(&ps, binary.BigEndian, r)
	}
	for _, kp := range adds {
		ps.WriteByte(1)
		u16(&ps, 1)
		ps.Write(kp)
	}
	var c bytes.Buffer
	vec(&c, ps.Bytes())
	c.WriteByte(0) // no path
	return publicMessage(group, epoch, leaf, 3, c.Bytes())
}

// Application is an application message at epoch: a PrivateMessage of random ciphertext, as Lens sees every one.
func Application(group []byte, epoch uint64) []byte {
	var b bytes.Buffer
	u16(&b, 1) // mls10
	u16(&b, 2) // private message
	vec(&b, group)
	_ = binary.Write(&b, binary.BigEndian, epoch)
	b.WriteByte(1)       // application
	vec(&b, nil)         // authenticated data
	vec(&b, random(48))  // encrypted sender data
	vec(&b, random(200)) // ciphertext
	return b.Bytes()
}

// Welcome is a Welcome for the key packages kps, named by their references.
func Welcome(kps ...[]byte) []byte {
	var secrets bytes.Buffer
	for _, kp := range kps {
		var in bytes.Buffer
		vec(&in, []byte("MLS 1.0 KeyPackage Reference"))
		vec(&in, kp)
		ref := sha256.Sum256(in.Bytes())
		vec(&secrets, ref[:])
		vec(&secrets, random(32)) // kem output
		vec(&secrets, random(80)) // encrypted group secrets
	}
	var b bytes.Buffer
	u16(&b, 1) // mls10
	u16(&b, 3) // welcome
	u16(&b, 1) // cipher suite
	vec(&b, secrets.Bytes())
	vec(&b, random(300)) // encrypted group info
	return b.Bytes()
}

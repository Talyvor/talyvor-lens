// Package mlskeys reads the public parts of MLS (RFC 9420) objects a chat device uploads to Lens's key directory
// (B68.21), so Lens keeps only key packages a device really signed. It reads; it never decrypts, and Lens holds no
// person's private key (an AI agent's own keys, which Lens makes and keeps sealed, are agentkeys.go's: B68.39).
//
// A KeyPackage (RFC 9420 section 10) is read as far as its signature: its version, cipher suite, the leaf node's
// signature key, credential and lifetime, and whether it carries the last_resort extension (section 16.8). Its
// signature, SignWithLabel(signature_key, "KeyPackageTBS", everything before it), is checked with the leaf node's key.
package mlskeys

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// The cipher suites Talyvor's chats use: both sign with Ed25519 (RFC 9420 section 17.1).
const (
	SuiteX25519AES128     uint16 = 0x0001 // MLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519, OpenMLS's default
	SuiteX25519ChaCha20   uint16 = 0x0003 // MLS_128_DHKEMX25519_CHACHA20POLY1305_SHA256_Ed25519
	versionMLS10          uint16 = 0x0001
	credentialBasic       uint16 = 0x0001
	leafSourceKeyPackage  uint8  = 1
	extensionLastResort   uint16 = 0x000a
	keyPackageSignedLabel        = "MLS 1.0 KeyPackageTBS"
)

// ErrInvalid: the bytes are not a key package or credential this directory takes.
var ErrInvalid = errors.New("mlskeys: invalid")

// Supported reports whether suite is one of the cipher suites Talyvor's chats use.
func Supported(suite uint16) bool { return suite == SuiteX25519AES128 || suite == SuiteX25519ChaCha20 }

// KeyPackage is what Lens reads of one.
type KeyPackage struct {
	CipherSuite  uint16
	SignatureKey []byte
	Credential   []byte // the leaf node's Credential, as serialised
	NotAfter     time.Time
	LastResort   bool
}

// reader reads TLS presentation language values with RFC 9420's variable-length vector headers (section 2.1.2).
type reader struct {
	b   []byte
	off int
	err error
}

func (r *reader) fail(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: %s at byte %d", ErrInvalid, what, r.off)
	}
}

func (r *reader) take(n int, what string) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || len(r.b)-r.off < n {
		r.fail(what + " runs past the end")
		return nil
	}
	v := r.b[r.off : r.off+n]
	r.off += n
	return v
}

func (r *reader) u8(what string) uint8 {
	if v := r.take(1, what); v != nil {
		return v[0]
	}
	return 0
}

func (r *reader) u16(what string) uint16 {
	if v := r.take(2, what); v != nil {
		return binary.BigEndian.Uint16(v)
	}
	return 0
}

func (r *reader) u64(what string) uint64 {
	if v := r.take(8, what); v != nil {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

// vector reads one opaque<V>: a 1, 2 or 4 byte length in its shortest form, then that many bytes.
func (r *reader) vector(what string) []byte {
	first := r.take(1, what+" length")
	if first == nil {
		return nil
	}
	var n int
	switch first[0] >> 6 {
	case 0:
		n = int(first[0] & 0x3f)
	case 1:
		rest := r.take(1, what+" length")
		if rest == nil {
			return nil
		}
		n = int(first[0]&0x3f)<<8 | int(rest[0])
		if n < 64 {
			r.fail(what + " length is not in its shortest form")
			return nil
		}
	case 2:
		rest := r.take(3, what+" length")
		if rest == nil {
			return nil
		}
		n = int(first[0]&0x3f)<<24 | int(rest[0])<<16 | int(rest[1])<<8 | int(rest[2])
		if n < 16384 {
			r.fail(what + " length is not in its shortest form")
			return nil
		}
	default:
		r.fail(what + " length has an invalid prefix")
		return nil
	}
	return r.take(n, what)
}

// credential reads one Credential and returns it as serialised; only a basic credential is taken.
func (r *reader) credential() []byte {
	start := r.off
	if t := r.u16("credential type"); r.err == nil && t != credentialBasic {
		r.fail("credential is not a basic credential")
		return nil
	}
	if id := r.vector("credential identity"); r.err == nil && len(id) == 0 {
		r.fail("credential identity is empty")
	}
	if r.err != nil {
		return nil
	}
	return r.b[start:r.off]
}

// ReadCredential checks b is exactly one basic Credential (RFC 9420 section 5.3).
func ReadCredential(b []byte) error {
	r := &reader{b: b}
	r.credential()
	if r.err == nil && r.off != len(b) {
		r.fail("bytes after the credential")
	}
	return r.err
}

// signContent is SignWithLabel's SignContent: the label and the content, each an opaque<V> (RFC 9420 section 5.1.2).
func signContent(label string, content []byte) []byte {
	var b bytes.Buffer
	for _, v := range [][]byte{[]byte(label), content} {
		writeVectorLen(&b, len(v))
		b.Write(v)
	}
	return b.Bytes()
}

func writeVectorLen(b *bytes.Buffer, n int) {
	switch {
	case n < 64:
		b.WriteByte(byte(n))
	case n < 16384:
		b.WriteByte(byte(0x40 | n>>8))
		b.WriteByte(byte(n))
	default:
		b.WriteByte(byte(0x80 | n>>24))
		b.WriteByte(byte(n >> 16))
		b.WriteByte(byte(n >> 8))
		b.WriteByte(byte(n))
	}
}

// ReadKeyPackage reads b as exactly one KeyPackage of MLS 1.0 in a supported cipher suite, whose leaf node is for a
// key package, and checks its signature with the leaf node's own signature key.
func ReadKeyPackage(b []byte) (KeyPackage, error) {
	r := &reader{b: b}
	var kp KeyPackage
	if v := r.u16("version"); r.err == nil && v != versionMLS10 {
		r.fail("version is not MLS 1.0")
	}
	kp.CipherSuite = r.u16("cipher suite")
	if r.err == nil && !Supported(kp.CipherSuite) {
		r.fail(fmt.Sprintf("cipher suite %d is not one Talyvor's chats use", kp.CipherSuite))
	}
	if k := r.vector("init key"); r.err == nil && len(k) == 0 {
		r.fail("init key is empty")
	}
	// LeafNode (section 7.2)
	if k := r.vector("encryption key"); r.err == nil && len(k) == 0 {
		r.fail("encryption key is empty")
	}
	kp.SignatureKey = r.vector("signature key")
	if r.err == nil && len(kp.SignatureKey) != ed25519.PublicKeySize {
		r.fail("signature key is not an Ed25519 public key")
	}
	kp.Credential = r.credential()
	for _, what := range []string{"capabilities versions", "capabilities cipher suites", "capabilities extensions",
		"capabilities proposals", "capabilities credentials"} {
		r.vector(what)
	}
	if src := r.u8("leaf node source"); r.err == nil && src != leafSourceKeyPackage {
		r.fail("leaf node is not a key package's")
	}
	r.u64("lifetime not before")
	notAfter := r.u64("lifetime not after")
	r.vector("leaf node extensions")
	r.vector("leaf node signature")
	// the KeyPackage's own extensions
	exts := r.vector("extensions")
	tbsEnd := r.off
	sig := r.vector("signature")
	if r.err == nil && r.off != len(b) {
		r.fail("bytes after the key package")
	}
	if r.err != nil {
		return KeyPackage{}, r.err
	}
	er := &reader{b: exts}
	for er.err == nil && er.off < len(exts) {
		if er.u16("extension type") == extensionLastResort {
			kp.LastResort = true
		}
		er.vector("extension data")
	}
	if er.err != nil {
		return KeyPackage{}, er.err
	}
	if notAfter > uint64(1<<62) {
		notAfter = 1 << 62
	}
	kp.NotAfter = time.Unix(int64(notAfter), 0).UTC()
	if !ed25519.Verify(kp.SignatureKey, signContent(keyPackageSignedLabel, b[:tbsEnd]), sig) {
		return KeyPackage{}, fmt.Errorf("%w: the key package's signature does not verify with its own signature key", ErrInvalid)
	}
	return kp, nil
}

// ReadKeyPackageMessage reads b as exactly one MLSMessage of MLS 1.0 carrying a KeyPackage (wire format
// mls_key_package, RFC 9420 section 6), as a chat device's native/mls sends key packages and reads claimed ones back
// (B68.80), and reads the KeyPackage with ReadKeyPackage. A bare KeyPackage is refused: no device could add it.
func ReadKeyPackageMessage(b []byte) (KeyPackage, error) {
	r := &reader{b: b}
	if v := r.u16("message version"); r.err == nil && v != versionMLS10 {
		r.fail("message version is not MLS 1.0")
	}
	if w := r.u16("wire format"); r.err == nil && w != WireKeyPackage {
		r.fail(fmt.Sprintf("wire format %d is not mls_key_package: a key package is sent as an MLSMessage", w))
	}
	if r.err != nil {
		return KeyPackage{}, r.err
	}
	return ReadKeyPackage(b[r.off:])
}

// KeyPackageMessage is the KeyPackage kp framed as the MLSMessage ReadKeyPackageMessage reads.
func KeyPackageMessage(kp []byte) []byte {
	return append([]byte{byte(versionMLS10 >> 8), byte(versionMLS10), byte(WireKeyPackage >> 8), byte(WireKeyPackage)}, kp...)
}

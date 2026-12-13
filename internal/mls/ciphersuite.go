package mls

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/cryptobyte"
)

// A CipherSuite defines the cryptographic primitives to be used in group key
// computations: HPKE parameters (KEM, KDF and AEAD), hash, MAC and signature.
//
// Talyvor's fork supports only the two suites its chats use, both X25519, SHA-256 and Ed25519, on Go's standard
// library (crypto/hpke, crypto/hkdf): the upstream library's other suites and its cloudflare/circl dependency are gone.
//
// MLS cipher suites are listed at:
// https://www.iana.org/assignments/mls/mls.xhtml#mls-ciphersuites
type CipherSuite uint16

const (
	CipherSuiteMLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519        CipherSuite = 0x0001
	CipherSuiteMLS_128_DHKEMX25519_CHACHA20POLY1305_SHA256_Ed25519 CipherSuite = 0x0003
)

// String returns the name of the cipher suite.
func (cs CipherSuite) String() string {
	switch cs {
	case CipherSuiteMLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519:
		return "MLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519"
	case CipherSuiteMLS_128_DHKEMX25519_CHACHA20POLY1305_SHA256_Ed25519:
		return "MLS_128_DHKEMX25519_CHACHA20POLY1305_SHA256_Ed25519"
	}
	return fmt.Sprintf("<%d>", uint16(cs))
}

// Supported checks whether a cipher suite is supported by the library.
func (cs CipherSuite) Supported() bool {
	_, ok := cipherSuiteDescriptions[cs]
	return ok
}

func (cs CipherSuite) hash() crypto.Hash {
	desc, ok := cipherSuiteDescriptions[cs]
	if !ok {
		panic(fmt.Errorf("mls: invalid cipher suite %d", cs))
	}
	return desc.hash
}

func (cs CipherSuite) hpke() hpkeSuite {
	desc, ok := cipherSuiteDescriptions[cs]
	if !ok {
		panic(fmt.Errorf("mls: invalid cipher suite %d", cs))
	}
	return desc.hpke
}

func (cs CipherSuite) signatureScheme() signatureScheme {
	desc, ok := cipherSuiteDescriptions[cs]
	if !ok {
		panic(fmt.Errorf("mls: invalid cipher suite %d", cs))
	}
	return desc.sig
}

type cipherSuiteDescription struct {
	hash crypto.Hash
	hpke hpkeSuite
	sig  signatureScheme
}

var cipherSuiteDescriptions = map[CipherSuite]cipherSuiteDescription{
	CipherSuiteMLS_128_DHKEMX25519_AES128GCM_SHA256_Ed25519: {
		hash: crypto.SHA256,
		hpke: hpkeSuite{aead: hpkeAEAD{chacha: false}},
		sig:  ed25519SignatureScheme{},
	},
	CipherSuiteMLS_128_DHKEMX25519_CHACHA20POLY1305_SHA256_Ed25519: {
		hash: crypto.SHA256,
		hpke: hpkeSuite{aead: hpkeAEAD{chacha: true}},
		sig:  ed25519SignatureScheme{},
	},
}

// hpkeSuite is DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and one AEAD, with the shape the upstream code calls.
type hpkeSuite struct{ aead hpkeAEAD }

func (s hpkeSuite) Params() (hpkeKEM, hpkeKDF, hpkeAEAD) { return hpkeKEM{}, hpkeKDF{}, s.aead }

func (s hpkeSuite) hpkeAEAD() hpke.AEAD {
	if s.aead.chacha {
		return hpke.ChaCha20Poly1305()
	}
	return hpke.AES128GCM()
}

type hpkeKEM struct{}

func (hpkeKEM) kem() hpke.KEM { return hpke.DHKEM(ecdh.X25519()) }

// hpkeKDF is HKDF-SHA256.
type hpkeKDF struct{}

func (hpkeKDF) ExtractSize() int { return sha256.Size }

// Extract is HKDF-Extract(salt, secret).
func (hpkeKDF) Extract(secret, salt []byte) []byte {
	prk, err := hkdf.Extract(sha256.New, secret, salt)
	if err != nil {
		panic(fmt.Errorf("mls: HKDF-Extract: %v", err))
	}
	return prk
}

// Expand is HKDF-Expand(prk, info, length).
func (hpkeKDF) Expand(prk, info []byte, length uint) []byte {
	out, err := hkdf.Expand(sha256.New, prk, string(info), int(length))
	if err != nil {
		panic(fmt.Errorf("mls: HKDF-Expand: %v", err))
	}
	return out
}

// hpkeAEAD is AES-128-GCM or ChaCha20-Poly1305.
type hpkeAEAD struct{ chacha bool }

func (a hpkeAEAD) KeySize() uint {
	if a.chacha {
		return chacha20poly1305.KeySize
	}
	return 16
}

func (hpkeAEAD) NonceSize() uint { return 12 }

func (a hpkeAEAD) New(key []byte) (cipher.AEAD, error) {
	if a.chacha {
		return chacha20poly1305.New(key)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (cs CipherSuite) signMAC(key, message []byte) []byte {
	// All cipher suites use HMAC
	mac := hmac.New(cs.hash().New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

func (cs CipherSuite) verifyMAC(key, message, tag []byte) bool {
	return hmac.Equal(tag, cs.signMAC(key, message))
}

func (cs CipherSuite) refHash(label, value []byte) ([]byte, error) {
	var b cryptobyte.Builder
	writeOpaqueVec(&b, label)
	writeOpaqueVec(&b, value)
	in, err := b.Bytes()
	if err != nil {
		return nil, err
	}

	h := cs.hash().New()
	h.Write(in)
	return h.Sum(nil), nil
}

func (cs CipherSuite) expandWithLabel(secret, label, context []byte, length uint16) ([]byte, error) {
	label = append([]byte("MLS 1.0 "), label...)

	var b cryptobyte.Builder
	b.AddUint16(length)
	writeOpaqueVec(&b, label)
	writeOpaqueVec(&b, context)
	kdfLabel, err := b.Bytes()
	if err != nil {
		return nil, err
	}

	_, kdf, _ := cs.hpke().Params()
	return kdf.Expand(secret, kdfLabel, uint(length)), nil
}

func (cs CipherSuite) deriveSecret(secret, label []byte) ([]byte, error) {
	_, kdf, _ := cs.hpke().Params()
	return cs.expandWithLabel(secret, label, nil, uint16(kdf.ExtractSize()))
}

func (cs CipherSuite) signWithLabel(signKey signaturePrivateKey, label, content []byte) ([]byte, error) {
	signContent, err := marshalSignContent(label, content)
	if err != nil {
		return nil, err
	}

	return cs.signatureScheme().Sign(signKey, signContent)
}

func (cs CipherSuite) verifyWithLabel(verifKey signaturePublicKey, label, content, signValue []byte) bool {
	signContent, err := marshalSignContent(label, content)
	if err != nil {
		return false
	}

	return cs.signatureScheme().Verify(verifKey, signContent, signValue)
}

func (cs CipherSuite) encryptWithLabel(publicKey hpkePublicKey, label, context, plaintext []byte) (kemOutput, ciphertext []byte, err error) {
	encryptContext, err := marshalEncryptContext(label, context)
	if err != nil {
		return nil, nil, err
	}

	suite := cs.hpke()
	kem, _, _ := suite.Params()
	pub, err := kem.kem().NewPublicKey(publicKey)
	if err != nil {
		return nil, nil, err
	}
	kemOutput, sender, err := hpke.NewSender(pub, hpke.HKDFSHA256(), suite.hpkeAEAD(), encryptContext)
	if err != nil {
		return nil, nil, err
	}
	ciphertext, err = sender.Seal(nil, plaintext)
	return kemOutput, ciphertext, err
}

func (cs CipherSuite) decryptWithLabel(privateKey hpkePrivateKey, label, context, kemOutput, ciphertext []byte) ([]byte, error) {
	encryptContext, err := marshalEncryptContext(label, context)
	if err != nil {
		return nil, err
	}

	suite := cs.hpke()
	kem, _, _ := suite.Params()
	priv, err := kem.kem().NewPrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	recipient, err := hpke.NewRecipient(kemOutput, priv, hpke.HKDFSHA256(), suite.hpkeAEAD(), encryptContext)
	if err != nil {
		return nil, err
	}
	return recipient.Open(nil, ciphertext)
}

func (cs CipherSuite) generateEncryptionKeyPair() (hpkePublicKey, hpkePrivateKey, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return priv.PublicKey().Bytes(), priv.Bytes(), nil
}

func (cs CipherSuite) deriveEncryptionKeyPair(seed []byte) (hpkePublicKey, hpkePrivateKey, error) {
	kem, _, _ := cs.hpke().Params()
	priv, err := kem.kem().DeriveKeyPair(seed)
	if err != nil {
		return nil, nil, err
	}
	rawPriv, err := priv.Bytes()
	if err != nil {
		return nil, nil, err
	}
	return priv.PublicKey().Bytes(), rawPriv, nil
}

// encryptionPublicKey is the X25519 public key of privateKey.
func encryptionPublicKey(privateKey hpkePrivateKey) (hpkePublicKey, error) {
	priv, err := ecdh.X25519().NewPrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	return priv.PublicKey().Bytes(), nil
}

func marshalSignContent(label, content []byte) ([]byte, error) {
	label = append([]byte("MLS 1.0 "), label...)

	var b cryptobyte.Builder
	writeOpaqueVec(&b, label)
	writeOpaqueVec(&b, content)
	return b.Bytes()
}

func marshalEncryptContext(label, context []byte) ([]byte, error) {
	label = append([]byte("MLS 1.0 "), label...)

	var b cryptobyte.Builder
	writeOpaqueVec(&b, label)
	writeOpaqueVec(&b, context)
	return b.Bytes()
}

type signatureScheme interface {
	Sign(signKey, message []byte) ([]byte, error)
	Verify(publicKey, message, sig []byte) bool
	GenerateKeyPair() (publicKey, privateKey []byte, err error)
}

type ed25519SignatureScheme struct{}

func (ed25519SignatureScheme) Sign(signKey, message []byte) ([]byte, error) {
	if len(signKey) != ed25519.SeedSize {
		return nil, fmt.Errorf("mls: invalid Ed25519 private key size")
	}
	priv := ed25519.NewKeyFromSeed(signKey)
	return ed25519.Sign(priv, message), nil
}

func (ed25519SignatureScheme) Verify(publicKey, message, sig []byte) bool {
	if len(publicKey) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(publicKey), message, sig)
}

func (ed25519SignatureScheme) GenerateKeyPair() (publicKey, privateKey []byte, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return []byte(pub), priv.Seed(), nil
}

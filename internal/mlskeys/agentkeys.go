package mlskeys

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"time"
)

// agentkeys.go — B68.39: the one place Lens makes MLS keys, for an AI agent's own chat device. A person's device makes
// its keys itself and Lens never holds them; an agent has no phone, so Lens makes its keys and hands them on only
// sealed (internal/economy chat_agents.go). These are built as OpenMLS serialises them in cipher suite 1, which
// ReadKeyPackage reads.

// BasicCredential is a basic credential (RFC 9420 section 5.3) naming identity, as serialised.
func BasicCredential(identity []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, credentialBasic)
	writeVectorLen(&b, len(identity))
	b.Write(identity)
	return b.Bytes()
}

// CredentialIdentity is the identity a basic credential (as serialised) names.
func CredentialIdentity(credential []byte) ([]byte, error) {
	if err := ReadCredential(credential); err != nil {
		return nil, err
	}
	r := &reader{b: credential}
	r.u16("credential type")
	return r.vector("credential identity"), r.err
}

// unixSeconds is t as a lifetime's seconds since 1970; 0 for a time before it.
func unixSeconds(t time.Time) uint64 {
	s := t.Unix()
	if s < 0 {
		return 0
	}
	return uint64(s)
}

func writeVector(b *bytes.Buffer, v []byte) {
	writeVectorLen(b, len(v))
	b.Write(v)
}

func signWithLabel(priv ed25519.PrivateKey, label string, content []byte) []byte {
	return ed25519.Sign(priv, signContent("MLS 1.0 "+label, content))
}

// AgentKeyPackage is one key package for an agent's device, and the private halves of its two HPKE keys (X25519).
type AgentKeyPackage struct {
	KeyPackage    []byte
	InitKey       []byte // the HPKE private key a Welcome to it is sealed to
	EncryptionKey []byte // its leaf's HPKE private key, for the group's path secrets
}

// NewAgentKeyPackage makes a one-time key package in cipher suite 1 for the device whose signature key is sig and
// whose credential is credential (as serialised), valid until notAfter.
func NewAgentKeyPackage(sig ed25519.PrivateKey, credential []byte, notAfter time.Time) (AgentKeyPackage, error) {
	if err := ReadCredential(credential); err != nil {
		return AgentKeyPackage{}, err
	}
	initKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return AgentKeyPackage{}, fmt.Errorf("mlskeys: init key: %w", err)
	}
	encKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return AgentKeyPackage{}, fmt.Errorf("mlskeys: encryption key: %w", err)
	}
	var leaf bytes.Buffer
	writeVector(&leaf, encKey.PublicKey().Bytes())
	writeVector(&leaf, sig.Public().(ed25519.PublicKey))
	leaf.Write(credential)
	writeVector(&leaf, []byte{0, byte(versionMLS10)})      // capabilities: versions
	writeVector(&leaf, []byte{0, byte(SuiteX25519AES128)}) // cipher suites
	writeVector(&leaf, nil)                                // extensions
	writeVector(&leaf, nil)                                // proposals
	writeVector(&leaf, []byte{0, byte(credentialBasic)})   // credentials
	leaf.WriteByte(leafSourceKeyPackage)
	_ = binary.Write(&leaf, binary.BigEndian, unixSeconds(time.Now().Add(-time.Hour)))
	_ = binary.Write(&leaf, binary.BigEndian, unixSeconds(notAfter))
	writeVector(&leaf, nil) // leaf node extensions
	writeVector(&leaf, signWithLabel(sig, "LeafNodeTBS", leaf.Bytes()))

	var tbs bytes.Buffer
	_ = binary.Write(&tbs, binary.BigEndian, versionMLS10)
	_ = binary.Write(&tbs, binary.BigEndian, SuiteX25519AES128)
	writeVector(&tbs, initKey.PublicKey().Bytes())
	tbs.Write(leaf.Bytes())
	writeVector(&tbs, nil) // key package extensions: a one-time package, never last resort
	out := bytes.NewBuffer(append([]byte(nil), tbs.Bytes()...))
	writeVector(out, signWithLabel(sig, "KeyPackageTBS", tbs.Bytes()))
	return AgentKeyPackage{KeyPackage: out.Bytes(), InitKey: initKey.Bytes(), EncryptionKey: encKey.Bytes()}, nil
}

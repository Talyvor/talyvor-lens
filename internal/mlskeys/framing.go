package mlskeys

import (
	"crypto/sha256"
	"fmt"
)

// framing.go — B68.22: the public framing of MLS messages (RFC 9420 section 6), which is all the delivery service for
// encrypted chats reads. Of every message it reads the wire format, the group id, the epoch and the content type. Of a
// PublicMessage (a proposal or a Commit, which Talyvor's apps send in the clear so the delivery service can follow a
// group's members) it also reads the sender's leaf and the Add and Remove proposals; of a Welcome, which key packages
// it is for. It never reads an application message's content, which is a PrivateMessage it cannot open.

// Wire formats (section 6) and content types (section 6) Lens reads.
const (
	WirePublicMessage  uint16 = 1
	WirePrivateMessage uint16 = 2
	WireWelcome        uint16 = 3
	WireKeyPackage     uint16 = 5 // mls_key_package: how a chat device sends and reads key packages (B68.80)

	ContentApplication uint8 = 1
	ContentProposal    uint8 = 2
	ContentCommit      uint8 = 3

	ProposalAdd    uint16 = 1
	ProposalRemove uint16 = 3

	senderMember             uint8 = 1
	proposalOrRefProposal    uint8 = 1
	proposalOrRefReference   uint8 = 2
	proposalReferenceLabel         = "MLS 1.0 Proposal Reference"
	keyPackageReferenceLabel       = "MLS 1.0 KeyPackage Reference"
	pskExternal              uint8 = 1
	pskResumption            uint8 = 2
	leafSourceUpdate         uint8 = 2
	leafSourceCommit         uint8 = 3
)

// Proposal is what Lens reads of one: its type, and for an Add the key package, for a Remove the leaf.
type Proposal struct {
	Type       uint16
	Add        *AddedKeyPackage
	RemoveLeaf uint32
}

// ProposalOrRef is one entry of a Commit: a proposal by value, or the reference of one sent before.
type ProposalOrRef struct {
	Proposal *Proposal
	Ref      []byte
}

// Message is what Lens reads of an MLSMessage that is not a Welcome.
type Message struct {
	WireFormat  uint16
	GroupID     []byte
	Epoch       uint64
	ContentType uint8
	// A PublicMessage's sender leaf (always a member: Lens takes no external sender).
	SenderLeaf uint32
	// A PublicMessage proposal: the proposal, and its reference (section 5.2) for a Commit to name it by.
	Proposal    *Proposal
	ProposalRef []byte
	// A PublicMessage Commit: the proposals it names.
	Commit []ProposalOrRef
}

// Welcome is what Lens reads of a Welcome: the references of the key packages it is for.
type Welcome struct {
	CipherSuite uint16
	KeyPackages [][]byte
}

// refHash is RefHash(label, value) with SHA-256, the hash of both of Talyvor's cipher suites (section 5.2).
func refHash(label string, value []byte) []byte {
	h := sha256.Sum256(signContent(label, value))
	return h[:]
}

// KeyPackageRef is the reference a Welcome names a key package by (section 5.2).
func KeyPackageRef(kp []byte) []byte { return refHash(keyPackageReferenceLabel, kp) }

func (r *reader) u32(what string) uint32 {
	if v := r.take(4, what); v != nil {
		return uint32(v[0])<<24 | uint32(v[1])<<16 | uint32(v[2])<<8 | uint32(v[3])
	}
	return 0
}

// AddedKeyPackage is the key package an Add proposal carries, as ReadKeyPackage reads it, and its bytes.
type AddedKeyPackage struct {
	KeyPackage
	Raw []byte
}

// keyPackage finds the extent of the KeyPackage at r (section 10) and reads it with ReadKeyPackage, its signature
// checked.
func (r *reader) keyPackage() *AddedKeyPackage {
	start := r.off
	r.u16("version")
	r.u16("cipher suite")
	r.vector("init key")
	r.leafNode()
	r.vector("extensions")
	r.vector("signature")
	if r.err != nil {
		return nil
	}
	raw := r.b[start:r.off]
	kp, err := ReadKeyPackage(raw)
	if err != nil {
		r.err = err
		return nil
	}
	return &AddedKeyPackage{KeyPackage: kp, Raw: raw}
}

// leafNode reads past one LeafNode (section 7.2).
func (r *reader) leafNode() {
	r.vector("encryption key")
	r.vector("signature key")
	r.credential()
	for _, what := range []string{"capabilities versions", "capabilities cipher suites", "capabilities extensions",
		"capabilities proposals", "capabilities credentials"} {
		r.vector(what)
	}
	switch src := r.u8("leaf node source"); {
	case r.err != nil:
	case src == leafSourceKeyPackage:
		r.u64("lifetime not before")
		r.u64("lifetime not after")
	case src == leafSourceUpdate:
	case src == leafSourceCommit:
		r.vector("parent hash")
	default:
		r.fail("leaf node source is unknown")
	}
	r.vector("leaf node extensions")
	r.vector("leaf node signature")
}

// proposal reads one Proposal (section 12.1). Lens takes the types RFC 9420 defines but ReInit and ExternalInit,
// which change a group in ways the delivery service does not follow.
func (r *reader) proposal() *Proposal {
	p := &Proposal{Type: r.u16("proposal type")}
	if r.err != nil {
		return nil
	}
	switch p.Type {
	case ProposalAdd:
		p.Add = r.keyPackage()
	case 2: // update
		r.leafNode()
	case ProposalRemove:
		p.RemoveLeaf = r.u32("removed leaf")
	case 4: // pre-shared key
		switch t := r.u8("psk type"); {
		case r.err != nil:
		case t == pskExternal:
			r.vector("psk id")
		case t == pskResumption:
			r.u8("psk usage")
			r.vector("psk group id")
			r.u64("psk epoch")
		default:
			r.fail("psk type is unknown")
		}
		r.vector("psk nonce")
	case 7: // group context extensions
		r.vector("extensions")
	default:
		r.fail(fmt.Sprintf("proposal type %d is not one Talyvor's chats send", p.Type))
	}
	if r.err != nil {
		return nil
	}
	return p
}

// ReadMessage reads b as exactly one MLSMessage of MLS 1.0 that is a PublicMessage from a member or a PrivateMessage.
func ReadMessage(b []byte) (Message, error) {
	r := &reader{b: b}
	var m Message
	if v := r.u16("version"); r.err == nil && v != versionMLS10 {
		r.fail("version is not MLS 1.0")
	}
	m.WireFormat = r.u16("wire format")
	if r.err != nil {
		return Message{}, r.err
	}
	switch m.WireFormat {
	case WirePrivateMessage:
		m.GroupID = r.vector("group id")
		m.Epoch = r.u64("epoch")
		m.ContentType = r.u8("content type")
		r.vector("authenticated data")
		r.vector("encrypted sender data")
		r.vector("ciphertext")
	case WirePublicMessage:
		m.GroupID = r.vector("group id")
		m.Epoch = r.u64("epoch")
		if t := r.u8("sender type"); r.err == nil && t != senderMember {
			r.fail("sender is not a member of the group")
		}
		m.SenderLeaf = r.u32("sender leaf")
		r.vector("authenticated data")
		m.ContentType = r.u8("content type")
		if r.err != nil {
			break
		}
		switch m.ContentType {
		case ContentProposal:
			m.Proposal = r.proposal()
		case ContentCommit:
			proposals := r.vector("commit proposals")
			pr := &reader{b: proposals}
			for pr.err == nil && pr.off < len(proposals) {
				switch t := pr.u8("proposal or reference"); {
				case pr.err != nil:
				case t == proposalOrRefProposal:
					if p := pr.proposal(); p != nil {
						m.Commit = append(m.Commit, ProposalOrRef{Proposal: p})
					}
				case t == proposalOrRefReference:
					m.Commit = append(m.Commit, ProposalOrRef{Ref: pr.vector("proposal reference")})
				default:
					pr.fail("proposal or reference is neither")
				}
			}
			if pr.err != nil {
				r.err = pr.err
				break
			}
			if present := r.u8("commit path present"); r.err == nil && present == 1 {
				r.leafNode()
				r.vector("update path nodes")
			} else if r.err == nil && present != 0 {
				r.fail("commit path presence is neither")
			}
		default:
			r.fail("a public message is a proposal or a commit")
		}
		r.vector("signature")
		if m.ContentType == ContentCommit {
			r.vector("confirmation tag")
		}
		if r.err == nil && m.ContentType == ContentProposal {
			// AuthenticatedContent: the wire format, the framed content and its auth data (section 6.1).
			m.ProposalRef = refHash(proposalReferenceLabel, b[2:r.off])
		}
		r.vector("membership tag")
	default:
		r.fail("wire format is not a public or private message")
	}
	if r.err == nil && r.off != len(b) {
		r.fail("bytes after the message")
	}
	if r.err == nil && len(m.GroupID) == 0 {
		r.fail("group id is empty")
	}
	if r.err != nil {
		return Message{}, r.err
	}
	return m, nil
}

// ReadWelcome reads b as exactly one MLSMessage of MLS 1.0 that is a Welcome (section 12.4.3.1).
func ReadWelcome(b []byte) (Welcome, error) {
	r := &reader{b: b}
	var w Welcome
	if v := r.u16("version"); r.err == nil && v != versionMLS10 {
		r.fail("version is not MLS 1.0")
	}
	if f := r.u16("wire format"); r.err == nil && f != WireWelcome {
		r.fail("wire format is not a welcome")
	}
	w.CipherSuite = r.u16("cipher suite")
	secrets := r.vector("secrets")
	r.vector("encrypted group info")
	if r.err == nil && r.off != len(b) {
		r.fail("bytes after the welcome")
	}
	sr := &reader{b: secrets}
	for r.err == nil && sr.err == nil && sr.off < len(secrets) {
		w.KeyPackages = append(w.KeyPackages, sr.vector("new member"))
		sr.vector("kem output")
		sr.vector("encrypted group secrets")
	}
	if r.err == nil {
		r.err = sr.err
	}
	if r.err == nil && len(w.KeyPackages) == 0 {
		r.fail("welcome is for nobody")
	}
	if r.err != nil {
		return Welcome{}, r.err
	}
	return w, nil
}

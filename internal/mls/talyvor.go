package mls

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"golang.org/x/crypto/cryptobyte"
)

// talyvor.go — B68.76: what Talyvor added to the fork so Lens's agent service can be a member of a chat. A member
// processes each message from the delivery service in order (ProcessMessage) and learns who sent it; it sends each
// application message at the next generation of its own ratchet, so a phone's OpenMLS opens every one; and it keeps
// its group between calls as one byte string (MarshalState, UnmarshalState) that Lens seals before it stores it.

var (
	// ErrOwnMessage is this member's own message coming back from the delivery service: it is never opened again.
	ErrOwnMessage = errors.New("mls: the message is this member's own")
	// ErrRemoved: a Commit removed this member; the group reads and sends nothing more.
	ErrRemoved = errors.New("mls: this member was removed from the group")
	// ErrReplay is an application message at a generation its sender already used.
	ErrReplay = errors.New("mls: the message's generation was already used")
)

var errMalformed = errors.New("mls: malformed message")

// recoverMalformed turns a panic on input the upstream code did not bound into an error: Lens's process never panics
// on what a chat's member sent.
func recoverMalformed(err *error) {
	if r := recover(); r != nil {
		*err = errMalformed
	}
}

// maxForwardDistance bounds how far ahead of the last a sender's message may be, as OpenMLS's default does.
const maxForwardDistance = 1000

// MessageKind is what a processed message was.
type MessageKind int

const (
	KindApplication MessageKind = iota + 1
	KindProposal
	KindCommit
)

// Processed is one message the group processed: what it was, who sent it (their leaf and their basic credential's
// identity), an application message's data, and whether a Commit removed this member.
type Processed struct {
	Kind           MessageKind
	SenderLeaf     uint32
	SenderIdentity []byte
	Data           []byte
	Removed        bool
}

func (group *Group) processedFrom(sender leafIndex) Processed {
	out := Processed{SenderLeaf: uint32(sender)}
	if leaf := group.tree.getLeaf(sender); leaf != nil && leaf.credential.credentialType == credentialTypeBasic {
		out.SenderIdentity = append([]byte(nil), leaf.credential.identity...)
	}
	return out
}

// ProcessMessage processes raw, one MLSMessage for the group: a PublicMessage proposal or Commit, or a PrivateMessage
// application message. A message the group cannot verify or open changes nothing and is an error; malformed input
// never panics.
func (group *Group) ProcessMessage(raw []byte) (out Processed, err error) {
	if group.removed {
		return Processed{}, ErrRemoved
	}
	defer func() {
		if r := recover(); r != nil {
			out, err = Processed{}, errMalformed
		}
	}()
	var msg mlsMessage
	if err := unmarshal(raw, &msg); err != nil {
		return Processed{}, fmt.Errorf("failed to unmarshal MLS message: %v", err)
	}
	switch msg.wireFormat {
	case wireFormatMLSPublicMessage:
		return group.processPublicMessage(msg.publicMessage)
	case wireFormatMLSPrivateMessage:
		return group.processPrivateMessage(msg.privateMessage)
	default:
		return Processed{}, fmt.Errorf("mls: unsupported wire format: %v", msg.wireFormat)
	}
}

// GroupID is the group's id.
func (group *Group) GroupID() GroupID { return append(GroupID(nil), group.groupContext.groupID...) }

// Epoch is the group's epoch.
func (group *Group) Epoch() uint64 { return group.groupContext.epoch }

// Removed says a Commit removed this member.
func (group *Group) Removed() bool { return group.removed }

// ratchetRoot is leaf's ratchet for contentType at generation 0 in this epoch.
func (group *Group) ratchetRoot(leaf leafIndex, contentType contentType) (ratchetSecret, error) {
	cs := group.groupContext.cipherSuite
	encryptionSecret, err := cs.deriveSecret(group.epochSecret, secretLabelEncryption)
	if err != nil {
		return ratchetSecret{}, fmt.Errorf("failed to derive encryption secret: %v", err)
	}
	secretTree, err := deriveSecretTree(cs, group.tree.numLeaves(), encryptionSecret)
	if err != nil {
		return ratchetSecret{}, fmt.Errorf("failed to derive secret tree: %v", err)
	}
	root, err := secretTree.deriveRatchetRoot(cs, leaf.nodeIndex(), ratchetLabelFromContentType(contentType))
	if err != nil {
		return ratchetSecret{}, fmt.Errorf("failed to derive secret ratchet tree root: %v", err)
	}
	return root, nil
}

// clearRatchets overwrites and drops the epoch's ratchets.
func (group *Group) clearRatchets() {
	if group.sendRatchet != nil {
		clear(group.sendRatchet.secret)
	}
	for _, r := range group.recvRatchets {
		clear(r.secret)
	}
	group.sendRatchet, group.recvRatchets = nil, nil
}

// zeroSecrets overwrites the group's secrets and private keys.
func (group *Group) zeroSecrets() {
	group.clearRatchets()
	for _, b := range [][]byte{group.epochSecret, group.initSecret, group.pskSecret, group.signaturePriv} {
		clear(b)
	}
	for _, k := range group.privTree {
		clear(k)
	}
	group.privTree = nil
	group.pendingProposals = nil
}

// Wipe overwrites the group's secrets and private keys; the group is unusable after.
func (group *Group) Wipe() {
	group.zeroSecrets()
	group.removed = true
}

// NewKeyPairPackage is a key package (as serialised, without an MLSMessage header) with its private keys: the HPKE
// init and encryption keys and the Ed25519 signature key's 32-byte seed.
func NewKeyPairPackage(keyPackage, initKey, encryptionKey, signatureSeed []byte) (*KeyPairPackage, error) {
	var pkg KeyPackage
	if err := unmarshal(keyPackage, &pkg); err != nil {
		return nil, fmt.Errorf("mls: key package: %v", err)
	}
	return &KeyPairPackage{Public: pkg, Private: PrivateKeyPackage{InitKey: initKey, EncryptionKey: encryptionKey, SignatureKey: signatureSeed}}, nil
}

// stateVersion is the version of MarshalState's encoding.
const stateVersion uint8 = 1

// MarshalState is everything the group needs to go on, private keys and secrets included, as one byte string. It is
// secret: Lens seals it before it is stored.
func (group *Group) MarshalState() ([]byte, error) {
	var b cryptobyte.Builder
	b.AddUint8(stateVersion)
	writeOptional(&b, group.removed)
	group.groupContext.marshal(&b)
	group.tree.marshal(&b)
	writeOpaqueVec(&b, group.interimTranscriptHash)
	writeOpaqueVec(&b, group.pskSecret)
	writeOpaqueVec(&b, group.epochSecret)
	writeOpaqueVec(&b, group.initSecret)
	b.AddUint32(uint32(group.myLeafIndex))
	writeVector(&b, len(group.privTree), func(b *cryptobyte.Builder, i int) {
		writeOptional(b, group.privTree[i] != nil)
		if group.privTree[i] != nil {
			writeOpaqueVec(b, group.privTree[i])
		}
	})
	writeOpaqueVec(&b, group.signaturePriv)
	writeVector(&b, len(group.pendingProposals), func(b *cryptobyte.Builder, i int) {
		pp := group.pendingProposals[i]
		writeOpaqueVec(b, pp.ref)
		pp.proposal.marshal(b)
		b.AddUint32(uint32(pp.sender))
	})
	writeOptional(&b, group.sendRatchet != nil)
	if group.sendRatchet != nil {
		writeOpaqueVec(&b, group.sendRatchet.secret)
		b.AddUint32(group.sendRatchet.generation)
	}
	leaves := make([]leafIndex, 0, len(group.recvRatchets))
	for li := range group.recvRatchets {
		leaves = append(leaves, li)
	}
	sort.Slice(leaves, func(i, j int) bool { return leaves[i] < leaves[j] })
	writeVector(&b, len(leaves), func(b *cryptobyte.Builder, i int) {
		b.AddUint32(uint32(leaves[i]))
		writeOpaqueVec(b, group.recvRatchets[leaves[i]].secret)
		b.AddUint32(group.recvRatchets[leaves[i]].generation)
	})
	return b.Bytes()
}

// UnmarshalState is the group MarshalState wrote.
func UnmarshalState(raw []byte) (*Group, error) {
	s := cryptobyte.String(raw)
	var version uint8
	if !s.ReadUint8(&version) || version != stateVersion {
		return nil, fmt.Errorf("mls: not a group state this version reads")
	}
	group := &Group{}
	err := func() error {
		if !readOptional(&s, &group.removed) {
			return io.ErrUnexpectedEOF
		}
		if err := group.groupContext.unmarshal(&s); err != nil {
			return err
		}
		if !group.groupContext.cipherSuite.Supported() {
			return fmt.Errorf("mls: unsupported cipher suite %v", group.groupContext.cipherSuite)
		}
		if err := group.tree.unmarshal(&s); err != nil {
			return err
		}
		for _, v := range []*[]byte{&group.interimTranscriptHash, &group.pskSecret, &group.epochSecret, &group.initSecret} {
			if !readOpaqueVec(&s, v) {
				return io.ErrUnexpectedEOF
			}
		}
		if !s.ReadUint32((*uint32)(&group.myLeafIndex)) {
			return io.ErrUnexpectedEOF
		}
		err := readVector(&s, func(s *cryptobyte.String) error {
			var has bool
			var k []byte
			if !readOptional(s, &has) || (has && !readOpaqueVec(s, &k)) {
				return io.ErrUnexpectedEOF
			}
			group.privTree = append(group.privTree, k)
			return nil
		})
		if err != nil {
			return err
		}
		if len(group.privTree) > len(group.tree) {
			return fmt.Errorf("mls: more private keys than nodes")
		}
		for len(group.privTree) < len(group.tree) {
			group.privTree = append(group.privTree, nil)
		}
		if !readOpaqueVec(&s, (*[]byte)(&group.signaturePriv)) {
			return io.ErrUnexpectedEOF
		}
		err = readVector(&s, func(s *cryptobyte.String) error {
			var pp pendingProposal
			pp.proposal = new(proposal)
			if !readOpaqueVec(s, (*[]byte)(&pp.ref)) {
				return io.ErrUnexpectedEOF
			}
			if err := pp.proposal.unmarshal(s); err != nil {
				return err
			}
			if !s.ReadUint32((*uint32)(&pp.sender)) {
				return io.ErrUnexpectedEOF
			}
			group.pendingProposals = append(group.pendingProposals, pp)
			return nil
		})
		if err != nil {
			return err
		}
		var sending bool
		if !readOptional(&s, &sending) {
			return io.ErrUnexpectedEOF
		}
		if sending {
			var r ratchetSecret
			if !readOpaqueVec(&s, &r.secret) || !s.ReadUint32(&r.generation) {
				return io.ErrUnexpectedEOF
			}
			group.sendRatchet = &r
		}
		return readVector(&s, func(s *cryptobyte.String) error {
			var li uint32
			var r ratchetSecret
			if !s.ReadUint32(&li) || !readOpaqueVec(s, &r.secret) || !s.ReadUint32(&r.generation) {
				return io.ErrUnexpectedEOF
			}
			if group.recvRatchets == nil {
				group.recvRatchets = map[leafIndex]ratchetSecret{}
			}
			group.recvRatchets[leafIndex(li)] = r
			return nil
		})
	}()
	if err != nil {
		return nil, fmt.Errorf("mls: group state: %v", err)
	}
	if !s.Empty() {
		return nil, fmt.Errorf("mls: group state has %d excess bytes", len(s))
	}
	if !group.removed && group.tree.getLeaf(group.myLeafIndex) == nil {
		return nil, fmt.Errorf("mls: group state: this member's leaf is blank")
	}
	return group, nil
}

// GroupFromWelcomeAt is GroupFromWelcome checking the members' lifetimes at now: a test joins as of when its Welcome
// was made.
func GroupFromWelcomeAt(welcome *Welcome, keyPairPkg *KeyPairPackage, now time.Time) (group *Group, err error) {
	defer recoverMalformed(&err)
	keyPkgRef, err := keyPairPkg.Public.GenerateRef()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key package ref: %v", err)
	}
	groupSecrets, err := welcome.decryptGroupSecrets(keyPkgRef, keyPairPkg.Private.InitKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt group secrets: %v", err)
	}
	if len(groupSecrets.psks) != 0 {
		return nil, fmt.Errorf("mls: group secret PSKs are not yet supported")
	}
	return groupFromSecrets(welcome, keyPairPkg, groupSecrets, &groupFromSecretsOptions{now: func() time.Time { return now }})
}

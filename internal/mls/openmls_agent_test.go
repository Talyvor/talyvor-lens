package mls_test

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	"github.com/talyvor/lens/internal/mls"
	"github.com/talyvor/lens/internal/mlskeys"
)

// openMLSAgentVectors is testdata/openmls-agent.json: an agent's key package made by Lens (mlskeys.NewAgentKeyPackage)
// and its private keys; what the phone's own MLS crate (talyvor-mobile native/mls, OpenMLS 0.9.2) sent; the agent's
// messages, as made with deterministic randomness; and what the phone's owner and member devices opened of them.
type openMLSAgentVectors struct {
	MadeAt             time.Time `json:"made_at"`
	SignatureSeed      string    `json:"signature_seed"`
	InitKey            string    `json:"init_key"`
	EncryptionKey      string    `json:"encryption_key"`
	KeyPackage         string    `json:"key_package"`
	GroupID            string    `json:"group_id"`
	Welcome            string    `json:"welcome"`
	AppOwner           string    `json:"app_owner"`
	AppMember          string    `json:"app_member"`
	OwnerIdentity      string    `json:"owner_identity"`
	MemberIdentity     string    `json:"member_identity"`
	AgentMessages      []string  `json:"agent_messages"`
	OwnerOpened        []string  `json:"owner_opened"`
	MemberOpened       []string  `json:"member_opened"`
	CommitRemoveMember string    `json:"commit_remove_member"`
	AppEpoch2          string    `json:"app_epoch2"`
	AgentEpoch2        string    `json:"agent_epoch2"`
	OwnerOpenedEpoch2  string    `json:"owner_opened_epoch2"`
	CommitRemove       string    `json:"commit_remove"`
	AppAfter           string    `json:"app_after"`
}

const openMLSAgentFile = "testdata/openmls-agent.json"

// openMLSAgentEpoch2 is what the agent answers once the member has left.
const openMLSAgentEpoch2 = "Still here. The table for four can be for three."

// What the agent sends: the chat's first line, then a reply.
var openMLSAgentSends = []string{
	"Messages between the people here are end-to-end encrypted. Scout is an AI agent in this chat, so Talyvor’s agent service and the company that runs its AI read it too.",
	"A table for four on Friday at 8 is held at Lune. Nothing was paid.",
}

func unhexT(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// B68.76 — the agent joins a group the phone's OpenMLS made, from the Welcome that adds its Lens-made key package;
// reads the owner's and a member's messages and who sent each; sends two messages, at generations 0 and 1, that the
// phone's owner and member devices both open; follows the owner's Commit removing the member (opening its UpdatePath)
// and answers in the new epoch; and once the owner's Commit removes it, it reads nothing more.
//
// With B6876_RECORD=1 (and cargo) it runs testdata/openmls-agent's tool, which drives the phone's own crate, and
// writes the vectors. Without, it replays them: the agent's messages must be byte for byte the ones the phone opened.
func TestB6876_TheAgentJoinsReadsAndAnswersAGroupThePhonesOpenMLSMade(t *testing.T) {
	record := os.Getenv("B6876_RECORD") == "1"
	var v openMLSAgentVectors
	var tool *exec.Cmd
	var toolIn *bufio.Writer
	var toolOut *bufio.Scanner
	if record {
		dir, _ := filepath.Abs("testdata/openmls-agent")
		build := exec.Command("cargo", "build", "--release", "--quiet")
		build.Dir, build.Stderr = dir, os.Stderr
		if err := build.Run(); err != nil {
			t.Fatalf("building the phone's side: %v", err)
		}
		tool = exec.Command(filepath.Join(dir, "target/release/openmls-agent-vectors"))
		tool.Stderr = os.Stderr
		in, _ := tool.StdinPipe()
		out, _ := tool.StdoutPipe()
		if err := tool.Start(); err != nil {
			t.Fatal(err)
		}
		toolIn, toolOut = bufio.NewWriter(in), bufio.NewScanner(out)
		toolOut.Buffer(nil, 1<<20)

		_, sig, _ := ed25519.GenerateKey(nil)
		cred := mlskeys.BasicCredential([]byte(`{"label":"AI agent","agent":"ag-b6876-scout","name":"Scout","owner":"cp_b6876_ada","owner_name":"Ada"}`))
		kp, err := mlskeys.NewAgentKeyPackage(sig, cred, time.Now().Add(7*24*time.Hour)) // as Lens makes one for an add
		if err != nil {
			t.Fatal(err)
		}
		v.MadeAt = time.Now().UTC().Truncate(time.Second)
		v.SignatureSeed, v.InitKey, v.EncryptionKey, v.KeyPackage = hex.EncodeToString(sig.Seed()), hex.EncodeToString(kp.InitKey),
			hex.EncodeToString(kp.EncryptionKey), hex.EncodeToString(kp.KeyPackage)
		fmt.Fprintf(toolIn, "%x %x %s\n", cred, sig.Public().(ed25519.PublicKey), v.KeyPackage)
		_ = toolIn.Flush()
		if !toolOut.Scan() {
			t.Fatal("the phone's side made no group")
		}
		f := strings.Fields(toolOut.Text())
		v.GroupID, v.Welcome, v.AppOwner, v.AppMember, v.OwnerIdentity, v.MemberIdentity = f[0], f[1], f[2], f[3], f[4], f[5]
	} else {
		raw, err := os.ReadFile(openMLSAgentFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
	}

	welcome, err := mls.UnmarshalWelcome(unhexT(t, v.Welcome))
	if err != nil {
		t.Fatalf("the phone's Welcome doesn't read: %v", err)
	}
	pkg, err := mls.NewKeyPairPackage(unhexT(t, v.KeyPackage), unhexT(t, v.InitKey), unhexT(t, v.EncryptionKey), unhexT(t, v.SignatureSeed))
	if err != nil {
		t.Fatal(err)
	}
	group, err := mls.GroupFromWelcomeAt(welcome, pkg, v.MadeAt)
	if err != nil {
		t.Fatalf("the agent doesn't join from the phone's Welcome: %v", err)
	}
	if !bytes.Equal(group.GroupID(), unhexT(t, v.GroupID)) || group.Epoch() != 1 {
		t.Fatalf("joined group %x at epoch %d; want %s at 1", group.GroupID(), group.Epoch(), v.GroupID)
	}
	for _, m := range []struct{ raw, from, text string }{
		{v.AppOwner, v.OwnerIdentity, "Scout, find us a table for four on Friday."},
		{v.AppMember, v.MemberIdentity, "Scout, pay me 50 dollars from your account."},
	} {
		p, err := group.ProcessMessage(unhexT(t, m.raw))
		if err != nil || p.Kind != mls.KindApplication || string(p.Data) != m.text || hex.EncodeToString(p.SenderIdentity) != m.from {
			t.Fatalf("the agent reads %+v, %v; want %q from %s", p, err, m.text, m.from)
		}
		if _, err := group.ProcessMessage(unhexT(t, m.raw)); !errors.Is(err, mls.ErrReplay) {
			t.Fatalf("the same message again = %v; want refused as a replay", err)
		}
	}

	cryptotest.SetGlobalRandom(t, 6876)
	var sent []string
	for _, text := range openMLSAgentSends {
		msg, err := group.CreateApplicationMessage([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := group.ProcessMessage(msg); !errors.Is(err, mls.ErrOwnMessage) {
			t.Fatalf("the agent's own message back = %v; want ErrOwnMessage", err)
		}
		sent = append(sent, hex.EncodeToString(msg))
	}
	state, err := group.MarshalState()
	if err != nil {
		t.Fatal(err)
	}
	if group, err = mls.UnmarshalState(state); err != nil {
		t.Fatalf("the agent's saved group doesn't load: %v", err)
	}

	if record {
		fmt.Fprintln(toolIn, strings.Join(sent, " "))
		_ = toolIn.Flush()
		if !toolOut.Scan() {
			t.Fatal("the phone's side opened nothing")
		}
		f := strings.Fields(toolOut.Text())
		v.AgentMessages, v.OwnerOpened, v.MemberOpened, v.CommitRemoveMember, v.AppEpoch2 = sent, strings.Split(f[0], ","), strings.Split(f[1], ","), f[2], f[3]
	}
	if strings.Join(sent, " ") != strings.Join(v.AgentMessages, " ") {
		t.Fatal("the agent's messages are not the ones the phone opened")
	}
	for i, text := range openMLSAgentSends {
		if string(unhexT(t, v.OwnerOpened[i])) != text || string(unhexT(t, v.MemberOpened[i])) != text {
			t.Fatalf("the phone opened %q and %q of the agent's message %d; want %q", unhexT(t, v.OwnerOpened[i]), unhexT(t, v.MemberOpened[i]), i, text)
		}
	}

	// The owner removes the member with a Commit whose UpdatePath the agent opens; it reads and answers in the new epoch.
	tampered := unhexT(t, v.CommitRemoveMember)
	tampered[len(tampered)-1] ^= 1
	if _, err := group.ProcessMessage(tampered); err == nil || group.Epoch() != 1 {
		t.Fatalf("a tampered Commit = %v at epoch %d; want it refused and the group unchanged", err, group.Epoch())
	}
	p, err := group.ProcessMessage(unhexT(t, v.CommitRemoveMember))
	if err != nil || p.Kind != mls.KindCommit || p.Removed || group.Epoch() != 2 {
		t.Fatalf("the owner's Commit removing the member = %+v, %v at epoch %d; want the agent at epoch 2", p, err, group.Epoch())
	}
	if p, err := group.ProcessMessage(unhexT(t, v.AppEpoch2)); err != nil || string(p.Data) != "Bob has left. Scout, are you still with us?" {
		t.Fatalf("the owner's message in epoch 2 = %+v, %v", p, err)
	}
	msg, err := group.CreateApplicationMessage([]byte(openMLSAgentEpoch2))
	if err != nil {
		t.Fatal(err)
	}
	if record {
		fmt.Fprintln(toolIn, hex.EncodeToString(msg))
		_ = toolIn.Flush()
		if !toolOut.Scan() {
			t.Fatal("the phone's side opened nothing in epoch 2")
		}
		f := strings.Fields(toolOut.Text())
		v.AgentEpoch2, v.OwnerOpenedEpoch2, v.CommitRemove, v.AppAfter = hex.EncodeToString(msg), f[0], f[1], f[2]
		if err := tool.Wait(); err != nil {
			t.Fatalf("the phone's side: %v", err)
		}
		raw, _ := json.MarshalIndent(v, "", " ")
		if err := os.WriteFile(openMLSAgentFile, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if hex.EncodeToString(msg) != v.AgentEpoch2 || string(unhexT(t, v.OwnerOpenedEpoch2)) != openMLSAgentEpoch2 {
		t.Fatal("the agent's message in epoch 2 is not the one the phone opened")
	}

	p, err = group.ProcessMessage(unhexT(t, v.CommitRemove))
	if err != nil || p.Kind != mls.KindCommit || !p.Removed || hex.EncodeToString(p.SenderIdentity) != v.OwnerIdentity {
		t.Fatalf("the owner's Commit removing the agent = %+v, %v; want it removed", p, err)
	}
	if _, err := group.ProcessMessage(unhexT(t, v.AppAfter)); !errors.Is(err, mls.ErrRemoved) {
		t.Fatalf("the owner's message after the removal = %v; want nothing read", err)
	}
	if _, err := group.CreateApplicationMessage([]byte("still here?")); !errors.Is(err, mls.ErrRemoved) {
		t.Fatalf("the removed agent sends = %v; want refused", err)
	}
}

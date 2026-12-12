package partners

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ServiceTextMessages sends the texted code a person joins and signs in with (B61.22). Not in Services: it moves
// no money, so it has no rail.
const ServiceTextMessages Service = "text_messages"

// TextSender sends a sign-in code to a phone number.
type TextSender interface {
	// Name identifies the sender on every check it sends.
	Name() string
	// Sandbox is true for a sender that sends nothing: a number it confirms counts for nothing live.
	Sandbox() bool
	// SendCode texts code to phone (E.164).
	SendCode(ctx context.Context, phone, code string) error
}

// InviteTexter texts a phone number the link a person on Talyvor sent them to join (B68.35).
type InviteTexter interface {
	// SendInvite texts phone (E.164) that name asked them to join, with link.
	SendInvite(ctx context.Context, phone, name, link string) error
}

// InviteText is the invite's words: who asked, and the link. Talyvor's name comes first, and the sender's chosen name
// goes in only when it is at most three words of plain letters, apostrophes and hyphens, at most 30 characters: a name
// that could read as a link, a number or an instruction is sent as "Someone", so nobody can make Talyvor's sender text
// their own words.
func InviteText(name, link string) string {
	if !plainName(name) {
		name = "Someone"
	}
	return "Talyvor: " + name + " invited you to chat. Join here: " + link
}

func plainName(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 30 || len(strings.Fields(name)) > 3 || strings.Join(strings.Fields(name), " ") != name {
		return false
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.Is(unicode.Mn, r) && r != ' ' && r != '\'' && r != '’' && r != '-' {
			return false
		}
	}
	return true
}

// TwilioUnsubscribed is Twilio's code for a number that answered STOP: it is never texted again.
const TwilioUnsubscribed = 21610

// SandboxTextSender sends nothing: the caller hands the code back for the screen to show under the Sandbox label.
type SandboxTextSender struct{}

// Name is "sandbox".
func (SandboxTextSender) Name() string { return "sandbox" }

// Sandbox is true.
func (SandboxTextSender) Sandbox() bool { return true }

// SendCode sends nothing.
func (SandboxTextSender) SendCode(context.Context, string, string) error { return nil }

// SendInvite sends nothing.
func (SandboxTextSender) SendInvite(context.Context, string, string, string) error { return nil }

// TextMessages is the text sender: the configured one, else the Sandbox sender. A code moves no money, so no
// clearance is asked.
func (r *Registry) TextMessages() TextSender {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if adapter, ok := r.adapters[ServiceTextMessages]; ok {
		return adapter.(TextSender)
	}
	return SandboxTextSender{}
}

// DramaNumber is whether phone is in the range Ofcom keeps for drama, +447700900000 to +447700900999: no one holds
// those numbers, so the nightly testers sign up with them and read the code from the screen (B61.31).
func DramaNumber(phone string) bool {
	rest, ok := strings.CutPrefix(phone, "+447700900")
	if !ok || len(rest) != 3 {
		return false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// TextSenderFor is the sender for phone: the Sandbox sender for a drama number, whatever sender is set, so it never
// counts live; sender otherwise.
func TextSenderFor(sender TextSender, phone string) TextSender {
	if DramaNumber(phone) {
		return SandboxTextSender{}
	}
	return sender
}

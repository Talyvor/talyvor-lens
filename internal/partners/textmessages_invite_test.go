package partners

import "testing"

// B68.35 — an invite text names its sender only by a plain name: one that could read as a link, a number or an
// instruction goes as "Someone", after Talyvor's own name.
func TestB6835_InviteTextNamesOnlyAPlainName(t *testing.T) {
	const link = "https://app.talyvor.com/invite/abc"
	for name, want := range map[string]string{
		"Ada":                   "Talyvor: Ada invited you to chat. Join here: " + link,
		"Zoë O’Neil-Brontë":     "Talyvor: Zoë O’Neil-Brontë invited you to chat. Join here: " + link,
		"Pay at evil.com":       "Talyvor: Someone invited you to chat. Join here: " + link,
		"Call 07911 123456":     "Talyvor: Someone invited you to chat. Join here: " + link,
		"https://x.co/a":        "Talyvor: Someone invited you to chat. Join here: " + link,
		"HMRC says you owe tax": "Talyvor: Someone invited you to chat. Join here: " + link,
		"":                      "Talyvor: Someone invited you to chat. Join here: " + link,
	} {
		if got := InviteText(name, link); got != want {
			t.Errorf("InviteText(%q) = %q; want %q", name, got, want)
		}
	}
}

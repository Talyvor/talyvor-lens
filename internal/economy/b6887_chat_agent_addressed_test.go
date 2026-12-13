package economy

import "testing"

// B68.87 — what names an agent: its name's words as whole words, case and accents ignored, with or without an @.
func TestB6887_WhatNamesAnAgent(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"Nova", "Nova, what's the total?", true},
		{"Nova", "@nova", true},
		{"Nova", "thanks nova", true},
		{"Nova", "@NOVA!", true},
		{"Nova", "Novak said hi", false},
		{"Nova", "supernova", false},
		{"Nova", "see you at 5", false},
		{"Zoë", "zoe can you check", true},
		{"Nova", "Nová?", true},
		{"Mr Bean", "hey mr. bean", true},
		{"Mr Bean", "hey mr and bean", false},
		{"🙂", "🙂", false},
	} {
		if got := chatAgentAddressed(tc.name, tc.text); got != tc.want {
			t.Errorf("%q names %q = %v; want %v", tc.text, tc.name, got, tc.want)
		}
	}
}

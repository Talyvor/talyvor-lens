package economy

import "testing"

// B41.110 — a country or currency rule asks a person or refuses, so making one less strict, or removing it, loosens
// the rules (and needs the owner's signature); making one stricter, or adding one, does not.
func TestB41110_MakingACountryOrCurrencyRuleLessStrictLoosens(t *testing.T) {
	looser := func(was, now AgentRules) bool {
		for _, c := range rulesChanges(was, now) {
			if c.looser {
				return true
			}
		}
		return false
	}
	c := func(m map[string]string) AgentRules {
		return AgentRules{PayeeCountries: m, PayeeCurrencies: map[string]string{}}
	}
	outside := map[string]string{"GB": "allow", "EU": "allow", "*": "ask"}
	for _, tc := range []struct {
		name     string
		was, now AgentRules
		want     bool
	}{
		{"set where there were none", c(map[string]string{}), c(outside), false},
		{"ask made block", c(outside), c(map[string]string{"GB": "allow", "EU": "allow", "*": "block"}), false},
		{"the EU left to the others' rule", c(outside), c(map[string]string{"GB": "allow", "*": "ask"}), false},
		{"another country let through", c(outside), c(map[string]string{"GB": "allow", "EU": "allow", "US": "allow", "*": "ask"}), true},
		{"the others' rule removed", c(outside), c(map[string]string{"GB": "allow", "EU": "allow"}), true},
		{"cleared", c(outside), c(map[string]string{}), true},
		{"one EU member blocked, then the EU allowed", c(map[string]string{"FR": "block"}), c(map[string]string{"EU": "allow"}), true},
		{"a blocked currency removed", AgentRules{PayeeCurrencies: map[string]string{"USD": "block"}}, AgentRules{PayeeCurrencies: map[string]string{}}, true},
		{"a currency asked about blocked", AgentRules{PayeeCurrencies: map[string]string{"USD": "ask"}}, AgentRules{PayeeCurrencies: map[string]string{"USD": "block"}}, false},
	} {
		if got := looser(tc.was, tc.now); got != tc.want {
			t.Errorf("payee places %s: looser = %v, want %v (%v)", tc.name, got, tc.want, rulesChanges(tc.was, tc.now))
		}
	}
}

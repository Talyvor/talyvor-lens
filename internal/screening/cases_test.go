package screening

import (
	"testing"

	"github.com/talyvor/lens/internal/partners"
)

// B30.152 — a blocked case is released only when what blocked it is a listed name: never a listed crypto address or
// a test word.
func TestReleasable_OnlyAnExactMatchOnAListedName(t *testing.T) {
	for _, c := range []struct {
		match partners.ScreeningMatch
		want  bool
	}{
		{partners.ScreeningMatch{Name: "Andrei Guzun", List: ListOFAC, Entry: "1", ScoreBPS: 10_000, Listed: "GUZUN, Andrei"}, true},
		{partners.ScreeningMatch{Name: "0x8589427373D6D84E98730D7795D8f6f8731FDA16", List: ListOFAC, Entry: "2", ScoreBPS: 10_000,
			Listed: "LAZARUS GROUP: ETH address 0x8589427373D6D84E98730D7795D8f6f8731FDA16"}, false},
		{partners.ScreeningMatch{Name: "0x8589427373D6D84E98730D7795D8f6f8731FDA16", List: "sanctioned", ScoreBPS: 10_000}, false},
		{partners.ScreeningMatch{Name: "Acme TESTSANCTION", List: "TEST", Entry: "TESTSANCTION", ScoreBPS: 10_000}, false},
	} {
		close := partners.ScreeningMatch{Name: c.match.Name, List: ListUK, Entry: "3", ScoreBPS: 9_200, Listed: "Someone Else"}
		if got := releasable(Case{Status: CaseBlocked, Matches: []partners.ScreeningMatch{c.match, close}}); got != c.want {
			t.Errorf("%+v: releasable %v, want %v", c.match, got, c.want)
		}
	}
}

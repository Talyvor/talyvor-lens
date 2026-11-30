package screening

// B30.153 — a close match is ranked or cleared by date of birth and country.
//
// THE RULE, for Mihai and the launch partner's compliance team to sign off. Both lists print who a designated person
// is: the UK Sanctions List each row's D.O.B, Nationality(/ies) and Country of birth (and an address's country), OFAC
// each SDN entry's remarks ("DOB 12 Mar 1958; POB Moscow, Russia; nationality Russia; citizen Russia"). Every date of
// birth and every country the list gives any row of a designation are that designation's (Entry.Born, .Countries).
// Where the person screened comes with a date of birth or a country (partners.NameScreen), each close match is compared
// with its listed entry on each:
//
//   - a date of birth agrees when one the list gives could be it — the same year, and the same month and day where the
//     list prints them ("dd/mm/1961" is any day of 1961), or a year in a range the list gives ("1960 to 1962"); it
//     differs when every date the list gives rules it out. A date the list gives only roughly ("circa 1958"), or in a
//     form not read here, rules nothing out: the date of birth is then not compared.
//   - a country agrees when it is one the list gives; it differs when the list gives countries, every one is read as
//     a country (countryCode), and it is none of them. A country the list gives that is not read as one rules nothing
//     out: the country is then not compared.
//
// A close match is CLEARED — dropped, so it opens no case — only when the date of birth AND the country both differ.
// One that differs, with the other agreeing or not compared, is still held for the operator. An exact match (score
// 10,000, a listed name or any alias) is NEVER cleared on them: it is a hit or held as before, and the operator who
// releases a false one reads the comparison on the case. The matches are ranked exact first, then by how many of the
// two agree less how many differ, then by score, so the operator reads the likeliest entry first; each match says
// what agreed and what differed (ScreeningMatch.DateOfBirth, .Country).
//
// Why both: a person's country is not one fact — a nationality, a second one, where they were born, where they live —
// and the lists rarely print all of them; a date of birth is often only a year. Either alone differing is too thin to
// clear a name close to a designated person's, both differing is what tells two people apart.

import (
	"regexp"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// The comparisons a match reports (partners.ScreeningMatch.DateOfBirth and .Country).
const (
	Agrees  = "agrees"
	Differs = "differs"
)

// born is one date of birth: a year, or years from..to, and its month and day where known (0 when not).
type born struct{ from, to, month, day int }

var (
	isoDate  = regexp.MustCompile(`^(\d{4})(?:-(\d{2})(?:-(\d{2}))?)?$`)
	ukDate   = regexp.MustCompile(`^(?i)(dd|\d{1,2})/(mm|\d{1,2})/(\d{4})$`)
	ofacDate = regexp.MustCompile(`^(?:(\d{1,2}) )?(?:([A-Za-z]{3}) )?(\d{4})$`)
	ofacSpan = regexp.MustCompile(`^(\d{4}) to (\d{4})$`)
	months   = map[string]int{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6, "JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10,
		"NOV": 11, "DEC": 12}
)

// BirthDate is a date of birth as Born keeps it — 1961, 1961-03 or 1961-03-12, or 1960..1962 for a range — read from
// the forms the lists print it in (the UK list's "12/03/1961" and "dd/mm/1961", OFAC's "12 Mar 1961", "Mar 1961",
// "1961" and "1960 to 1962") and from an ISO date. One it does not read ("circa 1958") is kept as the list prints it,
// and rules nothing out.
func BirthDate(s string) string {
	s = strings.TrimSpace(s)
	if b, ok := readBorn(s); ok {
		return b.String()
	}
	return s
}

func readBorn(s string) (born, bool) {
	s = strings.TrimSpace(s)
	num := func(v string) int {
		n, _ := strconv.Atoi(v)
		return n
	}
	var b born
	if m := isoDate.FindStringSubmatch(s); m != nil {
		b = born{from: num(m[1]), to: num(m[1]), month: num(m[2]), day: num(m[3])}
	} else if m := ofacSpan.FindStringSubmatch(s); m != nil {
		b = born{from: num(m[1]), to: num(m[2])}
	} else if r := strings.Split(s, ".."); len(r) == 2 && len(r[0]) == 4 && len(r[1]) == 4 {
		b = born{from: num(r[0]), to: num(r[1])}
	} else if m := ukDate.FindStringSubmatch(s); m != nil {
		b = born{from: num(m[3]), to: num(m[3]), month: num(m[2]), day: num(m[1])}
	} else if m := ofacDate.FindStringSubmatch(s); m != nil {
		mo, ok := months[strings.ToUpper(m[2])]
		if m[2] != "" && !ok || m[1] != "" && m[2] == "" {
			return born{}, false
		}
		b = born{from: num(m[3]), to: num(m[3]), month: mo, day: num(m[1])}
	} else {
		return born{}, false
	}
	if b.from < 1800 || b.to < b.from || b.month > 12 || b.day > 31 || b.day > 0 && b.month == 0 {
		return born{}, false
	}
	return b, true
}

func (b born) String() string {
	switch {
	case b.from != b.to:
		return strconv.Itoa(b.from) + ".." + strconv.Itoa(b.to)
	case b.day > 0:
		return strconv.Itoa(b.from) + "-" + two(b.month) + "-" + two(b.day)
	case b.month > 0:
		return strconv.Itoa(b.from) + "-" + two(b.month)
	}
	return strconv.Itoa(b.from)
}

func two(n int) string { return strconv.Itoa(n/10) + strconv.Itoa(n%10) }

// could says whether someone born on s could be b: s's year in b's, and its month and day where both give them.
func (b born) could(s born) bool {
	return s.from <= b.to && s.to >= b.from && (b.from != b.to || s.from != s.to ||
		(b.month == 0 || s.month == 0 || b.month == s.month) && (b.day == 0 || s.day == 0 || b.day == s.day))
}

// listedPerson is who a listed entry says it is, read for comparing: its dates of birth and its countries' codes. A
// date or a country it gives that is not read leaves that side not compared, so it never differs.
type listedPerson struct {
	born          []born
	bornUnread    bool
	countries     map[string]bool
	countryUnread bool
}

func newListedPerson(e Entry) listedPerson {
	var p listedPerson
	for _, d := range splitListed(e.Born) {
		if b, ok := readBorn(d); ok {
			p.born = append(p.born, b)
		} else {
			p.bornUnread = true
		}
	}
	for _, c := range splitListed(e.Countries) {
		if code := countryCode(c); code != "" {
			if p.countries == nil {
				p.countries = map[string]bool{}
			}
			p.countries[code] = true
		} else {
			p.countryUnread = true
		}
	}
	return p
}

// compare is how the date of birth and the country screened compare with p: Agrees, Differs, or "" when either side
// does not say.
func (p listedPerson) compare(dateOfBirth, country string) (dob, ctry string) {
	if s, ok := readBorn(dateOfBirth); ok && (len(p.born) > 0 || p.bornUnread) {
		dob = Differs
		for _, b := range p.born {
			if b.could(s) {
				dob = Agrees
			}
		}
		if dob == Differs && p.bornUnread {
			dob = ""
		}
	}
	if code := countryCode(country); code != "" && (len(p.countries) > 0 || p.countryUnread) {
		switch {
		case p.countries[code]:
			ctry = Agrees
		case !p.countryUnread:
			ctry = Differs
		}
	}
	return dob, ctry
}

// evidence is how many of a match's comparisons agree, less how many differ.
func evidence(dob, country string) int {
	n := 0
	for _, v := range []string{dob, country} {
		switch v {
		case Agrees:
			n++
		case Differs:
			n--
		}
	}
	return n
}

// joinListed is values as Born and Countries keep them: each once, in the order given, "; " between them.
func joinListed(values []string) string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !seen[strings.ToUpper(v)] {
			seen[strings.ToUpper(v)] = true
			out = append(out, v)
		}
	}
	return strings.Join(out, "; ")
}

// numbered is the "(1) … (2) …" the UK and OFSI lists number several values of one field with.
var numbered = regexp.MustCompile(`\(\d+\)`)

// splitListed is a field's values: the UK list numbers them or puts "|" between them, Born and Countries "; ".
func splitListed(field string) []string {
	var out []string
	for _, v := range strings.FieldsFunc(numbered.ReplaceAllString(field, ";"), func(r rune) bool { return r == ';' || r == '|' || r == '\n' }) {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// countryAliases are the names the lists give countries that are not their English names.
var countryAliases = map[string]string{
	"RUSSIAN FEDERATION": "RU", "KOREA NORTH": "KP", "DEMOCRATIC PEOPLE'S REPUBLIC OF KOREA": "KP", "DPRK": "KP",
	"KOREA SOUTH": "KR", "REPUBLIC OF KOREA": "KR", "IRAN ISLAMIC REPUBLIC OF": "IR", "SYRIAN ARAB REPUBLIC": "SY",
	"BURMA": "MM", "DEMOCRATIC REPUBLIC OF THE CONGO": "CD", "CONGO DEMOCRATIC REPUBLIC OF THE": "CD",
	"REPUBLIC OF THE CONGO": "CG", "CONGO REPUBLIC OF THE": "CG", "UNITED STATES OF AMERICA": "US", "USA": "US",
	"UNITED KINGDOM OF GREAT BRITAIN AND NORTHERN IRELAND": "GB", "UK": "GB", "VIETNAM": "VN", "VIET NAM": "VN",
	"LAO PEOPLE'S DEMOCRATIC REPUBLIC": "LA", "LAOS": "LA", "TURKEY": "TR", "CZECH REPUBLIC": "CZ",
	"BOLIVIA PLURINATIONAL STATE OF": "BO", "VENEZUELA BOLIVARIAN REPUBLIC OF": "VE", "MOLDOVA REPUBLIC OF": "MD",
	"TANZANIA UNITED REPUBLIC OF": "TZ", "PALESTINIAN TERRITORIES": "PS", "WEST BANK": "PS", "GAZA": "PS",
}

// countries is every ISO 3166-1 country's code by its English name, normalised.
var countries = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	names := display.English.Regions()
	for a := 'A'; a <= 'Z'; a++ {
		for b := 'A'; b <= 'Z'; b++ {
			code := string([]rune{a, b})
			r, err := language.ParseRegion(code)
			if err != nil || !r.IsCountry() || r.String() != code {
				continue
			}
			name := names.Name(r)
			out[Normalise(name)] = code
			out[Normalise(strings.ReplaceAll(name, "&", "and"))] = code
			if i := strings.Index(name, " ("); i > 0 { // "Myanmar (Burma)": either
				out[Normalise(name[:i])] = code
				out[Normalise(strings.Trim(name[i:], " ()"))] = code
			}
		}
	}
	for name, code := range countryAliases {
		out[Normalise(name)] = code
	}
	return out
})

// countryCode is the ISO 3166-1 alpha-2 code of a country given by its code or its name, or "" when it is not read as
// one.
func countryCode(c string) string {
	c = strings.TrimSpace(c)
	if len(c) == 2 {
		if r, err := language.ParseRegion(strings.ToUpper(c)); err == nil && r.IsCountry() && r.String() == strings.ToUpper(c) {
			return r.String()
		}
	}
	if c == "" {
		return ""
	}
	return countries()[Normalise(c)]
}

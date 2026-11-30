package screening

import (
	"encoding/csv"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// B30.6 — the lists read as their publishers print them: testdata holds rows copied from the UK Sanctions List,
// OFSI's consolidated list and OFAC's SDN and ALT files of October 2026, their long free-text columns blanked.

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func find(entries []Entry, id, name string) (Entry, bool) {
	for _, e := range entries {
		if e.EntryID == id && e.Name == name {
			return e, true
		}
	}
	return Entry{}, false
}

func TestParse_EachListAsItIsPublished(t *testing.T) {
	uk, published, err := ParseUK(fixture(t, "uk.csv"))
	if err != nil || published != "08-Oct-2026" || len(uk) != 14 {
		t.Fatalf("UK list: %d entries published %q, %v", len(uk), published, err)
	}
	for _, want := range []Entry{
		{List: ListUK, EntryID: "AFG0009", Name: "Muhammad Taher Anwari", Kind: "individual", Born: "1961", Countries: "Afghanistan"},
		{List: ListUK, EntryID: "AFG0009", Name: "Mohammad Tahre Anwari", Alias: true, Kind: "individual", Born: "1961", Countries: "Afghanistan"},
		{List: ListUK, EntryID: "AFG0009", Name: "Mudir", Alias: true, Weak: true, Kind: "individual", Born: "1961", Countries: "Afghanistan"},
		{List: ListUK, EntryID: "AFG0001", Name: "HAJI KHAIRULLAH HAJI SATTAR MONEY EXCHANGE", Kind: "entity", Countries: "United Arab Emirates; Afghanistan; Iran"},
	} {
		if got, ok := find(uk, want.EntryID, want.Name); !ok || got != want {
			t.Fatalf("UK list: %+v, want %+v", got, want)
		}
	}

	ofsi, published, err := ParseUK(fixture(t, "ofsi.csv"))
	if err != nil || published != "03/06/2026" {
		t.Fatalf("OFSI's consolidated list: published %q, %v", published, err)
	}
	if got, ok := find(ofsi, "15672", "Mian MITHOO"); !ok || got.Alias || got.Kind != "individual" {
		t.Fatalf("OFSI's consolidated list: %+v in %+v", got, ofsi)
	}

	ofac, err := ParseOFAC(fixture(t, "ofac_sdn.csv"), fixture(t, "ofac_alt.csv"), fixture(t, "ofac_comments.csv"))
	if err != nil || len(ofac) != 7 {
		t.Fatalf("OFAC: %d entries, %v", len(ofac), err)
	}
	if got, ok := find(ofac, "306", "BANCO NACIONAL DE CUBA"); !ok || got.Alias || got.Kind != "entity" {
		t.Fatalf("OFAC primary name: %+v", got)
	}
	if got, ok := find(ofac, "306", "NATIONAL BANK OF CUBA"); !ok || !got.Alias {
		t.Fatalf("OFAC alias: %+v", got)
	}
	// B30.153: an individual's dates of birth and countries, from its remarks and the rest of them in SDN_COMMENTS.
	person, err := ParseOFAC([]byte(`9647,"PETROV, Ivan",individual,"UKRAINE-EO13660",-0- ,-0- ,-0- ,-0- ,-0- ,-0- ,-0- ,"DOB 12 Mar 1958; alt. DOB 1960 to 1962; POB Moscow, Russia; nationality Russia; alt. DOB circa 1955; citizen Ky"`+"\n"),
		[]byte(`9647,101,"aka","PETROFF, Ivan",-0- `+"\n"), []byte(`9647,"rgyzstan; Gender Male."`+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"PETROV, Ivan", "PETROFF, Ivan"} {
		if got, ok := find(person, "9647", name); !ok || got.Born != "1958-03-12; 1960..1962; circa 1955" || got.Countries != "Russia; Kyrgyzstan" {
			t.Fatalf("OFAC individual %s: %+v", name, got)
		}
	}

	for name, b := range map[string][]byte{"an error page": []byte("<html><body>Service Unavailable</body></html>"), "nothing": nil} {
		if _, _, err := ParseUK(b); !errors.Is(err, ErrNotTheList) {
			t.Fatalf("UK list from %s: %v", name, err)
		}
		if _, err := ParseOFAC(b, b, b); !errors.Is(err, ErrNotTheList) {
			t.Fatalf("OFAC from %s: %v", name, err)
		}
	}
}

// B48.55 — ofac_sdn.csv's SOUTHFRONT row and ofac_comments.csv are copied whole from OFAC's SDN.CSV and
// SDN_COMMENTS.CSV of 29 November 2026: its remarks stop at 1,000 characters on "alt. Digital", and the tenth address
// is in the comments file.
func TestParseOFACAddresses_ReadsTheSDNRemarksJoinedToTheirRest(t *testing.T) {
	addrs, err := ParseOFACAddresses(fixture(t, "ofac_sdn.csv"), fixture(t, "ofac_comments.csv"))
	if err != nil || len(addrs) != 10 {
		t.Fatalf("OFAC's addresses: %d, %v; want SOUTHFRONT's 10", len(addrs), err)
	}
	for _, want := range []Address{
		{List: ListOFAC, EntryID: "31212", Asset: "XBT", Address: "3Gbs4rjcVUtQd8p3CiFUCxPLZwRqurezRZ", Name: "SOUTHFRONT"},
		{List: ListOFAC, EntryID: "31212", Asset: "ETH", Address: "0x9f4cda013e354b8fc285bf4b9a60460cee7f7ea9", Name: "SOUTHFRONT"},
		{List: ListOFAC, EntryID: "31212", Asset: "BCH", Address: "qq3vlashthktqpeppuv7trmw070e3mydgq63zq348v", Name: "SOUTHFRONT"},
	} {
		found := false
		for _, a := range addrs {
			found = found || a == want
		}
		if !found {
			t.Fatalf("OFAC's addresses lack %+v: %+v", want, addrs)
		}
	}
	if got, err := ParseOFACAddresses(fixture(t, "ofac_sdn.csv"), nil); err != nil || len(got) != 9 {
		t.Fatalf("without the comments file: %d, %v; want the 9 SDN.CSV holds whole", len(got), err)
	}
	if _, err := ParseOFACAddresses([]byte("36,\"AEROCARIBBEAN AIRLINES\",-0- ,\"CUBA\",-0- ,-0- ,-0- ,-0- ,-0- ,-0- ,-0- ,-0- \r\n"), nil); !errors.Is(err, ErrNotTheList) {
		t.Fatalf("an SDN file with no address: %v, want refused", err)
	}
}

func TestAddressKey_EVMWhateverItsCaseOthersExactly(t *testing.T) {
	if AddressKey("0x8589427373D6D84E98730D7795D8f6f8731FDA16") != AddressKey(" 0x8589427373d6d84e98730d7795d8f6f8731fda16") {
		t.Fatal("an EVM address in another case is another address")
	}
	if AddressKey("3Gbs4rjcVUtQd8p3CiFUCxPLZwRqurezRZ") == AddressKey("3gbs4rjcvutqd8p3cifucxplzwrqurezrz") {
		t.Fatal("a Bitcoin address in another case is the same address")
	}
}

// B48.56: a bech32 or bech32m address (BIP 173, BIP 350) is the same address in all lower or all upper case; a string
// in mixed case, or one whose checksum fails, is not bech32 and is compared exactly.
func TestAddressKey_Bech32InEitherCaseMixedCaseExactly(t *testing.T) {
	for _, a := range []string{
		"bc1qq7p0es3dv5hcynjjf40f2xjjr6qp5py47d2f6n847vduuq9gvnyq7y9ecd", // Sinbad's, in mixers.csv
		"tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",                     // BIP 173's testnet vector
		"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0", // BIP 350's bech32m vector
		"ltc1qg42tkwuuxefutzxezdkdel39gfstuap288mfea",                    // a Litecoin segwit address
	} {
		if AddressKey(a) != AddressKey(" "+strings.ToUpper(a)) {
			t.Fatalf("%s in upper case is another address", a)
		}
	}
	mixed := "bc1qq7p0es3dv5hcynjjf40f2xjjr6qp5py47d2f6n847vduuq9gvnyq7y9eCD"
	if AddressKey(mixed) != mixed || AddressKey(mixed) == AddressKey(strings.ToLower(mixed)) {
		t.Fatalf("a mixed-case bc1 string is keyed %q; want it exactly as written", AddressKey(mixed))
	}
	bad := "BC1QQ7P0ES3DV5HCYNJJF40F2XJJR6QP5PY47D2F6N847VDUUQ9GVNYQ7Y9ECQ" // the last character changed: no checksum
	if AddressKey(bad) != bad {
		t.Fatalf("a bc1 string whose checksum fails is keyed %q; want it exactly as written", AddressKey(bad))
	}
}

// Every row of mixers.csv says what it is and where that is published.
func TestMixers_EveryRowIsCited(t *testing.T) {
	ms, err := Mixers()
	if err != nil || len(ms) < 90 {
		t.Fatalf("mixers.csv: %d rows, %v", len(ms), err)
	}
	evm, seen := regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`), map[string]bool{}
	rows := strings.Split(strings.TrimSpace(string(mixersCSV)), "\n")[1:]
	for i, m := range ms {
		f := strings.Split(rows[i], ",")
		u, uerr := url.Parse(f[3])
		_, derr := time.Parse(time.DateOnly, f[4])
		if m.Name == "" || m.List != ListMixers || uerr != nil || u.Scheme != "https" || derr != nil || seen[AddressKey(m.Address)] ||
			m.Asset == "ethereum" && !evm.MatchString(m.Address) || m.Asset != "ethereum" && m.Asset != "bitcoin" {
			t.Fatalf("mixers.csv row %d: %q", i+2, rows[i])
		}
		seen[AddressKey(m.Address)] = true
	}
	if !seen[AddressKey("0x8589427373D6D84E98730D7795D8f6f8731FDA16")] {
		t.Fatal("mixers.csv lacks Tornado Cash's contract")
	}
}

func TestNormaliseAndSimilarity(t *testing.T) {
	for in, want := range map[string]string{
		"ÁNWARI, Muhammad  Tahér": "ANWARI MUHAMMAD TAHER",
		"Muhammad Taher Anwari":   "ANWARI MUHAMMAD TAHER",
		"O'Brien-Strauß & Co.":    "CO OBRIEN STRAUSS",
		"—":                       "",
	} {
		if got := Normalise(in); got != want {
			t.Fatalf("Normalise(%q) = %q, want %q", in, got, want)
		}
	}
	// Jaro-Winkler's published examples, in basis points.
	for _, c := range []struct {
		a, b string
		bps  int
	}{{"MARTHA", "MARHTA", 9611}, {"DWAYNE", "DUANE", 8400}, {"DIXON", "DICKSONX", 8133}, {"SAME", "SAME", 10_000}} {
		if got := similarity(c.a, c.b); got != c.bps {
			t.Fatalf("similarity(%s, %s) = %d, want %d", c.a, c.b, got, c.bps)
		}
	}
}

// nameList is testdata/name_matches.csv (B30.152): each name, the listed name it is screened against, whether that
// listed name is a low-quality alias, and whether the name is held or clears. A name that clears, its listed name left
// empty, clears against every listed name in the file.
type nameRow struct {
	name, listed string
	weak         bool
	want, why    string
}

func nameList(t *testing.T) (rows []nameRow, listed []nameRow) {
	t.Helper()
	all, err := csv.NewReader(strings.NewReader(string(fixture(t, "name_matches.csv")))).ReadAll()
	if err != nil || len(all) < 2 || strings.Join(all[0], ",") != "name,listed,weak,want,why" {
		t.Fatalf("name_matches.csv: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range all[1:] {
		row := nameRow{r[0], r[1], r[2] == "weak", r[3], r[4]}
		rows = append(rows, row)
		if r[1] != "" && !seen[r[1]] {
			seen[r[1]] = true
			listed = append(listed, row)
		}
	}
	return rows, listed
}

// B30.152 — DONE: at DefaultFuzzyThreshold every respelling on the name list, and every listed name written with one of
// its names left out, is held against its listed name, and every ordinary name clears against every listed name; the
// whole-name score held Andrei Gogu.
func TestCloseness_TheNameListHoldsAndClears(t *testing.T) {
	bps := NewStore(nil, nil, DefaultFuzzyThreshold, 0).ThresholdBPS()
	rows, listed := nameList(t)
	held, cleared := 0, 0
	for _, r := range rows {
		switch r.want {
		case "held":
			if got := closenessOf(r.name, r.listed, r.weak, bps); got < bps || got > 9_999 {
				t.Errorf("%s against %s scores %d, want held (%s)", r.name, r.listed, got, r.why)
			}
			held++
		case "clear":
			for _, l := range listed {
				if got := closenessOf(r.name, l.listed, l.weak, bps); got != 0 {
					t.Errorf("%s against %s scores %d, want clear (%s)", r.name, l.listed, got, r.why)
				}
			}
			cleared++
		default:
			t.Fatalf("%s: want %q", r.name, r.want)
		}
	}
	if held < 18 || cleared < 23 {
		t.Fatalf("the list holds %d names and clears %d", held, cleared)
	}
}

func closenessOf(name, listed string, weak bool, bps int) int {
	return Closeness(Normalise(name), Normalise(listed), weak, bps)
}

// B30.153: a date of birth or a country screened agrees with a listed entry's when it could be one the list gives,
// differs when it could be none, and is not compared when either side does not say or the list gives one not read.
func TestListedPerson_ComparesDateOfBirthAndCountry(t *testing.T) {
	p := newListedPerson(Entry{Born: "1961; 1958-03-12; 1964..1966", Countries: "Afghanistan; Russian Federation"})
	for _, c := range []struct{ born, country, dob, ctry string }{
		{"1961-07-30", "AF", Agrees, Agrees},
		{"1958-03-12", "Russia", Agrees, Agrees},
		{"1965-01-01", "RU", Agrees, Agrees},
		{"1958-03-13", "GB", Differs, Differs},
		{"1975", "United Kingdom", Differs, Differs},
		{"", "", "", ""},
		{"not a date", "Atlantis", "", ""},
	} {
		if dob, ctry := p.compare(c.born, c.country); dob != c.dob || ctry != c.ctry {
			t.Errorf("%q, %q: date of birth %q, country %q; want %q, %q", c.born, c.country, dob, ctry, c.dob, c.ctry)
		}
	}
	rough := newListedPerson(Entry{Born: "1961; circa 1955", Countries: "Afghanistan; Korea, North"})
	if dob, ctry := rough.compare("1975-01-01", "GB"); dob != "" || ctry != Differs {
		t.Errorf("against a rough date and North Korea: %q, %q; want the date not compared and the country differing", dob, ctry)
	}
	if dob, ctry := newListedPerson(Entry{Countries: "Afghanistan; Narnia"}).compare("1975", "GB"); dob != "" || ctry != "" {
		t.Errorf("against no date and a country not read: %q, %q; want neither compared", dob, ctry)
	}
}

// B30.155: the card merchants the nightly held, against the entries of the published lists they matched (OFAC SDN and
// the UK list, 30 Nov 2026), score as before — a person or an account holder so named is held as before — and are
// marked short respellings, which a merchant on a card batch is not held on. A one-word listed name written exactly,
// and a respelling of six letters or more, are not short respellings.
func TestCloseness_ShortOneWordMerchantNamesAreShortRespellings(t *testing.T) {
	bps := NewStore(nil, nil, DefaultFuzzyThreshold, 0).ThresholdBPS()
	for _, c := range []struct {
		name, listed string
		score        int
	}{
		{"Tesco", "TEACO", 8933},    // OFAC 16005, an entity
		{"Shell", "SHELLEST", 9250}, // OFAC 37479, a vessel
		{"Shell", "MISHELL", 9048},  // OFAC 54904, a vessel
		{"Asda", "ASAD", 9333},      // UK AQD0316, a low-quality alias
		{"Steam", "STREAM", 9556},   // OFAC 15087, a vessel
		{"Stripe", "STRIX", 8933},   // UK CYB0029, an individual
	} {
		if got := closenessOf(c.name, c.listed, false, bps); got != c.score {
			t.Errorf("%s against %s scores %d, want %d as before", c.name, c.listed, got, c.score)
		}
		if !ShortRespelling(Normalise(c.name), Normalise(c.listed), false, bps) {
			t.Errorf("%s against %s is not a short respelling", c.name, c.listed)
		}
	}
	if got := Normalise("bet365"); got != "BET365" { // its letters and digits are one word, and matched no listed name
		t.Errorf("bet365 normalises to %q", got)
	}
	for _, c := range [][2]string{{"Rosnefft", "ROSNEFT"}, {"Andrei Gusun", "GUZUN ANDREI"}, {"Tesco Express", "TEACO"}} {
		if ShortRespelling(Normalise(c[0]), Normalise(c[1]), false, bps) {
			t.Errorf("%s against %s is a short respelling", c[0], c[1])
		}
	}
}

// B30.155: every name the name list holds scores exactly as it did before B30.155.
func TestCloseness_TheNameListScoresAsBefore(t *testing.T) {
	bps := NewStore(nil, nil, DefaultFuzzyThreshold, 0).ThresholdBPS()
	before := map[string]int{
		"Andrey Guzun": 9333, "Andrei Gusun": 8933, "Andrei Guzunn": 9667, "Andrei Gurzhiy": 9714, "Andrey Gurzhy": 9333,
		"Andrei V Guzun": 9999, "AA ENERGY FZCO LLC": 9999, "AA ENERGY FZCO (DUBAI)": 9999, "AndreiGuzun": 9999,
		"AA ENERGYFZCO": 9999, "Muhammad Anwari": 9999, "Taher Anwari": 9999, "Ramzan Kadyrov": 9999, "Ramzan Kadirov": 9333,
		"Igor Sechin": 9999, "Gennady Timchenko": 9999, "Arkady Rotenberg": 9999, "Arkadi Rotenberg": 9333,
		"Rosneft Trading": 9999, "Rosnefft": 9750, "ALQAIDA LLC": 9999,
	}
	rows, _ := nameList(t)
	n := 0
	for _, r := range rows {
		if r.want != "held" {
			continue
		}
		n++
		if want, ok := before[r.name]; !ok {
			t.Errorf("%s: no score recorded before B30.155", r.name)
		} else if got := closenessOf(r.name, r.listed, r.weak, bps); got != want {
			t.Errorf("%s against %s scores %d, %d before B30.155", r.name, r.listed, got, want)
		}
	}
	if n != len(before) {
		t.Fatalf("the list holds %d names, %d before B30.155", n, len(before))
	}
}

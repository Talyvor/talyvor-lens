// Package screening keeps the UK and US sanctions lists and screens every payee and every outside payment against
// them before any money moves (B30.6).
//
// A daily job downloads each list from its official public URL — the UK Sanctions List the FCDO publishes, the UK's
// one list of designations, and OFAC's SDN list with its aliases — and replaces that list's rows in screening_entries
// in one transaction (migration 0232). A download that fails, or a file that does not read as the list, leaves the
// copy already loaded in force and records why on screening_lists, which the operator reads at GET /v1/admin/screening.
// OFSI's consolidated list, which the UK list replaced (its file was last updated on 3 June 2026), reads too: the UK
// parser takes either file.
//
// B48.55: OFAC's SDN list also names the crypto addresses each designation holds ("Digital Currency Address - XBT
// 1abc…" in an entry's remarks). SDN.CSV cuts an entry's remarks at 1,000 characters and carries on where it left off
// in SDN_COMMENTS.CSV, so the two are read joined (ParseOFACAddresses): joined they give the same 1,065 addresses as
// OFAC's sdn_advanced.xml (counted on 29 November 2026), read alone SDN.CSV loses more than half. They are kept in
// screening_addresses with their asset and SDN entry, replaced with the names on each download, so their age is the
// OFAC list's. Mixers whose addresses are public but are not on the SDN list — Tornado Cash's contracts, which OFAC
// removed on 21 March 2025 — are kept in mixers.csv, each row with its source (Mixers). An address is compared as its
// network does (AddressKey): an EVM or bech32 address whatever its case, any other exactly.
//
// Names are compared normalised (Normalise). An exact match on a listed name or a good alias is a hit: the money does
// not move and a compliance case is opened. A close match — word by word, every word of the shorter of the two names
// close to one of the longer's, each at a Jaro-Winkler similarity at or above LENS_SCREENING_FUZZY_THRESHOLD, and at
// least two words matched (Closeness, B30.152) — or an exact match on a low-quality alias is held: a case is opened for an operator to release or refuse,
// and the money waits. partners.TestScreeningProvider screens against these lists; the Screener asks the provider and
// opens the cases. B30.153: a close match is ranked by the date of birth and country screened, where they are given,
// and cleared when both differ from the listed entry's; an exact one never is (person.go states the rule).
package screening

import (
	"bytes"
	_ "embed"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// The lists.
const (
	ListUK   = "UK"
	ListOFAC = "OFAC"
	// ListMixers is mixers.csv: mixers' addresses, kept in the repo (B48.55).
	ListMixers = "MIXERS"
)

// The official public URLs each list is downloaded from.
const (
	UKListURL  = "https://sanctionslist.fcdo.gov.uk/docs/UK-Sanctions-List.csv"
	OFACSDNURL = "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/SDN.CSV"
	OFACAltURL = "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/ALT.CSV"
	// OFACCommentsURL is SDN_COMMENTS.CSV: the rest of each SDN entry's remarks that SDN.CSV cuts off (B48.55).
	OFACCommentsURL = "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/SDN_COMMENTS.CSV"
)

// Entry is one name on a list: a designated person's, entity's or ship's name, or one of its aliases.
type Entry struct {
	List    string `json:"list"`
	EntryID string `json:"entry_id"` // the list's own id for what is designated
	Name    string `json:"name"`     // as the list prints it
	Alias   bool   `json:"alias"`
	Weak    bool   `json:"weak"` // a low-quality alias: a match on it is held for review, never a hit
	Kind    string `json:"kind"` // individual, entity, ship, vessel or aircraft, as the list says
	// B30.153: who the designation is, for every one of its names: each date of birth the list gives it (BirthDate's
	// forms) and each country — nationality, citizenship, country of birth, an address's country — as the list prints
	// it, "; " between them. A close match is ranked or cleared by them (person.go).
	Born      string `json:"born,omitempty"`
	Countries string `json:"countries,omitempty"`
}

// Address is one crypto address a list flags (B48.55).
type Address struct {
	List    string `json:"list"`
	EntryID string `json:"entry_id"` // the list's own id for whom it belongs to; for a mixer, the service
	Asset   string `json:"asset"`    // as the list names it: XBT, ETH, USDT… or, for a mixer, its network
	Address string `json:"address"`  // as the list prints it
	Name    string `json:"name"`     // whom it belongs to
}

// Source is one list: where it is downloaded from and how its files read. Addresses, when set, reads the crypto
// addresses the same files carry; a file with none is not the list.
type Source struct {
	List      string
	URLs      []string
	Parse     func(files [][]byte) (entries []Entry, published string, err error)
	Addresses func(files [][]byte) ([]Address, error)
}

// UKSource is the UK Sanctions List at url (UKListURL).
func UKSource(url string) Source {
	return Source{List: ListUK, URLs: []string{url}, Parse: func(f [][]byte) ([]Entry, string, error) { return ParseUK(f[0]) }}
}

// OFACSource is OFAC's SDN list at sdnURL, its aliases at altURL and the rest of its remarks at commentsURL
// (OFACSDNURL, OFACAltURL, OFACCommentsURL).
func OFACSource(sdnURL, altURL, commentsURL string) Source {
	return Source{List: ListOFAC, URLs: []string{sdnURL, altURL, commentsURL}, Parse: func(f [][]byte) ([]Entry, string, error) {
		e, err := ParseOFAC(f[0], f[1], f[2])
		return e, "", err
	}, Addresses: func(f [][]byte) ([]Address, error) { return ParseOFACAddresses(f[0], f[2]) }}
}

// Sources are the lists Lens screens against, at their official URLs.
func Sources() []Source {
	return []Source{UKSource(UKListURL), OFACSource(OFACSDNURL, OFACAltURL, OFACCommentsURL)}
}

// evmAddress is an address on Ethereum and the chains that share its addresses.
var evmAddress = regexp.MustCompile(`^0[xX][0-9a-fA-F]{40}$`)

// AddressKey is address as it is compared: an EVM address in lower case, as its case is only a checksum; a bech32 or
// bech32m address (Bitcoin's bc1…, Litecoin's ltc1… and the other segwit forms) in lower case, as BIP 173 makes it the
// same address in all lower or all upper case (B48.56); any other — base58 (Bitcoin's 1… and 3…, Tron's, Solana's),
// Monero's, and a string in mixed case, which is not bech32 — exactly as written.
func AddressKey(address string) string {
	a := strings.TrimSpace(address)
	if evmAddress.MatchString(a) || isBech32(a) {
		return strings.ToLower(a)
	}
	return a
}

// bech32Values is BIP 173's data alphabet, "qpzry9x8gf2tvdw0s3jn54khce6mua7l": each character's 5-bit value plus one,
// so 0 is a character outside it.
var bech32Values = func() (m [128]byte) {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	for v := byte(0); v < 32; v++ {
		m[charset[v]] = v + 1
	}
	return m
}()

// isBech32 reports whether s is a valid bech32 (BIP 173) or bech32m (BIP 350) string: at most 90 characters, all in
// one case, a human-readable part of printable ASCII, the last "1", then at least six data characters whose checksum
// over both parts holds.
func isBech32(s string) bool {
	if len(s) > 90 || (strings.ToLower(s) != s && strings.ToUpper(s) != s) {
		return false
	}
	s = strings.ToLower(s)
	sep := strings.LastIndexByte(s, '1')
	if sep < 1 || len(s)-sep-1 < 6 {
		return false
	}
	chk := uint32(1)
	step := func(v byte) {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i, g := range [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3} {
			if top>>i&1 == 1 {
				chk ^= g
			}
		}
	}
	for i := 0; i < sep; i++ {
		if s[i] < 33 || s[i] > 126 {
			return false
		}
		step(s[i] >> 5)
	}
	step(0)
	for i := 0; i < sep; i++ {
		step(s[i] & 31)
	}
	for i := sep + 1; i < len(s); i++ {
		if s[i] >= 128 || bech32Values[s[i]] == 0 {
			return false
		}
		step(bech32Values[s[i]] - 1)
	}
	return chk == 1 || chk == 0x2bc830a3
}

// digitalCurrencyAddress is how OFAC's remarks name one address: "Digital Currency Address - <asset> <address>".
var digitalCurrencyAddress = regexp.MustCompile(`Digital Currency Address - ([A-Za-z0-9.]+) ([A-Za-z0-9]+)`)

// ParseOFACAddresses reads the crypto addresses in OFAC's SDN.CSV remarks — its twelfth column — joined to the rest of
// each entry's remarks in SDN_COMMENTS.CSV (ent_num, remarks): SDN.CSV cuts remarks at 1,000 characters, often in the
// middle of an address's words. A file with no address is not the list.
func ParseOFACAddresses(sdn, comments []byte) ([]Address, error) {
	more, err := ofacComments(comments)
	if err != nil {
		return nil, err
	}
	type key struct{ entry, address string }
	seen := map[key]bool{}
	var out []Address
	r := csvReader(sdn)
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: SDN: %v", ErrNotTheList, err)
		}
		if len(row) < 12 {
			continue
		}
		id := strings.TrimSpace(row[0])
		for _, m := range digitalCurrencyAddress.FindAllStringSubmatch(row[11]+more[id], -1) {
			if k := (key{id, AddressKey(m[2])}); !seen[k] {
				seen[k] = true
				out = append(out, Address{List: ListOFAC, EntryID: id, Asset: m[1], Address: m[2], Name: strings.TrimSpace(row[1])})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: SDN holds no digital currency addresses", ErrNotTheList)
	}
	return out, nil
}

// ofacComments is SDN_COMMENTS.CSV: the rest of each SDN entry's remarks, by ent_num.
func ofacComments(comments []byte) (map[string]string, error) {
	more := map[string]string{}
	r := csvReader(comments)
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			return more, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: SDN comments: %v", ErrNotTheList, err)
		}
		if len(row) >= 2 {
			id := strings.TrimSpace(row[0])
			more[id] += row[1]
		}
	}
}

// ofacRemark is one "DOB …", "nationality …", "citizen …" or "POB …" in an SDN entry's remarks, each one "alt." or not.
var ofacRemark = regexp.MustCompile(`(?i)(?:^|;)\s*(?:alt\.\s+)?(DOB|nationality|citizen|POB)\s+([^;]+)`)

// ofacPerson is the dates of birth and countries an SDN entry's remarks give (Entry.Born and .Countries): a place of
// birth gives its country, the last of its words after a comma.
func ofacPerson(remarks string) Entry {
	var born, countries []string
	for _, m := range ofacRemark.FindAllStringSubmatch(remarks, -1) {
		v := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[2]), "."))
		switch strings.ToUpper(m[1]) {
		case "DOB":
			born = append(born, BirthDate(v))
		case "POB":
			if i := strings.LastIndex(v, ","); i >= 0 {
				v = v[i+1:]
			}
			countries = append(countries, v)
		default:
			countries = append(countries, v)
		}
	}
	return Entry{Born: joinListed(born), Countries: joinListed(countries)}
}

//go:embed mixers.csv
var mixersCSV []byte

// Mixers is mixers.csv: one row per address — its network, the service, the source that names it and the date it was
// checked there.
func Mixers() ([]Address, error) {
	rows, err := csv.NewReader(bytes.NewReader(mixersCSV)).ReadAll()
	if err != nil || len(rows) < 2 || strings.Join(rows[0], ",") != "network,address,service,source,checked" {
		return nil, fmt.Errorf("screening: mixers.csv: %w %v", ErrNotTheList, err)
	}
	out := make([]Address, 0, len(rows)-1)
	for _, row := range rows[1:] {
		out = append(out, Address{List: ListMixers, EntryID: row[2], Asset: row[0], Address: row[1], Name: row[2]})
	}
	return out, nil
}

// ErrNotTheList: a file that does not read as the list it was downloaded as.
var ErrNotTheList = errors.New("screening: the file is not the list")

func csvReader(b []byte) *csv.Reader {
	if !utf8.Valid(b) { // OFAC's files are Windows-1252
		if d, err := charmap.Windows1252.NewDecoder().Bytes(b); err == nil {
			b = d
		}
	}
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))))
	r.FieldsPerRecord, r.LazyQuotes = -1, true
	return r
}

// ParseUK reads the UK Sanctions List's CSV — or OFSI's consolidated list, the file it replaced: each row one name of
// one designation, its forenames in Name 1 to 5 and its surname or whole name in Name 6.
func ParseUK(b []byte) ([]Entry, string, error) {
	r := csvReader(b)
	var col map[string]int
	published := ""
	for col == nil {
		row, err := r.Read()
		if err != nil {
			return nil, "", fmt.Errorf("%w: no header naming Name 6", ErrNotTheList)
		}
		switch {
		case len(row) > 0 && strings.HasPrefix(row[0], "Report Date:"):
			published = strings.TrimSpace(strings.TrimPrefix(row[0], "Report Date:"))
		case len(row) > 1 && row[0] == "Last Updated" && published == "":
			published = strings.TrimSpace(row[1])
		}
		if slices.ContainsFunc(row, func(h string) bool { return strings.TrimSpace(h) == "Name 6" }) {
			col = map[string]int{}
			for i, h := range row {
				col[strings.TrimSpace(h)] = i
			}
		}
	}
	pick := func(names ...string) int {
		for _, n := range names {
			if i, ok := col[n]; ok {
				return i
			}
		}
		return -1
	}
	id, nameType, quality, kind := pick("Unique ID", "Group ID"), pick("Name type", "Alias Type"),
		pick("Alias strength", "Alias Quality"), pick("Designation Type", "Group Type")
	if id < 0 {
		return nil, "", fmt.Errorf("%w: no Unique ID or Group ID column", ErrNotTheList)
	}
	parts := []int{pick("Name 1"), pick("Name 2"), pick("Name 3"), pick("Name 4"), pick("Name 5"), pick("Name 6")}
	dob, places := pick("D.O.B", "DOB"), []int{pick("Nationality(/ies)", "Nationality"), pick("Country of birth", "Country of Birth"),
		pick("Address Country", "Country")}
	born, countries := map[string][]string{}, map[string][]string{}
	field := func(row []string, i int) string {
		if i < 0 || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}
	var out []Entry
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrNotTheList, err)
		}
		var words []string
		for _, i := range parts {
			if w := field(row, i); w != "" {
				words = append(words, w)
			}
		}
		if len(words) == 0 || field(row, id) == "" {
			continue
		}
		for _, d := range splitListed(field(row, dob)) {
			born[field(row, id)] = append(born[field(row, id)], BirthDate(d))
		}
		for _, i := range places {
			countries[field(row, id)] = append(countries[field(row, id)], splitListed(field(row, i))...)
		}
		t := strings.ToLower(field(row, nameType))
		out = append(out, Entry{List: ListUK, EntryID: field(row, id), Name: strings.Join(words, " "),
			Alias: strings.Contains(t, "alias") || t == "aka" || t == "fka", Weak: strings.Contains(strings.ToLower(field(row, quality)), "low"),
			Kind: strings.ToLower(field(row, kind))})
	}
	for i, e := range out {
		out[i].Born, out[i].Countries = joinListed(born[e.EntryID]), joinListed(countries[e.EntryID])
	}
	return dedupe(out), published, nil
}

// ParseOFAC reads OFAC's SDN.CSV, ALT.CSV and SDN_COMMENTS.CSV: SDN rows are ent_num, name, type ("-0-" for an entity)
// and more, remarks the twelfth; ALT rows are ent_num, alt_num, alt_type, alt_name and remarks; comments rows are
// ent_num and the rest of its remarks. An entry's dates of birth and countries are read from its remarks (ofacPerson).
func ParseOFAC(sdn, alt, comments []byte) ([]Entry, error) {
	null := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "-0-" {
			return ""
		}
		return s
	}
	read := func(b []byte, what string, each func(row []string)) error {
		r := csvReader(b)
		for {
			row, err := r.Read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("%w: %s: %v", ErrNotTheList, what, err)
			}
			if len(row) >= 4 {
				each(row)
			}
		}
	}
	more, err := ofacComments(comments)
	if err != nil {
		return nil, err
	}
	var out []Entry
	kinds, people := map[string]string{}, map[string]Entry{}
	if err := read(sdn, "SDN", func(row []string) {
		id, name, kind := null(row[0]), null(row[1]), null(row[2])
		if kind == "" {
			kind = "entity"
		}
		if id != "" && name != "" {
			kinds[id] = kind
			p := Entry{}
			if len(row) >= 12 {
				p = ofacPerson(row[11] + more[id])
			}
			people[id] = p
			out = append(out, Entry{List: ListOFAC, EntryID: id, Name: name, Kind: kind, Born: p.Born, Countries: p.Countries})
		}
	}); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: SDN holds no names", ErrNotTheList)
	}
	if err := read(alt, "ALT", func(row []string) {
		id, name := null(row[0]), null(row[3])
		if _, ok := kinds[id]; ok && name != "" {
			out = append(out, Entry{List: ListOFAC, EntryID: id, Name: name, Alias: true, Kind: kinds[id], Born: people[id].Born,
				Countries: people[id].Countries})
		}
	}); err != nil {
		return nil, err
	}
	return dedupe(out), nil
}

// dedupe keeps one row per entry and normalised name: the strongest — a primary name over an alias, a good alias over
// a weak one. The UK list repeats a name on a row for each address.
func dedupe(in []Entry) []Entry {
	type key struct{ id, norm string }
	at := map[key]int{}
	out := in[:0]
	for _, e := range in {
		n := Normalise(e.Name)
		if n == "" {
			continue
		}
		k := key{e.EntryID, n}
		if i, ok := at[k]; ok {
			if !e.Alias && out[i].Alias || !e.Weak && out[i].Weak && e.Alias == out[i].Alias {
				out[i] = e
			}
			continue
		}
		at[k] = len(out)
		out = append(out, e)
	}
	return out
}

// folds are letters NFKD does not take apart.
var folds = strings.NewReplacer("ß", "ss", "ẞ", "SS", "Æ", "AE", "æ", "ae", "Œ", "OE", "œ", "oe", "Ø", "O", "ø", "o",
	"Ł", "L", "ł", "l", "Đ", "D", "đ", "d", "Ð", "D", "ð", "d", "Þ", "TH", "þ", "th", "ı", "i", "'", "", "’", "", "`", "")

// Normalise is a name as it is compared: its letters folded to plain upper-case ASCII (é is E, ß is SS), apostrophes
// dropped, anything else that is not a letter or a digit a space, and its words sorted — so "HAQ, Mian Abdul" and
// "Mian Abdul Haq" are one name. A name of no letters or digits is "".
func Normalise(name string) string {
	s, _, err := transform.String(transform.Chain(norm.NFKD, runes.Remove(runes.In(unicode.Mn)), norm.NFC), folds.Replace(name))
	if err != nil {
		s = name
	}
	words := strings.FieldsFunc(strings.ToUpper(s), func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	sort.Strings(words)
	return strings.Join(words, " ")
}

// similarity is the Jaro-Winkler similarity of two words of normalised names, in basis points: 10,000 is the same
// word. Closeness scores a name with it word by word.
func similarity(a, b string) int {
	if a == b {
		return 10_000
	}
	la, lb := len(a), len(b)
	if la == 0 || lb == 0 {
		return 0
	}
	window := max(la, lb)/2 - 1
	if window < 0 {
		window = 0
	}
	ma, mb := make([]bool, la), make([]bool, lb)
	m := 0
	for i := 0; i < la; i++ {
		for j := max(0, i-window); j < min(lb, i+window+1); j++ {
			if !mb[j] && a[i] == b[j] {
				ma[i], mb[j] = true, true
				m++
				break
			}
		}
	}
	if m == 0 {
		return 0
	}
	t, j := 0, 0
	for i := 0; i < la; i++ {
		if !ma[i] {
			continue
		}
		for !mb[j] {
			j++
		}
		if a[i] != b[j] {
			t++
		}
		j++
	}
	fm := float64(m)
	jaro := (fm/float64(la) + fm/float64(lb) + (fm-float64(t)/2)/fm) / 3
	prefix := 0
	for prefix < min(4, la, lb) && a[prefix] == b[prefix] {
		prefix++
	}
	jw := jaro + float64(prefix)*0.1*(1-jaro)
	bps := int(jw*10_000 + 0.5)
	if bps >= 10_000 { // only the same name is exact
		bps = 9_999
	}
	return bps
}

// DefaultFuzzyThreshold is LENS_SCREENING_FUZZY_THRESHOLD until Nicolai sets it: the per-word similarity at which a
// name is held (B30.152). testdata/name_matches.csv sets it, and TestCloseness_TheNameListHoldsAndClears fails when
// either side of that list breaks. Scored word by word, each respelling of a listed name on the list scores at least
// 0.8933 (Andrei Gusun against GUZUN, Andrei: GUSUN to GUZUN), each listed name written with a middle name or
// patronymic left out at least 0.9333 (Ramzan Kadirov against KADYROV, Ramzan Akhmatovich: KADIROV to KADYROV), and
// each ordinary name that shares only a first name with a listed one at most 0.8756 (Andrei Guzman: GUZMAN to GUZUN).
// 0.89 holds every respelling and clears every ordinary name; 0.90, the line the whole-name score used, lets Andrei
// Gusun through. The two sides are 0.0177 apart, so no threshold separates every respelling from every neighbour for
// ever: a name the list did not foresee is decided by an operator, who releases a held or blocked case with step-up
// and an audit row (Screener.Decide). Matching the shorter name's words holds some ordinary names too, a patronymic
// read as a surname the commonest (Igor Ivanov against SECHIN, Igor Ivanovich, 0.9333): an operator clears those.
const DefaultFuzzyThreshold = 0.89

// Closeness is how close the normalised name screened is to a normalised listed one, word by word (B30.152), in basis
// points: 0 when it is not close at thresholdBPS, otherwise the similarity of its weakest matched word, at most 9,999
// (only the same normalised name is exact). weak says the listed name is a low-quality alias. A name is close when:
//
//   - every word of the shorter of the two names (fewer words; either, when they have as many) has a word of the longer
//     at least thresholdBPS similar — its initials (one-letter words) excepted, as a name is often written without
//     them — and at least two words of the longer are matched, or the two names are one word each. So a listed name
//     written with a middle name or patronymic left out is still held (Igor Sechin against SECHIN, Igor Ivanovich, the
//     commonest way a listed name is written), a word added is still held ("AA ENERGY FZCO (DUBAI)" against AA ENERGY
//     FZCO), and a first name shared with a listed person counts for nothing on its own (Andrei Gogu against GUZUN,
//     Andrei); or
//   - the listed name is one word of six letters or more, not a low-quality alias, found exactly as a word of the name
//     screened ("Rosneft Trading" against ROSNEFT). A shorter one-word name, or a one-word low-quality alias such as
//     MOHAMMED, is too common a word to hold every name it appears in; an exact match on it alone is still held.
//
// Two words run together on either side are one word of the other when they are exactly it ("ALQAIDA" is AL QAIDA,
// "Abu Bakr" is ABUBAKR) and count as two words matched; a pair joined and respelt at once is left to the operator, as
// scoring two words joined as one close word is the whole-name score again.
//
// The whole name scored as one string, as it was until B30.152, let a shared first name carry most of the score: it
// held Andrei Gogu, Andrei Rusu and 8 of 18 such names against GUZUN, Andrei and GURZHY, Andrei.
func Closeness(name, listed string, weak bool, thresholdBPS int) int {
	score, _ := newScreened(name).closeness(strings.Fields(listed), weak, thresholdBPS)
	return score
}

// ShortRespelling says whether a close match of name to listed rests only on the two being one word each, one of them
// under minExactWord letters, respelt (B30.155: Tesco against TEACO, Shell against SHELLEST). Its score is Closeness's,
// unchanged; a merchant on a card batch so matched is not held, but opens an operator case (Screener.ScreenPayment).
func ShortRespelling(name, listed string, weak bool, thresholdBPS int) bool {
	score, short := newScreened(name).closeness(strings.Fields(listed), weak, thresholdBPS)
	return score > 0 && short
}

// screened is a normalised name being screened: its words, and the set of them.
type screened struct {
	words []string
	set   map[string]bool
}

func newScreened(norm string) screened {
	s := screened{words: strings.Fields(norm), set: map[string]bool{}}
	for _, w := range s.words {
		s.set[w] = true
	}
	return s
}

// minExactWord is the fewest letters a one-word listed name has for a name to be held on that word alone (Closeness).
const minExactWord = 6

// closeness is Closeness, and whether the match rests only on a short one-word respelling (ShortRespelling).
func (s screened) closeness(listed []string, weak bool, thresholdBPS int) (int, bool) {
	if len(s.words) == 0 || len(listed) == 0 {
		return 0, false
	}
	if len(listed) == 1 && !weak && utf8.RuneCountInString(listed[0]) >= minExactWord && s.set[listed[0]] {
		return 9_999, false
	}
	// cover is the weakest similarity of a's words each matched to a word of b — closely, exactly as two of b's run
	// together, or run together with another of a's exactly as one of b's — or 0 when one is not matched, or when fewer
	// than two words are matched and a and b are not one word each. Two of a's words run together as one of b's count
	// as two words matched, as two of b's run together as one of a's do. short says a and b matched only as one word
	// each, respelt, one of the two under minExactWord letters.
	cover := func(a, b []string) (int, bool) {
		initials := slices.ContainsFunc(a, func(w string) bool { return len(w) > 1 })
		score, words, joins, done, hit, short := 9_999, 0, 0, make([]bool, len(a)), map[int]bool{}, false
		for i, w := range a {
			if done[i] || initials && len(w) == 1 {
				continue
			}
			words++
			if j, k := joinedIn(w, b); j >= 0 {
				done[i], hit[j], hit[k] = true, true, true
				continue
			}
			if j, sc := closest(w, b, thresholdBPS); j >= 0 {
				done[i], hit[j], score = true, true, min(score, sc)
				short = short || sc < 10_000 && min(utf8.RuneCountInString(w), utf8.RuneCountInString(b[j])) < minExactWord
				continue
			}
			for j, v := range a {
				if j == i {
					continue
				}
				if k := max(slices.Index(b, w+v), slices.Index(b, v+w)); k >= 0 {
					done[i], done[j], hit[k], joins = true, true, true, joins+1
					break
				}
			}
			if !done[i] {
				return 0, false
			}
		}
		if len(hit)+joins < 2 {
			if words != 1 || len(b) != 1 {
				return 0, false
			}
			return score, short
		}
		return score, false
	}
	score, short := 0, true
	for _, ab := range [][2][]string{{s.words, listed}, {listed, s.words}} {
		if len(ab[0]) > len(ab[1]) {
			continue
		}
		if sc, sh := cover(ab[0], ab[1]); sc > 0 {
			score, short = max(score, sc), short && sh
		}
	}
	return score, score > 0 && short
}

// closest is the place in ws of w's closest word and its similarity, or -1 when none is at least thresholdBPS similar.
func closest(w string, ws []string, thresholdBPS int) (int, int) {
	at, b := -1, 0
	for j, x := range ws {
		if couldReach(len(w), len(x), thresholdBPS) {
			if sc := similarity(w, x); sc > b {
				at, b = j, sc
			}
		}
	}
	if b < thresholdBPS {
		return -1, 0
	}
	return at, b
}

// joinedIn is the places in ws of two words that run together are w, or -1, -1.
func joinedIn(w string, ws []string) (int, int) {
	for j, x := range ws {
		for k, y := range ws {
			if j != k && len(x)+len(y) == len(w) && strings.HasPrefix(w, x) && strings.HasSuffix(w, y) {
				return j, k
			}
		}
	}
	return -1, -1
}

// couldReach says whether two names of these lengths could be thresholdBPS similar: Jaro-Winkler is at most
// 0.6·Jaro + 0.4, and Jaro at most (short/long + 2)/3.
func couldReach(la, lb, thresholdBPS int) bool {
	short, long := min(la, lb), max(la, lb)
	if long == 0 {
		return false
	}
	jaro := (float64(short)/float64(long) + 2) / 3
	return (0.6*jaro+0.4)*10_000 >= float64(thresholdBPS)
}

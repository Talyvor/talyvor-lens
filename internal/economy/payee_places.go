package economy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// payee_places.go — B41.110: COUNTRY AND CURRENCY RULES.
//
// An agent's rules may block, or hold for a person's approval, its payments to saved payees outside Talyvor by the
// country the payee is in (PayeeCountries) and the currency its account is in (PayeeCurrencies). Each maps a key to
// PlaceAllow, PlaceAsk or PlaceBlock. A country is keyed by its ISO 3166 code, every member state of the European Union
// by "EU" and every other country by "*": a country's own key wins over "EU", which wins over "*". A currency is keyed
// by its code (GBP, EUR, USD, USDC) or "*". A key no rule names is allowed. When both judge a payment the stricter
// wins. So {"GB": "allow", "EU": "allow", "*": "ask"} holds every payment to a payee outside the UK and the EU for
// approval and lets the others through to the rest of the rules.
//
// A held payment files an approval like any other (rule payee_country or payee_currency), never "always allowed"; a
// pull within a mandate the owner signed in advance is not held, but a blocked country or currency refuses it too.
// Making a key less strict, or removing one, loosens the rules, so it needs the owner's signature.

const (
	PlaceAllow = "allow"
	PlaceAsk   = "ask"
	PlaceBlock = "block"

	placeEU    = "EU" // every member state of the European Union
	placeOther = "*"  // every country, or currency, no other key names
)

// placeStrictness orders the actions: a higher one is stricter.
var placeStrictness = map[string]int{PlaceAllow: 0, PlaceAsk: 1, PlaceBlock: 2}

// euMembers are the European Union's 27 member states, by ISO 3166 code.
var euMembers = map[string]bool{"AT": true, "BE": true, "BG": true, "HR": true, "CY": true, "CZ": true, "DK": true,
	"EE": true, "FI": true, "FR": true, "DE": true, "GR": true, "HU": true, "IE": true, "IT": true, "LV": true, "LT": true,
	"LU": true, "MT": true, "NL": true, "PL": true, "PT": true, "RO": true, "SK": true, "SI": true, "ES": true, "SE": true}

var countryCode = regexp.MustCompile(`^[A-Z]{2}$`)

// validPayeePlaces checks a rules' country and currency keys and their actions.
func validPayeePlaces(countries, currencies map[string]string) error {
	for key, action := range countries {
		if key != placeOther && !countryCode.MatchString(key) {
			return fmt.Errorf("payee_countries names countries by their two-letter ISO code in capitals, \"EU\" or \"*\", not %q", key)
		}
		if _, ok := placeStrictness[action]; !ok {
			return fmt.Errorf("payee_countries[%q] is %q: it is allow, ask or block", key, action)
		}
	}
	for key, action := range currencies {
		if key != placeOther && MoneyCurrencies[key] == 0 {
			return fmt.Errorf("payee_currencies names GBP, EUR, USD, USDC or \"*\", not %q", key)
		}
		if _, ok := placeStrictness[action]; !ok {
			return fmt.Errorf("payee_currencies[%q] is %q: it is allow, ask or block", key, action)
		}
	}
	return nil
}

// countryAction is what countries do with a payee in country.
func countryAction(countries map[string]string, country string) string {
	if a, ok := countries[country]; ok {
		return a
	}
	if a, ok := countries[placeEU]; ok && euMembers[country] {
		return a
	}
	if a, ok := countries[placeOther]; ok {
		return a
	}
	return PlaceAllow
}

// currencyAction is what currencies do with a payee whose account is in currency.
func currencyAction(currencies map[string]string, currency string) string {
	if a, ok := currencies[currency]; ok {
		return a
	}
	if a, ok := currencies[placeOther]; ok {
		return a
	}
	return PlaceAllow
}

// payeePlace is the action r's country and currency rules take on a payment to p, and the rule that takes it: "" and
// PlaceAllow when they judge none — p is not a saved payee of the workspace, or r has no such rules.
func (r AgentRules) payeePlace(ctx context.Context, tx pgx.Tx, s *DualTokenStore, workspaceID string, p Payee) (action, rule, words string, err error) {
	if p.Kind != "outside" || len(r.PayeeCountries)+len(r.PayeeCurrencies) == 0 {
		return PlaceAllow, "", "", nil
	}
	payee, err := s.outsidePayee(ctx, tx, workspaceID, p.ID, "")
	if errors.Is(err, ErrPayeeNotFound) {
		return PlaceAllow, "", "", nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("economy: the payee's country: %w", err)
	}
	country, currency := strings.ToUpper(payee.Country), payeeCurrency(payee)
	byCountry, byCurrency := countryAction(r.PayeeCountries, country), currencyAction(r.PayeeCurrencies, currency)
	if placeStrictness[byCurrency] > placeStrictness[byCountry] {
		return byCurrency, ProofRulePayeeCurrency, "paid in " + currency, nil
	}
	return byCountry, ProofRulePayeeCountry, "in " + country, nil
}

// placesLoosened: some country, or currency, is judged less strictly by now than by was.
func placesLoosened(was, now map[string]string, action func(map[string]string, string) string, probes []string) bool {
	keys := slices.Concat(slices.Collect(maps.Keys(was)), slices.Collect(maps.Keys(now)), probes)
	return slices.ContainsFunc(keys, func(k string) bool { // "EU" is its members, each probed
		return k != placeEU && placeStrictness[action(now, k)] < placeStrictness[action(was, k)]
	})
}

// countryProbes stand for every country: each EU member, and "ZZ" — no country's code — for every one no key names.
var countryProbes = append(slices.Sorted(maps.Keys(euMembers)), "ZZ")

func payeeCountriesLoosened(was, now AgentRules) bool {
	return placesLoosened(was.PayeeCountries, now.PayeeCountries, countryAction, countryProbes)
}

func payeeCurrenciesLoosened(was, now AgentRules) bool {
	return placesLoosened(was.PayeeCurrencies, now.PayeeCurrencies, currencyAction, []string{"ZZZ"})
}

// placesText is a rules' countries or currencies as rules history shows them: "EU allow, GB allow, * ask".
func placesText(places map[string]string) string {
	if len(places) == 0 {
		return "any"
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(places)) {
		if k != placeOther {
			out = append(out, k+" "+places[k])
		}
	}
	if a, ok := places[placeOther]; ok {
		out = append(out, "others "+a)
	}
	return strings.Join(out, ", ")
}

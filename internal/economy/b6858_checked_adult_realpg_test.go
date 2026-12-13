package economy

import (
	"testing"
	"time"

	"github.com/talyvor/lens/internal/partners"
)

// B68.58 — a site is told "checked adult" only when the identity check confirmed a date of birth 18 years or more
// before it: a passed check of someone younger says no, and the check keeps the yes or no, never the date.
func TestB6858_CheckedAdultComesFromTheDateTheIdentityCheckConfirmed(t *testing.T) {
	pool := supplyPool(t)
	s := screenedStore(pool)
	verifiers := partners.OneVerifier(&partners.TestKYCProvider{})
	for ws, dob := range map[string]string{
		"ws-b6858-adult": "1990-12-10",
		"ws-b6858-minor": time.Now().AddDate(-17, 0, 0).Format(time.DateOnly),
	} {
		ctx := verifiedForLiveMoney(t, s, pool, ws)
		if _, err := s.StartVerification(ctx, verifiers, ws, "owner", VerificationRequest{Level: LevelContact, Email: "ada@example.com",
			Phone: "+447700900123"}); err != nil {
			t.Fatal(err)
		}
		c, err := s.StartVerification(ctx, verifiers, ws, "owner", VerificationRequest{Level: LevelIdentity, Name: "Ada Lovelace", Country: "GB",
			DateOfBirth: dob, Address: &HomeAddress{Lines: []string{"12 Marlborough Road"}, Town: "Twickenham", Postcode: "TW1 3AA", Country: "GB"}})
		if err != nil || c.Status != "completed" {
			t.Fatalf("%s: identity check = %+v, %v; want it passed", ws, c, err)
		}
		adult, err := signInCheckedAdult(ctx, pool, ws)
		if err != nil || adult != (ws == "ws-b6858-adult") {
			t.Fatalf("%s born %s: checked adult = %v, %v", ws, dob, adult, err)
		}
	}
}

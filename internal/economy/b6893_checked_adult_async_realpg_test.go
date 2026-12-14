package economy

import (
	"context"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/partners"
)

// laterKYC is a provider that, like Persona, answers a new identity check pending and passes it only when asked again.
type laterKYC struct{ partners.TestKYCProvider }

func (p *laterKYC) StartCheck(ctx context.Context, req partners.KYCRequest) (partners.Result, error) {
	res, err := p.TestKYCProvider.StartCheck(ctx, req)
	if req.Subject == partners.KYCPerson && err == nil {
		res.Status = partners.StatusPending
	}
	return res, err
}

func (p *laterKYC) CheckResult(ctx context.Context, ref string) (partners.Result, error) {
	return p.TestKYCProvider.CheckResult(ctx, ref)
}

// B68.93 — an identity check that completes in a later call keeps the yes or no its start recorded: the completed row
// says "checked adult" for an adult and not for a minor, and never the date.
func TestB6893_CheckedAdultKeptWhenTheCheckCompletesLater(t *testing.T) {
	pool := supplyPool(t)
	s := screenedStore(pool)
	verifiers := partners.OneVerifier(&laterKYC{})
	for ws, dob := range map[string]string{
		"ws-b6893-adult": "1990-12-10",
		"ws-b6893-minor": time.Now().AddDate(-17, 0, 0).Format(time.DateOnly),
	} {
		ctx := verifiedForLiveMoney(t, s, pool, ws)
		if _, err := s.StartVerification(ctx, verifiers, ws, "owner", VerificationRequest{Level: LevelContact, Email: "ada@example.com",
			Phone: "+447700900123"}); err != nil {
			t.Fatal(err)
		}
		c, err := s.StartVerification(ctx, verifiers, ws, "owner", VerificationRequest{Level: LevelIdentity, Name: "Ada Lovelace", Country: "GB",
			DateOfBirth: dob, Address: &HomeAddress{Lines: []string{"12 Marlborough Road"}, Town: "Twickenham", Postcode: "TW1 3AA", Country: "GB"}})
		if err != nil || c.Status != string(partners.StatusPending) {
			t.Fatalf("%s: identity check = %+v, %v; want it pending", ws, c, err)
		}
		if _, err := s.Verification(ctx, verifiers, ws); err != nil {
			t.Fatal(err)
		}
		var completed int
		var stored *bool
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'completed'),
			(array_agg(adult ORDER BY id DESC))[1] FROM workspace_verifications WHERE workspace_id = $1 AND level = 2`, ws).Scan(&completed, &stored); err != nil {
			t.Fatal(err)
		}
		want := ws == "ws-b6893-adult"
		if completed != 1 || stored == nil || *stored != want {
			t.Fatalf("%s born %s: %d completed rows, the completing row's adult = %v; want 1 and %v", ws, dob, completed, stored, want)
		}
		adult, err := signInCheckedAdult(ctx, pool, ws)
		if err != nil || adult != want {
			t.Fatalf("%s born %s: checked adult = %v, %v; want %v", ws, dob, adult, err, want)
		}
	}
}

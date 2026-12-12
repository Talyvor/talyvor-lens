package economy

import (
	"context"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/partners"
)

// B71.3 — a card payment of an agent's invoice cannot be refused (Stripe has taken it), so in a workspace with no live key
// its live money waits in the company account, where no agent spends it: its fee is taken there, and a refund of it
// comes out of there, while the agent's account holds none of it.
func TestB713_ALiveCardPaymentOfAnAgentsInvoiceWaitsInTheCompanyAccount(t *testing.T) {
	pool := supplyPool(t)
	gb := WithUseCountry(context.Background(), "GB")
	s := screenedStore(pool)
	s.SetAccountPartners(partners.NewRegistry(nil))
	const ws = "ws-b713-invoice"
	if _, err := pool.Exec(gb, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
		t.Fatal(err)
	}
	planGatesOnPlan(t, pool, ws, "team", false)
	liveVerified(t, pool, ws)
	_, _, company, sellerGBP := b5621Issuer(t, gb, s, ws, "")
	for _, key := range []string{CapabilityPaymentsIn, CapabilityMerchantAcceptance} {
		if _, err := s.ClearCapability(gb, key, "nicolai", ClearanceTerms{Reference: "B71.3 test", Licence: "EMI-900123",
			Partner: "Test Payments Ltd", Countries: []string{"GB"}, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	inv := b5621Invoice(t, gb, s, ws, sellerGBP.ID, 10000)
	if _, err := s.PayInvoiceByCard(gb, InvoiceCardPayment{InvoiceID: inv.ID, SessionID: "cs_b713_live", Payer: "Buyer Ltd",
		AmountMinor: 10000, Currency: "GBP", Funding: FundingLive, PaymentIntent: "pi_b713_live", ProcessorFeeMinor: 170}); err != nil {
		t.Fatal(err)
	}
	if b := moneyBalance(t, s, ws, sellerGBP.ID); b.LiveMinor != 0 {
		t.Errorf("the agent's account holds %d of live money from the card payment, want none until a key", b.LiveMinor)
	}
	if b := moneyBalance(t, s, ws, company.ID); b.LiveMinor != 10000-100-170 {
		t.Errorf("the company account holds %d of live money, want 9730: the payment less its fee", b.LiveMinor)
	}
	if _, err := s.ReturnInvoiceCardPayment(gb, "pi_b713_live", 10000); err != nil {
		t.Fatal(err)
	}
	if b := moneyBalance(t, s, ws, sellerGBP.ID); b.LiveMinor != 0 {
		t.Errorf("after the refund the agent's account holds %d of live money, want none: the refund comes out where it landed", b.LiveMinor)
	}
	if b := moneyBalance(t, s, ws, company.ID); b.LiveMinor != 0 {
		t.Errorf("after the full refund the company account holds %d of live money, want 0: the payment gone and its fee back", b.LiveMinor)
	}
}

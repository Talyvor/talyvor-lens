package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/screening"
)

// B48.56 — a bech32 address is the same address in all upper case (BIP 173), so the upper-case form of a mixer's bc1
// address is refused by the screening every payee, address-book entry and payment out asks, with a blocked case; a
// mixed-case bc1 string is not bech32, so it is compared exactly and matches nothing.
const b4856Sinbad = "bc1qq7p0es3dv5hcynjjf40f2xjjr6qp5py47d2f6n847vduuq9gvnyq7y9ecd" // Sinbad's, in mixers.csv

func TestB4856_AMixersBech32AddressInUpperCaseIsRefused(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b4856"
	screener := screening.NewScreener(pool, b4855Lists(t, pool))

	upper := strings.ToUpper(b4856Sinbad)
	if err := screener.ScreenPayee(ctx, ws, "payee-upper", upper, economy.CapabilityPaymentsOut); !errors.Is(err, screening.ErrBlocked) {
		t.Fatalf("screen Sinbad's address in upper case = %v; want refused", err)
	}
	var cases int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM compliance_cases WHERE workspace_id = $1 AND name = $2 AND status = 'blocked'
		AND matches @> jsonb_build_array(jsonb_build_object('list', $3::text))`, ws, upper, screening.ListMixers).Scan(&cases); err != nil {
		t.Fatal(err)
	}
	if cases != 1 {
		t.Fatalf("%d blocked mixer cases for Sinbad's address in upper case; want 1", cases)
	}

	mixed := b4856Sinbad[:len(b4856Sinbad)-2] + "CD"
	if err := screener.ScreenPayee(ctx, ws, "payee-mixed", mixed, economy.CapabilityPaymentsOut); err != nil {
		t.Fatalf("screen a mixed-case bc1 string = %v; want it compared exactly and matching nothing", err)
	}
}

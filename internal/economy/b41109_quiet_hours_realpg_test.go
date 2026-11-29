package economy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// zoneAt is a fixed-offset IANA zone in which it is now hour:xx, so a test can pay "at 23:00" or "at 09:00" through
// the real payment path, which judges the rules at the moment it runs. Etc/GMT-3 is three hours ahead of UTC.
func zoneAt(hour int) string {
	o := (hour - time.Now().UTC().Hour() + 24) % 24
	if o > 14 {
		o -= 24
	}
	switch {
	case o > 0:
		return fmt.Sprintf("Etc/GMT-%d", o)
	case o < 0:
		return fmt.Sprintf("Etc/GMT+%d", -o)
	}
	return "Etc/GMT"
}

// B41.109 — with quiet hours 22:00–07:00, a payment the agent starts at 23:00 is held for the owner's approval and
// posts nothing; the same payment at 09:00 is not held, and posts.
func TestB41109_APaymentInQuietHoursIsHeldForApproval_OutsideThemItIsNot(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	const ws = "ws-quiet-hours"
	sandboxConfirmed(t, pool, ws)
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreditLXC(ctx, ws, 100_000_000, "top-up", nil); err != nil {
		t.Fatal(err)
	}
	payer, err := s.CreateAgent(ctx, ws, "night owl", "user-quiet")
	if err != nil {
		t.Fatal(err)
	}
	payee, err := s.CreateAgent(ctx, ws, "supplier", "user-quiet")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FundAgent(ctx, ws, payer.ID, 10_000_000); err != nil {
		t.Fatal(err)
	}
	from, until := "22:00", "07:00"
	quietIn := func(zone string) {
		t.Helper()
		r, err := s.SetAgentRules(ctx, ws, payer.ID, AgentRules{QuietFrom: &from, QuietUntil: &until, Timezone: zone})
		if err != nil {
			t.Fatal(err)
		}
		if *r.QuietFrom != from || *r.QuietUntil != until {
			t.Fatalf("saved quiet hours %q–%q, want %s–%s", *r.QuietFrom, *r.QuietUntil, from, until)
		}
	}
	paid := func() (n int, sum int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(amount_ulxc), 0) FROM agent_postings
			WHERE workspace_id = $1 AND account = $2 AND kind = 'pay'`, ws, agentAccount(payee.ID)).Scan(&n, &sum); err != nil {
			t.Fatal(err)
		}
		return n, sum
	}

	// 23:00 in the agent's time zone: held for approval, and nothing reaches the payee's ledger.
	quietIn(zoneAt(23))
	_, err = s.PayAgent(ctx, ws, payer.ID, payee.ID, 2_000_000, "night order")
	var need *ApprovalNeededError
	if !errors.As(err, &need) || !strings.Contains(err.Error(), "quiet hours") {
		t.Fatalf("a payment at 23:00 = %v, want held for approval in the agent's quiet hours", err)
	}
	if n, _ := paid(); n != 0 {
		t.Fatalf("a payment held in quiet hours posted %d pay rows to the payee, want none", n)
	}
	a, err := s.GetAgentApproval(ctx, ws, need.ApprovalID)
	if err != nil || a.Status != "pending" || !a.InQuietHours {
		t.Fatalf("the approval = %+v (%v), want pending and in quiet hours", a, err)
	}

	// 09:00: the same payment is not held, and the payee's ledger has it.
	quietIn(zoneAt(9))
	if _, err := s.PayAgent(ctx, ws, payer.ID, payee.ID, 2_000_000, "night order"); err != nil {
		t.Fatalf("the same payment at 09:00 = %v, want paid", err)
	}
	if n, sum := paid(); n != 1 || sum != 2_000_000 {
		t.Fatalf("the payee's pay rows = %d summing %d µLXC, want one of 2000000", n, sum)
	}
}

// B41.109 — quiet hours are a rule that asks the owner, so shortening them, moving them or clearing them loosens the
// rules (and needs the owner's signature); setting them or widening them does not.
func TestB41109_ShorteningQuietHoursLoosens_WideningThemDoesNot(t *testing.T) {
	q := func(from, until string) AgentRules {
		return AgentRules{QuietFrom: &from, QuietUntil: &until, Timezone: "Europe/London"}
	}
	looser := func(was, now AgentRules) bool {
		for _, c := range rulesChanges(was, now) {
			if c.looser {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		name     string
		was, now AgentRules
		want     bool
	}{
		{"set where there were none", q("", ""), q("22:00", "07:00"), false},
		{"widened", q("22:00", "07:00"), q("21:00", "08:00"), false},
		{"shortened", q("22:00", "07:00"), q("23:00", "07:00"), true},
		{"cleared", q("22:00", "07:00"), q("", ""), true},
		{"moved to another time zone", q("22:00", "07:00"), func() AgentRules { r := q("22:00", "07:00"); r.Timezone = "Asia/Tokyo"; return r }(), true},
	} {
		if got := looser(tc.was, tc.now); got != tc.want {
			t.Errorf("quiet hours %s: looser = %v, want %v (%v)", tc.name, got, tc.want, rulesChanges(tc.was, tc.now))
		}
	}
}

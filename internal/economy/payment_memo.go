package economy

import (
	"errors"
	"unicode/utf8"
)

// MaxPaymentMemo is the most characters a payment's memo may hold (B50.65). A memo is kept on the agents' ledger
// (agent_postings.ref), which nothing ever deletes from, so a longer one is refused, never cut.
const MaxPaymentMemo = 200

// ErrPaymentMemo: a memo over MaxPaymentMemo characters.
var ErrPaymentMemo = errors.New("a payment's memo can be at most 200 characters")

func checkPaymentMemo(memo string) error {
	if utf8.RuneCountInString(memo) > MaxPaymentMemo {
		return ErrPaymentMemo
	}
	return nil
}

package service

import (
	"errors"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// errCashuNotReady keeps the server from starting with cashu payments on.
//
// The cashu client asks the mint that the token itself names whether the token
// is good, so anybody running a mint can upload for free and make this server
// call any address. And it never swaps a token's proofs, so the sender keeps
// the money. Both must be fixed, with tests, before this check goes.
var errCashuNotReady = errors.New("payment.cashu.enabled must be off: the cashu client accepts tokens from any mint and does not take the money (see src/service/payment_ready.go)")

// paymentsReady refuses payment settings that are not safe to run.
func paymentsReady(p *config.PaymentConfig) error {
	if p.Enabled && p.Cashu.Enabled {
		return errCashuNotReady
	}
	return nil
}

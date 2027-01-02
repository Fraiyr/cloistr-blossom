package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

func TestPaymentsReady_RefusesCashu(t *testing.T) {
	p := config.PaymentConfig{}
	require.NoError(t, paymentsReady(&p))
	p.Cashu.Enabled = true
	require.NoError(t, paymentsReady(&p), "payments are off as a whole")
	p.Enabled = true
	require.ErrorIs(t, paymentsReady(&p), errCashuNotReady)
	p.Cashu.Enabled, p.Lightning.Enabled = false, true
	require.NoError(t, paymentsReady(&p))
}

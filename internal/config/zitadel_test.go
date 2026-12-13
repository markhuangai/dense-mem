package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestZITADELServiceCredentialUsesServerConfiguration(t *testing.T) {
	t.Setenv("DENSE_MEM_ZITADEL_TEST_ISSUER", "https://id.example.test")
	t.Setenv("DENSE_MEM_ZITADEL_TEST_CLIENT_ID", "reader")
	t.Setenv("DENSE_MEM_ZITADEL_TEST_CLIENT_SECRET", "service-secret-canary")
	c, err := ZITADELServiceCredentialFor("TEST")
	require.NoError(t, err)
	require.Equal(t, "reader", c.ClientID)
	require.Contains(t, zitadelOperationalSecrets(), c.ClientSecret)
	_, err = ZITADELServiceCredentialFor("TEST_CLIENT_SECRET")
	require.Error(t, err)
	require.NotContains(t, err.Error(), c.ClientSecret)
	t.Setenv("DENSE_MEM_ZITADEL_TEST_ISSUER", "http://id.example.test")
	_, err = ZITADELServiceCredentialFor("TEST")
	require.Error(t, err)
	_, err = ZITADELServiceCredentialFor("../TEST")
	require.Error(t, err)
}

package component

import (
	"context"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/component"
	"github.com/catalystcommunity/foundry/v1/internal/component/certmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCertManagerInstallNeedsClientsInConfig shows the failure this wiring
// prevents: cert-manager's Install refuses a config without its clients.
func TestCertManagerInstallNeedsClientsInConfig(t *testing.T) {
	err := certmanager.NewComponent(nil).Install(context.Background(), component.ComponentConfig{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "helm_client not provided")
}

// Stand-ins that satisfy the interfaces; the test only checks where they land.
type stubCertManagerHelm struct{ certmanager.HelmClient }
type stubCertManagerK8s struct{ certmanager.K8sClient }

func TestAddCertManagerClients(t *testing.T) {
	cfg := component.ComponentConfig{"version": "v1.21.4"}
	helmClient := &stubCertManagerHelm{}
	k8sClient := &stubCertManagerK8s{}

	addCertManagerClients(cfg, helmClient, k8sClient)

	gotHelm, ok := cfg["helm_client"].(certmanager.HelmClient)
	require.True(t, ok, "helm_client must satisfy certmanager.HelmClient")
	assert.Same(t, helmClient, gotHelm)
	gotK8s, ok := cfg["k8s_client"].(certmanager.K8sClient)
	require.True(t, ok, "k8s_client must satisfy certmanager.K8sClient")
	assert.Same(t, k8sClient, gotK8s)
	assert.Equal(t, "v1.21.4", cfg["version"], "existing settings are kept")
}

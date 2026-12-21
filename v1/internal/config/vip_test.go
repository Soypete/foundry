package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func text(value string) *string { return &value }

func TestVIPProviderDefaultsToKubeVIP(t *testing.T) {
	for _, provider := range []*string{nil, text(""), text(VIPProviderKubeVIP)} {
		cluster := ClusterConfig{VIP: "192.168.1.100", VIPProvider: provider}
		require.NoError(t, cluster.validateVIPProvider())
		assert.False(t, cluster.UsesTailscaleVIP())
		assert.Equal(t, "192.168.1.100", cluster.IngressVIP())
		assert.Equal(t, "192.168.1.100", cluster.DescribeVIP())
		cluster.VIP = ""
		require.EqualError(t, cluster.ValidateVIPPresent(), "cluster.vip is required")
	}
}

func TestTailscaleVIPProvider(t *testing.T) {
	cluster := ClusterConfig{VIPProvider: text(VIPProviderTailscale)}
	require.NoError(t, cluster.validateVIPProvider())
	require.NoError(t, cluster.ValidateVIPPresent(), "setup fills the VIP in")
	assert.Equal(t, "k8s-api", cluster.TailscaleServiceName())
	assert.Contains(t, cluster.DescribeVIP(), "svc:k8s-api")

	cluster.VIP = "100.64.0.50"
	assert.Empty(t, cluster.IngressVIP())
	cluster.VIPServiceName = text("prod-api")
	require.NoError(t, cluster.validateVIPProvider())
	assert.Equal(t, "100.64.0.50 (Tailscale Service svc:prod-api)", cluster.DescribeVIP())
}

func TestVIPProviderErrors(t *testing.T) {
	require.ErrorContains(t, ClusterConfig{VIPProvider: text("metallb")}.validateVIPProvider(), "vip_provider")
	require.ErrorContains(t, ClusterConfig{VIPServiceName: text("api")}.validateVIPProvider(), "vip_provider is not tailscale")
	for _, name := range []string{"svc:api", "Api", "-api", "a b", "a;reboot"} {
		cluster := ClusterConfig{VIPProvider: text(VIPProviderTailscale), VIPServiceName: &name}
		require.ErrorContains(t, cluster.validateVIPProvider(), "without the svc: prefix", name)
	}
}

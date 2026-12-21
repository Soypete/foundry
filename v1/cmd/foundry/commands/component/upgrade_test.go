package component

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/catalystcommunity/foundry/v1/internal/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// fakeUpgradeClient stands in for the cluster's Helm releases.
type fakeUpgradeClient struct {
	upgradeErr error
	upgraded   []helm.UpgradeOptions
}

func (f *fakeUpgradeClient) AddRepo(context.Context, helm.RepoAddOptions) error { return nil }

func (f *fakeUpgradeClient) ReleaseState(context.Context, string, string) (*helm.ReleaseState, error) {
	return &helm.ReleaseState{Status: "deployed"}, nil
}

func (f *fakeUpgradeClient) Upgrade(_ context.Context, opts helm.UpgradeOptions) error {
	f.upgraded = append(f.upgraded, opts)
	return f.upgradeErr
}

func (f *fakeUpgradeClient) PreviewUpgrade(context.Context, helm.UpgradeOptions) (string, error) {
	return "kind: Deployment", nil
}

func TestUpgradeCommandArguments(t *testing.T) {
	// An empty home means no kubeconfig, so no case can reach a cluster.
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no component", []string{"test", "upgrade"}, "component name required"},
		{"unsupported component", []string{"test", "upgrade", "--version", "1.0.0", "grafana"}, "only tailscale is supported"},
		{"no version", []string{"test", "upgrade", "tailscale"}, "--version is required"},
		{"no kubeconfig", []string{"test", "upgrade", "tailscale", "--version", "1.106.5"}, "kubeconfig not found"},
		{"dry run without kubeconfig", []string{"test", "upgrade", "tailscale", "--version", "1.106.5", "--dry-run"}, "kubeconfig not found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cli.Command{Commands: []*cli.Command{UpgradeCommand}}
			assert.ErrorContains(t, cmd.Run(context.Background(), tt.args), tt.wantErr)
		})
	}
}

func TestPreviewTailscaleUpgrade(t *testing.T) {
	client := &fakeUpgradeClient{}
	upgrader, err := tailscale.NewUpgrader(client)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, previewTailscaleUpgrade(context.Background(), &out, upgrader, "1.106.5"))
	assert.Contains(t, out.String(), "kind: Deployment")
	assert.Contains(t, out.String(), "nothing was changed")
	assert.Empty(t, client.upgraded)
}

func TestUpgradeTailscale(t *testing.T) {
	t.Run("reports success", func(t *testing.T) {
		client := &fakeUpgradeClient{}
		upgrader, err := tailscale.NewUpgrader(client)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, upgradeTailscale(context.Background(), &out, upgrader, "1.106.5"))
		require.Len(t, client.upgraded, 1)
		assert.Equal(t, "1.106.5", client.upgraded[0].Version)
		assert.Contains(t, out.String(), "upgraded to 1.106.5")
	})

	t.Run("does not claim success on failure", func(t *testing.T) {
		upgrader, err := tailscale.NewUpgrader(&fakeUpgradeClient{upgradeErr: fmt.Errorf("timed out")})
		require.NoError(t, err)

		var out bytes.Buffer
		require.ErrorContains(t, upgradeTailscale(context.Background(), &out, upgrader, "1.106.5"), "timed out")
		assert.NotContains(t, out.String(), "✓")
	})
}

// loadTailscaleComponent loads a stack.yaml whose tailscale component has the
// given settings, so tests see the shape the loader really produces.
func loadTailscaleComponent(t *testing.T, settings string) config.ComponentConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stack.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`cluster:
  name: test
  primary_domain: example.com
  vip: 192.168.1.100
components:
  tailscale:
    oauth_client_id: synthetic-id
`+settings), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	return cfg.Components["tailscale"]
}

func TestNewTailscaleConfig(t *testing.T) {
	t.Run("leaves chart defaults unset", func(t *testing.T) {
		cfg, err := newTailscaleConfig(loadTailscaleComponent(t, ""), "id", "secret", "")
		require.NoError(t, err)
		assert.Empty(t, cfg.Version)
		assert.Nil(t, cfg.OperatorImage)
		assert.Empty(t, cfg.Tags)
		assert.Empty(t, cfg.AdvertiseRoutes)
		assert.False(t, cfg.DNSConfig)
		assert.Empty(t, cfg.TailnetDomain)
		assert.Empty(t, cfg.TailnetDNS)
	})

	t.Run("accepts a missing component", func(t *testing.T) {
		cfg, err := newTailscaleConfig(config.ComponentConfig{}, "id", "secret", "")
		require.NoError(t, err)
		assert.Equal(t, "id", *cfg.OAuthClientID)
	})

	configured := `    version: 1.98.9
    operator_image: example/operator:v1
    tags: ["tag:k8s-operator"]
    advertise_routes: [172.16.0.0/16]
    dns_config: true
    tailnet_domain: tail1234.ts.net
    tailnet_dns: 100.100.100.101
`
	t.Run("maps configured settings", func(t *testing.T) {
		cfg, err := newTailscaleConfig(loadTailscaleComponent(t, configured), "id", "secret", "")
		require.NoError(t, err)
		assert.Equal(t, "1.98.9", cfg.Version)
		assert.Equal(t, "example/operator:v1", *cfg.OperatorImage)
		assert.Equal(t, []string{"tag:k8s-operator"}, cfg.Tags)
		assert.Equal(t, []string{"172.16.0.0/16"}, cfg.AdvertiseRoutes)
		assert.True(t, cfg.DNSConfig)
		assert.Equal(t, "tail1234.ts.net", cfg.TailnetDomain)
		assert.Equal(t, "100.100.100.101", cfg.TailnetDNS)
	})

	t.Run("command line version wins", func(t *testing.T) {
		cfg, err := newTailscaleConfig(loadTailscaleComponent(t, configured), "id", "secret", "1.106.5")
		require.NoError(t, err)
		assert.Equal(t, "1.106.5", cfg.Version)
	})

	// YAML reads this as a number; it must still constrain the version.
	t.Run("keeps an unquoted partial version", func(t *testing.T) {
		cfg, err := newTailscaleConfig(loadTailscaleComponent(t, "    version: 1.106\n"), "id", "secret", "")
		require.NoError(t, err)
		assert.Equal(t, "1.106", cfg.Version)
	})

	t.Run("rejects a non-boolean dns_config", func(t *testing.T) {
		_, err := newTailscaleConfig(loadTailscaleComponent(t, "    dns_config: \"yes\"\n"), "id", "secret", "")
		assert.ErrorContains(t, err, "dns_config must be true or false")
	})

	t.Run("rejects a non-string tailnet_domain", func(t *testing.T) {
		_, err := newTailscaleConfig(loadTailscaleComponent(t, "    tailnet_domain: [a.ts.net]\n"), "id", "secret", "")
		assert.ErrorContains(t, err, "tailnet_domain must be a string")
	})

	t.Run("rejects a non-string tailnet_dns", func(t *testing.T) {
		_, err := newTailscaleConfig(loadTailscaleComponent(t, "    tailnet_dns: [100.100.100.100]\n"), "id", "secret", "")
		assert.ErrorContains(t, err, "tailnet_dns must be a string")
	})
}

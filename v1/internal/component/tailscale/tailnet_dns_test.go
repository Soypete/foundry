package tailscale

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// The production adapter must satisfy the interface the command hands it to.
var _ ConfigMapDataApplier = (*KubeAdapter)(nil)

// tailnetConfig returns a valid config with the tailnet DNS forward enabled.
func tailnetConfig(domain, resolver string) *Config {
	cfg := validConfig()
	cfg.TailnetDomain = domain
	cfg.TailnetDNS = resolver
	return cfg
}

func TestNewTailnetDNSInstaller(t *testing.T) {
	_, err := NewTailnetDNSInstaller(nil, validConfig())
	assert.ErrorContains(t, err, "configmap client cannot be nil")

	_, err = NewTailnetDNSInstaller(&mockKubernetesClient{}, nil)
	assert.ErrorContains(t, err, "config cannot be nil")

	installer, err := NewTailnetDNSInstaller(&mockKubernetesClient{}, validConfig())
	require.NoError(t, err)
	assert.NotNil(t, installer)
}

func TestDeployTailnetDNS(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		client := &mockKubernetesClient{}
		installer, err := NewTailnetDNSInstaller(client, validConfig())
		require.NoError(t, err)

		require.NoError(t, installer.DeployTailnetDNS(context.Background()))
		assert.Empty(t, client.configMapsApplied, "CoreDNS must be left alone unless tailnet_domain is set")
	})

	t.Run("forwards the tailnet domain to MagicDNS by default", func(t *testing.T) {
		client := &mockKubernetesClient{}
		installer, err := NewTailnetDNSInstaller(client, tailnetConfig("tail6fbc5.ts.net", ""))
		require.NoError(t, err)

		require.NoError(t, installer.DeployTailnetDNS(context.Background()))
		require.Len(t, client.configMapsApplied, 1)
		applied := client.configMapsApplied[0]
		assert.Equal(t, "kube-system", applied.namespace)
		assert.Equal(t, "coredns-custom", applied.name)
		assert.Equal(t, map[string]string{
			"tailnet.server": "tail6fbc5.ts.net:53 {\n" +
				"    errors\n" +
				"    cache 30\n" +
				"    forward . 100.100.100.100\n" +
				"}\n",
		}, applied.data, "only the tailnet.server key is written")
	})

	t.Run("uses a configured resolver and normalizes the domain", func(t *testing.T) {
		client := &mockKubernetesClient{}
		installer, err := NewTailnetDNSInstaller(client, tailnetConfig(" Tail1234.TS.net. ", "100.100.100.53"))
		require.NoError(t, err)

		require.NoError(t, installer.DeployTailnetDNS(context.Background()))
		require.Len(t, client.configMapsApplied, 1)
		assert.Equal(t,
			"tail1234.ts.net:53 {\n    errors\n    cache 30\n    forward . 100.100.100.53\n}\n",
			client.configMapsApplied[0].data[TailnetServerKey])
	})

	t.Run("rejects an invalid domain without writing", func(t *testing.T) {
		client := &mockKubernetesClient{}
		installer, err := NewTailnetDNSInstaller(client, tailnetConfig("example.com", ""))
		require.NoError(t, err)

		err = installer.DeployTailnetDNS(context.Background())
		assert.ErrorContains(t, err, "must be a tailnet MagicDNS domain ending in .ts.net")
		assert.Empty(t, client.configMapsApplied)
	})

	t.Run("propagates apply failure", func(t *testing.T) {
		client := &mockKubernetesClient{configMapErr: fmt.Errorf("forbidden")}
		installer, err := NewTailnetDNSInstaller(client, tailnetConfig("tail1234.ts.net", ""))
		require.NoError(t, err)

		err = installer.DeployTailnetDNS(context.Background())
		assert.ErrorContains(t, err, "kube-system/coredns-custom")
		assert.ErrorContains(t, err, "forbidden")
	})
}

func TestConfig_TailnetDNSValidation(t *testing.T) {
	tests := []struct {
		name       string
		domain     string
		resolver   string
		wantDomain string
		wantDNS    string
		wantErr    string
	}{
		{name: "unset", wantDNS: DefaultTailnetDNS},
		{name: "default resolver", domain: "tail1234.ts.net", wantDomain: "tail1234.ts.net", wantDNS: DefaultTailnetDNS},
		{name: "trailing dot and case", domain: "Tail1234.ts.net.", wantDomain: "tail1234.ts.net", wantDNS: DefaultTailnetDNS},
		{name: "ipv6 resolver", domain: "tail1234.ts.net", resolver: "fd7a:115c:a1e0::53", wantDomain: "tail1234.ts.net", wantDNS: "fd7a:115c:a1e0::53"},
		{name: "not a tailnet domain", domain: "example.com", wantErr: "must be a tailnet MagicDNS domain ending in .ts.net"},
		{name: "bare ts.net", domain: "ts.net", wantErr: "must be a tailnet MagicDNS domain ending in .ts.net"},
		{name: "suffix without dot", domain: "evilts.net", wantErr: "must be a tailnet MagicDNS domain ending in .ts.net"},
		{name: "empty label", domain: "tail..ts.net", wantErr: "is not a valid DNS name"},
		{name: "bad characters", domain: "tail_1234.ts.net", wantErr: "is not a valid DNS name"},
		{name: "leading hyphen", domain: "-tail.ts.net", wantErr: "is not a valid DNS name"},
		{name: "bad resolver", domain: "tail1234.ts.net", resolver: "magicdns", wantErr: `tailnet_dns "magicdns" must be an IP address`},
		{name: "resolver without domain", resolver: "100.100.100.100", wantErr: "tailnet_dns is set but tailnet_domain is not"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tailnetConfig(tt.domain, tt.resolver)
			err := cfg.Validate()
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			domain, err := cfg.TailnetDomainName()
			require.NoError(t, err)
			assert.Equal(t, tt.wantDomain, domain)
			resolver, err := cfg.TailnetResolver()
			require.NoError(t, err)
			assert.Equal(t, tt.wantDNS, resolver)
		})
	}
}

// TestApplyConfigMapDataKeepsOtherKeys checks the adapter merges per key: a
// ConfigMap another writer owns keeps its keys when Foundry writes its own.
func TestApplyConfigMapDataKeepsOtherKeys(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: CoreDNSCustomConfigMap, Namespace: CoreDNSCustomNamespace},
		Data: map[string]string{
			"other.server":   "example.internal:53 {\n    forward . 10.0.0.53\n}\n",
			TailnetServerKey: "stale.ts.net:53 {\n    forward . 100.100.100.100\n}\n",
		},
	}
	clientset := fake.NewClientset(existing)
	adapter, err := NewKubeAdapter(clientset, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()))
	require.NoError(t, err)

	installer, err := NewTailnetDNSInstaller(adapter, tailnetConfig("tail1234.ts.net", ""))
	require.NoError(t, err)

	ctx := context.Background()
	for i := 0; i < 2; i++ { // the second run proves the write converges
		require.NoError(t, installer.DeployTailnetDNS(ctx))
	}

	got, err := clientset.CoreV1().ConfigMaps(CoreDNSCustomNamespace).Get(ctx, CoreDNSCustomConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, existing.Data["other.server"], got.Data["other.server"], "keys Foundry does not own are kept")
	assert.Equal(t, tailnetServerBlock("tail1234.ts.net", DefaultTailnetDNS), got.Data[TailnetServerKey])
	assert.Len(t, got.Data, 2)
}

func TestApplyConfigMapDataCreatesConfigMap(t *testing.T) {
	clientset := fake.NewClientset()
	adapter, err := NewKubeAdapter(clientset, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()))
	require.NoError(t, err)

	ctx := context.Background()
	require.NoError(t, adapter.ApplyConfigMapData(ctx, CoreDNSCustomNamespace, CoreDNSCustomConfigMap,
		map[string]string{TailnetServerKey: "block"}))

	got, err := clientset.CoreV1().ConfigMaps(CoreDNSCustomNamespace).Get(ctx, CoreDNSCustomConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{TailnetServerKey: "block"}, got.Data)
}

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/catalystcommunity/foundry/v1/internal/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/kind/pkg/cluster"
)

// TestTailscaleTailnetDNSIntegration writes the tailnet CoreDNS forward into a
// coredns-custom ConfigMap that already holds a hand-written key, against a real
// API server, and checks the other key survives and repeat runs converge.
func TestTailscaleTailnetDNSIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	provider := newKindProvider()
	name := fmt.Sprintf("foundry-tailnet-dns-%d", time.Now().Unix())
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	t.Cleanup(func() {
		if err := provider.Delete(name, kubeconfig); err != nil {
			t.Errorf("failed to delete Kind cluster %s: %v", name, err)
		}
	})
	require.NoError(t, provider.Create(name,
		cluster.CreateWithKubeconfigPath(kubeconfig),
		cluster.CreateWithWaitForReady(5*time.Minute)))

	data, err := os.ReadFile(kubeconfig)
	require.NoError(t, err)
	k8sClient, err := k8s.NewClientFromKubeconfig(data)
	require.NoError(t, err)
	ctx := context.Background()
	configMaps := k8sClient.Clientset().CoreV1().ConfigMaps(tailscale.CoreDNSCustomNamespace)

	// As written by hand with kubectl: an unrelated key, plus a stale tailnet
	// key Foundry must take over rather than report as a conflict.
	otherBlock := "example.internal:53 {\n    forward . 10.0.0.53\n}\n"
	_, err = configMaps.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: tailscale.CoreDNSCustomConfigMap, Namespace: tailscale.CoreDNSCustomNamespace},
		Data: map[string]string{
			"other.server":             otherBlock,
			tailscale.TailnetServerKey: "stale.ts.net:53 {\n    forward . 100.100.100.100\n}\n",
		},
	}, metav1.CreateOptions{FieldManager: "kubectl-client-side-apply"})
	require.NoError(t, err)

	adapter, err := tailscale.NewKubeAdapter(k8sClient.Clientset(), k8sClient.DynamicClient())
	require.NoError(t, err)
	cfg := &tailscale.Config{TailnetDomain: "tail6fbc5.ts.net"}
	installer, err := tailscale.NewTailnetDNSInstaller(adapter, cfg)
	require.NoError(t, err)

	want := "tail6fbc5.ts.net:53 {\n    errors\n    cache 30\n    forward . 100.100.100.100\n}\n"
	var resourceVersion string
	for run := 1; run <= 2; run++ {
		require.NoError(t, installer.DeployTailnetDNS(ctx), "run %d", run)

		got, err := configMaps.Get(ctx, tailscale.CoreDNSCustomConfigMap, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"other.server":             otherBlock,
			tailscale.TailnetServerKey: want,
		}, got.Data, "run %d", run)

		if run == 2 {
			assert.Equal(t, resourceVersion, got.ResourceVersion, "an unchanged apply must not write")
		}
		resourceVersion = got.ResourceVersion
	}

	// A cluster without the ConfigMap gets one holding only Foundry's key.
	require.NoError(t, configMaps.Delete(ctx, tailscale.CoreDNSCustomConfigMap, metav1.DeleteOptions{}))
	require.NoError(t, installer.DeployTailnetDNS(ctx))
	got, err := configMaps.Get(ctx, tailscale.CoreDNSCustomConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{tailscale.TailnetServerKey: want}, got.Data)
}

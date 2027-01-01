package integration

import (
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// freshInstallImage stands in for the operator. The chart pulls the operator
// image on every start, so it must be a real image; pause stays running
// without joining a tailnet.
const freshInstallImage = "registry.k8s.io/pause:3.10"

// TestTailscaleFreshInstallIntegration runs Foundry's whole Tailscale install
// on an empty cluster, then runs it again the way a reinstall would.
//
// It covers what Foundry writes: the OAuth secret, the operator release, the
// tailnet DNS forward and the absence of opt-in resources. The operator is a
// stand-in, so tailnet behavior is not covered.
func TestTailscaleFreshInstallIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	c := newTailscaleCluster(t)

	clientID, clientSecret, image := "synthetic-id", "synthetic-secret", freshInstallImage
	cfg := &tailscale.Config{
		OAuthClientID:     &clientID,
		OAuthClientSecret: &clientSecret,
		Version:           tailscaleToVersion,
		OperatorImage:     &image,
		Tags:              []string{"tag:k8s"},
		TailnetDomain:     "tail6fbc5.ts.net",
	}
	adapter, err := tailscale.NewKubeAdapter(c.k8s.Clientset(), c.k8s.DynamicClient())
	require.NoError(t, err)
	helmInstaller, err := tailscale.NewHelmInstaller(c.helm, cfg)
	require.NoError(t, err)
	crds, err := tailscale.NewCRDInstaller(adapter, cfg)
	require.NoError(t, err)
	dns, err := tailscale.NewTailnetDNSInstaller(adapter, cfg)
	require.NoError(t, err)
	installer, err := tailscale.NewInstaller(helmInstaller, crds, dns, adapter, cfg)
	require.NoError(t, err)

	wantDNS := map[string]string{
		tailscale.TailnetServerKey: "tail6fbc5.ts.net:53 {\n    errors\n    cache 30\n    forward . 100.100.100.100\n}\n",
	}
	configMaps := c.k8s.Clientset().CoreV1().ConfigMaps(tailscale.CoreDNSCustomNamespace)

	var dnsVersion, secretVersion string
	t.Run("fresh install", func(t *testing.T) {
		_, err := configMaps.Get(c.ctx, tailscale.CoreDNSCustomConfigMap, metav1.GetOptions{})
		require.Error(t, err, "a fresh kind cluster has no coredns-custom")

		require.NoError(t, installer.Install(c.ctx))

		secret := c.oauthSecret()
		assert.Equal(t, "synthetic-id", string(secret.Data["client_id"]))
		assert.Equal(t, "synthetic-secret", string(secret.Data["client_secret"]))
		assert.Equal(t, "keep", secret.Annotations["helm.sh/resource-policy"],
			"an uninstall must not take the credentials with it")
		secretVersion = secret.ResourceVersion

		c.assertRelease(1)
		operator, _ := c.operatorImages()
		assert.Equal(t, freshInstallImage, operator, "operator_image must reach the chart")
		assert.Equal(t, "tag:k8s", c.operatorEnv("OPERATOR_INITIAL_TAGS"))

		got, err := configMaps.Get(c.ctx, tailscale.CoreDNSCustomConfigMap, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wantDNS, got.Data)
		dnsVersion = got.ResourceVersion

		c.assertNoCustomResources()
	})

	t.Run("reinstall changes nothing but the release revision", func(t *testing.T) {
		require.NoError(t, installer.Install(c.ctx))

		c.assertRelease(2)
		operator, _ := c.operatorImages()
		assert.Equal(t, freshInstallImage, operator)

		got, err := configMaps.Get(c.ctx, tailscale.CoreDNSCustomConfigMap, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wantDNS, got.Data, "the tailnet entry must not be duplicated")
		assert.Equal(t, dnsVersion, got.ResourceVersion, "an unchanged DNS forward must not be rewritten")

		secret := c.oauthSecret()
		assert.Equal(t, "synthetic-secret", string(secret.Data["client_secret"]))
		assert.NotEmpty(t, secretVersion)

		c.assertNoCustomResources()
	})
}

// assertRelease checks the operator release is deployed at the pinned chart
// version with the given number of revisions.
func (c *tailscaleCluster) assertRelease(revisions int) {
	c.t.Helper()
	rel, err := action.NewGet(c.helmAction()).Run(tailscale.OperatorReleaseName)
	require.NoError(c.t, err)
	assert.Equal(c.t, tailscaleToVersion, rel.Chart.Metadata.Version)
	assert.Equal(c.t, "deployed", rel.Info.Status.String())
	assert.Equal(c.t, revisions, c.revisions())
}

// operatorEnv returns an environment variable of the operator container.
func (c *tailscaleCluster) operatorEnv(name string) string {
	c.t.Helper()
	deploy, err := c.k8s.Clientset().AppsV1().Deployments(tailscale.DefaultNamespace).
		Get(c.ctx, "operator", metav1.GetOptions{})
	require.NoError(c.t, err)
	for _, env := range deploy.Spec.Template.Spec.Containers[0].Env {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

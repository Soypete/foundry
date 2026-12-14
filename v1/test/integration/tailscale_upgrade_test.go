package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/catalystcommunity/foundry/v1/internal/helm"
	"github.com/catalystcommunity/foundry/v1/internal/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/cli"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/kind/pkg/cluster"
)

const (
	tailscaleFromVersion = "1.98.9"
	tailscaleToVersion   = "1.106.5"

	// standInImage replaces the operator image. The real one exits without
	// valid tailnet credentials, and these tests must not join a tailnet.
	standInImage = "foundry.test/k8s-operator"
)

// tailscaleCluster is a throwaway Kind cluster for exercising the operator's
// Helm chart against a real API server.
type tailscaleCluster struct {
	t          *testing.T
	ctx        context.Context
	kubeconfig string
	helm       *helm.Client
	k8s        *k8s.Client
}

func newTailscaleCluster(t *testing.T) *tailscaleCluster {
	t.Helper()
	provider := newKindProvider()
	name := fmt.Sprintf("foundry-tailscale-%d", time.Now().Unix())
	// Keep the cluster out of the developer's own kubeconfig.
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")

	t.Cleanup(func() {
		if err := provider.Delete(name, kubeconfig); err != nil {
			t.Errorf("failed to delete Kind cluster %s: %v", name, err)
		}
	})
	require.NoError(t, provider.Create(name,
		cluster.CreateWithKubeconfigPath(kubeconfig),
		cluster.CreateWithWaitForReady(5*time.Minute)))

	// The chart derives the image tag from its version, so the stand-in needs
	// one tag per version. Kind nodes already ship a pause image.
	nodes, err := provider.ListNodes(name)
	require.NoError(t, err)
	for _, node := range nodes {
		for _, version := range []string{tailscaleFromVersion, tailscaleToVersion} {
			require.NoError(t, node.Command("sh", "-c", fmt.Sprintf(
				`ctr -n k8s.io images tag "$(ctr -n k8s.io images ls -q name~=pause | grep -v sha256: | head -1)" %s:v%s`,
				standInImage, version)).Run())
		}
	}

	data, err := os.ReadFile(kubeconfig)
	require.NoError(t, err)
	helmClient, err := helm.NewClient(data, tailscale.DefaultNamespace)
	require.NoError(t, err)
	t.Cleanup(func() { helmClient.Close() })
	k8sClient, err := k8s.NewClientFromKubeconfig(data)
	require.NoError(t, err)

	c := &tailscaleCluster{t: t, ctx: context.Background(), kubeconfig: kubeconfig, helm: helmClient, k8s: k8sClient}
	require.NoError(t, helmClient.AddRepo(c.ctx, helm.RepoAddOptions{
		Name: tailscale.TailscaleRepoName, URL: tailscale.TailscaleRepoURL,
	}))
	return c
}

// standInValues points the chart at the preloaded image.
func standInValues() map[string]interface{} {
	return map[string]interface{}{"operatorConfig": map[string]interface{}{
		"image": map[string]interface{}{"repository": standInImage, "pullPolicy": "IfNotPresent"},
	}}
}

func (c *tailscaleCluster) installOld(values map[string]interface{}) {
	c.t.Helper()
	require.NoError(c.t, c.helm.Install(c.ctx, helm.InstallOptions{
		ReleaseName: tailscale.OperatorReleaseName, Namespace: tailscale.DefaultNamespace,
		Chart: tailscale.TailscaleRepoName + "/" + tailscale.OperatorChartName, Version: tailscaleFromVersion,
		Values: values, CreateNamespace: true, Wait: true, Timeout: 2 * time.Minute,
	}))
}

// helmAction returns Helm configuration for operations helm.Client lacks.
func (c *tailscaleCluster) helmAction() *action.Configuration {
	c.t.Helper()
	settings := cli.New()
	settings.KubeConfig = c.kubeconfig
	settings.SetNamespace(tailscale.DefaultNamespace)
	cfg := new(action.Configuration)
	require.NoError(c.t, cfg.Init(settings.RESTClientGetter(), tailscale.DefaultNamespace, "secret",
		func(string, ...interface{}) {}))
	return cfg
}

func (c *tailscaleCluster) revisions() int {
	c.t.Helper()
	history, err := action.NewHistory(c.helmAction()).Run(tailscale.OperatorReleaseName)
	require.NoError(c.t, err)
	return len(history)
}

func (c *tailscaleCluster) oauthSecret() *corev1.Secret {
	c.t.Helper()
	secret, err := c.k8s.Clientset().CoreV1().Secrets(tailscale.DefaultNamespace).
		Get(c.ctx, tailscale.OAuthSecretName, metav1.GetOptions{})
	require.NoError(c.t, err)
	return secret
}

// operatorImages returns the operator's own image and the one it gives proxies.
func (c *tailscaleCluster) operatorImages() (operator, proxy string) {
	c.t.Helper()
	deploy, err := c.k8s.Clientset().AppsV1().Deployments(tailscale.DefaultNamespace).
		Get(c.ctx, "operator", metav1.GetOptions{})
	require.NoError(c.t, err)
	container := deploy.Spec.Template.Spec.Containers[0]
	for _, env := range container.Env {
		if env.Name == "PROXY_IMAGE" {
			proxy = env.Value
		}
	}
	return container.Image, proxy
}

// untouched returns the resourceVersions of objects an upgrade must not write.
func (c *tailscaleCluster) untouched() map[string]string {
	c.t.Helper()
	coredns, err := c.k8s.Clientset().CoreV1().ConfigMaps("kube-system").Get(c.ctx, "coredns", metav1.GetOptions{})
	require.NoError(c.t, err)
	return map[string]string{"oauth secret": c.oauthSecret().ResourceVersion, "coredns": coredns.ResourceVersion}
}

// managedVersions returns the resourceVersions of objects the chart owns.
func (c *tailscaleCluster) managedVersions() map[string]string {
	c.t.Helper()
	role, err := c.k8s.Clientset().RbacV1().ClusterRoles().Get(c.ctx, "tailscale-operator", metav1.GetOptions{})
	require.NoError(c.t, err)
	crds, err := c.k8s.DynamicClient().Resource(crdResource).List(c.ctx, metav1.ListOptions{})
	require.NoError(c.t, err)
	versions := map[string]string{"clusterrole": role.ResourceVersion}
	for _, crd := range crds.Items {
		versions[crd.GetName()] = crd.GetResourceVersion()
	}
	return versions
}

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

func (c *tailscaleCluster) assertNoCustomResources() {
	c.t.Helper()
	for _, resource := range []string{"connectors", "dnsconfigs"} {
		list, err := c.k8s.DynamicClient().Resource(schema.GroupVersionResource{
			Group: "tailscale.com", Version: "v1alpha1", Resource: resource,
		}).List(c.ctx, metav1.ListOptions{})
		require.NoError(c.t, err)
		assert.Empty(c.t, list.Items, resource)
	}
}

// TestTailscaleUpgradeIntegration rehearses upgrading an operator that was
// installed with Helm directly, using the published charts.
//
// It covers what Helm and Foundry do to the cluster. The operator itself is a
// stand-in, so proxy behavior is not covered.
func TestTailscaleUpgradeIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	c := newTailscaleCluster(t)
	upgrader, err := tailscale.NewUpgrader(c.helm)
	require.NoError(t, err)
	core := c.k8s.Clientset().CoreV1()

	// The operator was installed over a secret created by hand.
	_, err = core.Namespaces().Create(c.ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: tailscale.DefaultNamespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = core.Secrets(tailscale.DefaultNamespace).Create(c.ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tailscale.OAuthSecretName},
		StringData: map[string]string{"client_id": "synthetic-id", "client_secret": "synthetic-secret"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	c.installOld(standInValues())
	before := c.untouched()

	t.Run("preview changes nothing", func(t *testing.T) {
		managed := c.managedVersions()
		manifest, err := upgrader.Preview(c.ctx, tailscaleToVersion)
		require.NoError(t, err)
		assert.Contains(t, manifest, standInImage+":v"+tailscaleToVersion)
		assert.NotContains(t, manifest, "synthetic-secret")

		assert.Equal(t, managed, c.managedVersions())
		assert.Equal(t, before, c.untouched())
		assert.Equal(t, 1, c.revisions())
	})

	t.Run("upgrade moves only the operator release", func(t *testing.T) {
		require.NoError(t, upgrader.Upgrade(c.ctx, tailscaleToVersion))

		operator, proxy := c.operatorImages()
		assert.Equal(t, standInImage+":v"+tailscaleToVersion, operator)
		assert.Equal(t, "tailscale/tailscale:v"+tailscaleToVersion, proxy)
		assert.Equal(t, 2, c.revisions())
		assert.Contains(t, c.managedVersions(), "peerrelays.tailscale.com", "helm upgrade must update the chart's CRDs")
		assert.Equal(t, before, c.untouched())
		c.assertNoCustomResources()
	})

	t.Run("downgrade is refused", func(t *testing.T) {
		require.ErrorContains(t, upgrader.Upgrade(c.ctx, tailscaleFromVersion), "older than the installed")
		assert.Equal(t, 2, c.revisions())
	})

	t.Run("rollback restores the old release", func(t *testing.T) {
		rollback := action.NewRollback(c.helmAction())
		rollback.Version, rollback.Wait, rollback.Timeout = 1, true, 2*time.Minute
		require.NoError(t, rollback.Run(tailscale.OperatorReleaseName))

		operator, proxy := c.operatorImages()
		assert.Equal(t, standInImage+":v"+tailscaleFromVersion, operator)
		assert.Equal(t, "tailscale/tailscale:v"+tailscaleFromVersion, proxy)
		_, err := c.k8s.Clientset().RbacV1().Roles(tailscale.DefaultNamespace).Get(c.ctx, "proxies", metav1.GetOptions{})
		assert.NoError(t, err, "1.98 proxies need their shared role back")
		assert.Equal(t, before, c.untouched())
	})

	t.Run("upgrade works again after a rollback", func(t *testing.T) {
		require.NoError(t, upgrader.Upgrade(c.ctx, tailscaleToVersion))
		assert.Equal(t, before, c.untouched())
	})

	// A release that stores its credentials as values owns the secret, so a
	// reset would delete it unless the secret is marked to be kept.
	t.Run("resetting a release keeps the OAuth secret it owned", func(t *testing.T) {
		require.NoError(t, c.helm.Uninstall(c.ctx, helm.UninstallOptions{
			ReleaseName: tailscale.OperatorReleaseName, Namespace: tailscale.DefaultNamespace,
			Wait: true, Timeout: 2 * time.Minute,
		}))
		err := core.Secrets(tailscale.DefaultNamespace).Delete(c.ctx, tailscale.OAuthSecretName, metav1.DeleteOptions{})
		require.True(t, err == nil || apierrors.IsNotFound(err), "%v", err)

		values := standInValues()
		values["oauth"] = map[string]interface{}{"clientId": "old-id", "clientSecret": "old-secret"}
		c.installOld(values)
		require.ErrorContains(t, upgrader.Upgrade(c.ctx, tailscaleToVersion), "holds its OAuth credentials")

		// These are the two steps Installer.Install performs.
		adapter, err := tailscale.NewKubeAdapter(c.k8s.Clientset(), c.k8s.DynamicClient())
		require.NoError(t, err)
		require.NoError(t, adapter.EnsureSecret(c.ctx, tailscale.DefaultNamespace, tailscale.OAuthSecretName,
			map[string]string{"client_id": "new-id", "client_secret": "new-secret"}))
		require.NoError(t, c.helm.Upgrade(c.ctx, helm.UpgradeOptions{
			ReleaseName: tailscale.OperatorReleaseName, Namespace: tailscale.DefaultNamespace,
			Chart: tailscale.TailscaleRepoName + "/" + tailscale.OperatorChartName, Version: tailscaleToVersion,
			Values: standInValues(), ValuesPolicy: helm.ValuesReset, DisableRetry: true,
			Wait: true, Timeout: 2 * time.Minute,
		}))
		assert.Equal(t, "new-secret", string(c.oauthSecret().Data["client_secret"]))
	})
}

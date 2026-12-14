package helm

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
)

const testRelease = "demo"

// writeChart writes a chart whose new version adds a default the old one lacks.
func writeChart(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o755))
	files := map[string]string{
		"Chart.yaml":  "apiVersion: v2\nname: demo\nversion: 2.0.0\n",
		"values.yaml": "kept: new-default\nadded: new-default\n",
		"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n" +
			"data:\n  kept: {{ .Values.kept }}\n  added: {{ .Values.added }}\n",
		"templates/secret.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: demo\n" +
			"stringData:\n  key: synthetic-secret-value\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	return dir
}

// releaseConfig returns an action configuration over in-memory storage that
// already holds one deployed release with a user-supplied value.
func releaseConfig(t *testing.T) *action.Configuration {
	t.Helper()
	store := storage.Init(driver.NewMemory())
	require.NoError(t, store.Create(&release.Release{
		Name:      testRelease,
		Namespace: "default",
		Version:   1,
		Info:      &release.Info{Status: release.StatusDeployed},
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{APIVersion: "v2", Name: "demo", Version: "1.0.0"},
			Values:   map[string]interface{}{"kept": "old-default"},
		},
		Config: map[string]interface{}{"kept": "user-value"},
	}))
	return &action.Configuration{
		Releases:     store,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...interface{}) {},
	}
}

func testClient(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient(mockKubeconfig(), "default")
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

func TestPreviewActionWritesNothing(t *testing.T) {
	cfg := releaseConfig(t)
	opts := UpgradeOptions{ReleaseName: testRelease, Chart: writeChart(t), ValuesPolicy: ValuesMerge}

	rel, err := testClient(t).runUpgrade(context.Background(), newPreviewAction(cfg, opts, "default"), opts)
	require.NoError(t, err)

	assert.Contains(t, rel.Manifest, "kind: ConfigMap")
	assert.NotContains(t, rel.Manifest, "synthetic-secret-value")

	history, err := cfg.Releases.History(testRelease)
	require.NoError(t, err)
	assert.Len(t, history, 1, "a preview must not record a revision")
}

func TestPreviewActionIsServerSideDryRun(t *testing.T) {
	preview := newPreviewAction(releaseConfig(t), UpgradeOptions{}, "default")
	assert.True(t, preview.DryRun)
	assert.Equal(t, "server", preview.DryRunOption)
	assert.True(t, preview.HideSecret)
}

// TestValuesPolicy runs Helm over a release that stores a user value. The new
// chart's added default must be present whichever policy applies.
func TestValuesPolicy(t *testing.T) {
	tests := []struct {
		name     string
		policy   ValuesPolicy
		values   map[string]interface{}
		wantKept string
	}{
		{"default keeps stored values when none are given", ValuesHelmDefault, nil, "user-value"},
		{"default replaces stored values when some are given", ValuesHelmDefault, map[string]interface{}{"other": "x"}, "new-default"},
		{"reset discards stored values even when none are given", ValuesReset, nil, "new-default"},
		{"merge keeps stored values", ValuesMerge, nil, "user-value"},
		{"merge lets given values win", ValuesMerge, map[string]interface{}{"kept": "given"}, "given"},
		{"merge clears a stored value set to null", ValuesMerge, map[string]interface{}{"kept": nil}, "new-default"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := releaseConfig(t)
			opts := UpgradeOptions{ReleaseName: testRelease, Chart: writeChart(t), ValuesPolicy: tt.policy, Values: tt.values}

			rel, err := testClient(t).runUpgrade(context.Background(), newUpgradeAction(cfg, opts, "default"), opts)
			require.NoError(t, err)
			assert.Contains(t, rel.Manifest, "kept: "+tt.wantKept)
			assert.Contains(t, rel.Manifest, "added: new-default")
			assert.Equal(t, 2, rel.Version)
		})
	}
}

func TestNewUpgradeActionDefaults(t *testing.T) {
	upgrade := newUpgradeAction(releaseConfig(t), UpgradeOptions{Version: "2.0.0", Wait: true, Timeout: time.Minute}, "default")
	assert.Equal(t, "2.0.0", upgrade.Version)
	assert.True(t, upgrade.Wait)
	assert.Equal(t, time.Minute, upgrade.Timeout)
	assert.False(t, upgrade.ResetThenReuseValues)
	assert.False(t, upgrade.ResetValues)
	assert.False(t, upgrade.ReuseValues)
	assert.False(t, upgrade.DryRun)
	assert.Empty(t, upgrade.DryRunOption)
}

// TestUpgradeDisableRetry confirms a transient failure is returned after one
// attempt. A --wait timeout falls in the same class.
func TestUpgradeDisableRetry(t *testing.T) {
	require.True(t, isTransientError(context.DeadlineExceeded))

	client := testClient(t)
	// Nothing listens on this port, so the call fails with a transient
	// "connection refused" without reaching any cluster.
	client.settings.KubeAPIServer = "https://127.0.0.1:1"

	start := time.Now()
	err := client.Upgrade(context.Background(), UpgradeOptions{
		ReleaseName: testRelease, Chart: writeChart(t), DisableRetry: true,
	})
	require.Error(t, err)
	assert.True(t, isTransientError(err), "the failure must be one that would otherwise be retried: %v", err)
	assert.NotContains(t, err.Error(), "retries")
	assert.Less(t, time.Since(start), retryDelay, "must not wait for a retry")
}

func TestPreviewUpgradeValidatesOptions(t *testing.T) {
	client := testClient(t)

	_, err := client.PreviewUpgrade(context.Background(), UpgradeOptions{Chart: "demo"})
	assert.ErrorContains(t, err, "release name cannot be empty")

	_, err = client.PreviewUpgrade(context.Background(), UpgradeOptions{ReleaseName: testRelease})
	assert.ErrorContains(t, err, "chart cannot be empty")

	_, err = client.PreviewUpgrade(context.Background(), UpgradeOptions{ReleaseName: testRelease, Chart: "nonexistent"})
	assert.ErrorContains(t, err, "failed to locate chart")
}

package helm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/release"
)

const syntheticCredential = "synthetic-credential"

// addRevision stores another revision of the test release.
func addRevision(t *testing.T, cfg *action.Configuration, version int, status release.Status, values map[string]interface{}, manifest string) {
	t.Helper()
	first, err := cfg.Releases.Get(testRelease, 1)
	require.NoError(t, err)
	require.NoError(t, cfg.Releases.Create(&release.Release{
		Name: testRelease, Namespace: "default", Version: version, Chart: first.Chart,
		Info: &release.Info{Status: status}, Config: values, Manifest: manifest,
	}))
}

// supersede marks the first revision as no longer deployed.
func supersede(t *testing.T, cfg *action.Configuration) {
	t.Helper()
	first, err := cfg.Releases.Get(testRelease, 1)
	require.NoError(t, err)
	first.Info.Status = release.StatusSuperseded
	require.NoError(t, cfg.Releases.Update(first))
}

func TestReadReleaseState(t *testing.T) {
	t.Run("missing release", func(t *testing.T) {
		_, err := readReleaseState(releaseConfig(t), "absent")
		assert.ErrorIs(t, err, ErrReleaseNotFound)
	})

	t.Run("describes values and resources without exposing contents", func(t *testing.T) {
		cfg := releaseConfig(t)
		supersede(t, cfg)
		addRevision(t, cfg, 2, release.StatusDeployed,
			map[string]interface{}{
				"oauth": map[string]interface{}{"clientId": "id", "clientSecret": syntheticCredential, "audience": ""},
				"image": nil,
				"tags":  []interface{}{"a"},
			},
			"---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: creds\nstringData:\n  key: "+syntheticCredential+
				"\n---\n# only a comment\n---\nkind: ConfigMap\nmetadata:\n  name: settings\n")

		state, err := readReleaseState(cfg, testRelease)
		require.NoError(t, err)
		assert.Equal(t, "deployed", state.Status)
		assert.False(t, state.Pending)
		assert.Equal(t, []string{"oauth.clientId", "oauth.clientSecret", "tags"}, state.SetValues)
		assert.True(t, state.HasValue("oauth.clientId"))
		assert.False(t, state.HasValue("oauth.audience"), "an empty value is not set")
		assert.True(t, state.HasResource("Secret", "creds"))
		assert.True(t, state.HasResource("ConfigMap", "settings"))
		assert.False(t, state.HasResource("Secret", "settings"))
		assert.NotContains(t, fmt.Sprintf("%#v", *state), syntheticCredential)
	})

	t.Run("a malformed manifest is not quoted in the error", func(t *testing.T) {
		cfg := releaseConfig(t)
		supersede(t, cfg)
		addRevision(t, cfg, 2, release.StatusDeployed, nil, "kind: Secret\n"+syntheticCredential+"\n")
		_, err := readReleaseState(cfg, testRelease)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), syntheticCredential)
	})

	for _, status := range []release.Status{release.StatusPendingInstall, release.StatusPendingUpgrade, release.StatusPendingRollback} {
		t.Run(status.String(), func(t *testing.T) {
			cfg := releaseConfig(t)
			addRevision(t, cfg, 2, status, nil, "")
			state, err := readReleaseState(cfg, testRelease)
			require.NoError(t, err)
			assert.Equal(t, status.String(), state.Status)
			assert.True(t, state.Pending)
		})
	}

	// Helm upgrades from the deployed revision, so that one's values count.
	t.Run("a failed upgrade reports the deployed revision's values", func(t *testing.T) {
		cfg := releaseConfig(t)
		addRevision(t, cfg, 2, release.StatusFailed, map[string]interface{}{"attempted": "x"}, "")
		state, err := readReleaseState(cfg, testRelease)
		require.NoError(t, err)
		assert.Equal(t, "failed", state.Status)
		first, err := cfg.Releases.Get(testRelease, 1)
		require.NoError(t, err)
		assert.Equal(t, first.Chart.Metadata.Version, state.ChartVersion)
		assert.NotEmpty(t, state.ChartVersion)
		assert.Equal(t, []string{"kept"}, state.SetValues)
	})
}

// TestRollbackClearsPending confirms that rolling back, the remedy suggested for
// an interrupted upgrade, makes the release upgradable again.
func TestRollbackClearsPending(t *testing.T) {
	cfg := releaseConfig(t)
	addRevision(t, cfg, 2, release.StatusPendingUpgrade, nil, "")
	opts := UpgradeOptions{ReleaseName: testRelease, Chart: writeChart(t), ValuesPolicy: ValuesMerge}

	_, err := testClient(t).runUpgrade(context.Background(), newUpgradeAction(cfg, opts, "default"), opts)
	require.ErrorContains(t, err, "in progress")

	rollback := action.NewRollback(cfg)
	rollback.Version = 1
	require.NoError(t, rollback.Run(testRelease))

	state, err := readReleaseState(cfg, testRelease)
	require.NoError(t, err)
	assert.False(t, state.Pending)
	_, err = testClient(t).runUpgrade(context.Background(), newUpgradeAction(cfg, opts, "default"), opts)
	require.NoError(t, err)
}

// TestStoredCredentialsRenderSecret shows why a release that stores credentials
// as values needs care: with a chart that renders a Secret from them, merging or
// Helm's default writes the stored credential again, and only a reset drops it.
func TestStoredCredentialsRenderSecret(t *testing.T) {
	chartDir := writeChart(t)
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "templates", "secret.yaml"), []byte(
		"{{ if .Values.credential }}\napiVersion: v1\nkind: Secret\nmetadata:\n  name: creds\n"+
			"stringData:\n  key: {{ .Values.credential }}\n{{ end }}\n"), 0o600))

	for _, tt := range []struct {
		policy     ValuesPolicy
		wantSecret bool
	}{{ValuesHelmDefault, true}, {ValuesMerge, true}, {ValuesReset, false}} {
		t.Run(fmt.Sprintf("policy %d", tt.policy), func(t *testing.T) {
			cfg := releaseConfig(t)
			supersede(t, cfg)
			addRevision(t, cfg, 2, release.StatusDeployed, map[string]interface{}{"credential": syntheticCredential}, "")
			opts := UpgradeOptions{ReleaseName: testRelease, Chart: chartDir, ValuesPolicy: tt.policy}

			rel, err := testClient(t).runUpgrade(context.Background(), newUpgradeAction(cfg, opts, "default"), opts)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSecret, rel.Config["credential"] != nil)

			state, err := readReleaseState(cfg, testRelease)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSecret, state.HasResource("Secret", "creds"))
		})
	}
}

func TestReleaseStateRequiresName(t *testing.T) {
	_, err := testClient(t).ReleaseState(context.Background(), "", "default")
	assert.ErrorContains(t, err, "release name cannot be empty")
}

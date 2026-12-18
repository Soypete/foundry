package tailscale

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeUpgradeClient adds release state and preview support to mockHelmClient.
type fakeUpgradeClient struct {
	mockHelmClient
	state        *helm.ReleaseState
	stateErr     error
	manifest     string
	previewErr   error
	previewCalls []helm.UpgradeOptions
}

func (f *fakeUpgradeClient) PreviewUpgrade(ctx context.Context, opts helm.UpgradeOptions) (string, error) {
	f.previewCalls = append(f.previewCalls, opts)
	return f.manifest, f.previewErr
}

func (f *fakeUpgradeClient) ReleaseState(ctx context.Context, name, namespace string) (*helm.ReleaseState, error) {
	if f.stateErr != nil {
		return nil, f.stateErr
	}
	if f.state == nil || name != OperatorReleaseName || namespace != DefaultNamespace {
		return nil, helm.ErrReleaseNotFound
	}
	return f.state, nil
}

// deployedState is a release with nothing that blocks an upgrade.
func deployedState() *helm.ReleaseState {
	return &helm.ReleaseState{
		Status:    "deployed",
		SetValues: []string{"operatorConfig.hostname"},
		Resources: []helm.ResourceRef{{Kind: "Deployment", Name: "operator"}},
	}
}

// The production client must satisfy the interface the command hands it to.
var _ UpgradeClient = (*helm.Client)(nil)

func newTestUpgrader(t *testing.T, client UpgradeClient) *Upgrader {
	t.Helper()
	upgrader, err := NewUpgrader(client)
	require.NoError(t, err)
	return upgrader
}

func TestNewUpgraderRequiresClient(t *testing.T) {
	_, err := NewUpgrader(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "helm client cannot be nil")
}

func TestUpgraderUpgrade(t *testing.T) {
	client := &fakeUpgradeClient{state: deployedState()}
	require.NoError(t, newTestUpgrader(t, client).Upgrade(context.Background(), "1.106.5"))

	assert.Len(t, client.repoAddCalls, 1)
	assert.Empty(t, client.installCalls, "an upgrade must never install")
	assert.Empty(t, client.uninstallCalls, "uninstalling would delete the chart's CRDs")
	assert.Empty(t, client.previewCalls)
	require.Len(t, client.upgradeCalls, 1)

	opts := client.upgradeCalls[0]
	assert.Equal(t, OperatorReleaseName, opts.ReleaseName)
	assert.Equal(t, DefaultNamespace, opts.Namespace)
	assert.Equal(t, "tailscale/tailscale-operator", opts.Chart)
	assert.Equal(t, "1.106.5", opts.Version)
	assert.Empty(t, opts.Values, "stack.yaml settings must not leak into an upgrade")
	assert.Equal(t, helm.ValuesMerge, opts.ValuesPolicy)
	assert.True(t, opts.DisableRetry)
	assert.True(t, opts.Wait)
	assert.Equal(t, DefaultInstallTimeout, opts.Timeout)
}

// TestUpgraderPreviewMatchesUpgrade confirms the reviewed manifest is rendered
// from the same options the upgrade then uses, and that previewing writes
// nothing.
func TestUpgraderPreviewMatchesUpgrade(t *testing.T) {
	client := &fakeUpgradeClient{
		state:    deployedState(),
		manifest: "kind: Deployment",
	}
	upgrader := newTestUpgrader(t, client)

	manifest, err := upgrader.Preview(context.Background(), "1.106.5")
	require.NoError(t, err)
	assert.Equal(t, "kind: Deployment", manifest)
	assert.Empty(t, client.upgradeCalls, "a preview must not upgrade")

	require.NoError(t, upgrader.Upgrade(context.Background(), "1.106.5"))
	assert.Equal(t, client.previewCalls, client.upgradeCalls)
}

func TestUpgraderPreconditions(t *testing.T) {
	// withValue returns an otherwise upgradable release that stores one value.
	withValue := func(path string) *helm.ReleaseState {
		state := deployedState()
		state.SetValues = append(state.SetValues, path)
		return state
	}
	newer := deployedState()
	newer.ChartVersion = "1.106.10"
	pendingWithCredentials := withValue("oauth.clientId")
	pendingWithCredentials.Status, pendingWithCredentials.Pending = "pending-upgrade", true
	chartOwnedSecret := deployedState()
	chartOwnedSecret.Resources = append(chartOwnedSecret.Resources, helm.ResourceRef{Kind: "Secret", Name: OAuthSecretName})

	tests := []struct {
		name    string
		client  fakeUpgradeClient
		version string
		wantErr []string
	}{
		{"empty version", fakeUpgradeClient{state: deployedState()}, "", []string{"version is required"}},
		{"blank version", fakeUpgradeClient{state: deployedState()}, "  ", []string{"version is required"}},
		{"version range", fakeUpgradeClient{state: deployedState()}, ">=1.100", []string{"not an exact chart version"}},
		{"partial version", fakeUpgradeClient{state: deployedState()}, "1.106", []string{"not an exact chart version"}},
		{"release lookup fails", fakeUpgradeClient{stateErr: fmt.Errorf("forbidden")}, "1.106.5", []string{"forbidden"}},
		{"not installed", fakeUpgradeClient{}, "1.106.5", []string{"not installed", "foundry component install tailscale"}},
		{
			"first install unfinished",
			fakeUpgradeClient{state: &helm.ReleaseState{Status: "pending-install", Pending: true}}, "1.106.5",
			[]string{"pending-install", "status=pending-install", "component install tailscale --version 1.106.5"},
		},
		{
			"upgrade unfinished",
			fakeUpgradeClient{state: &helm.ReleaseState{Status: "pending-upgrade", Pending: true}}, "1.106.5",
			[]string{"pending-upgrade", "helm rollback tailscale-operator <revision> -n tailscale"},
		},
		{
			"upgrade unfinished with stored credentials", fakeUpgradeClient{state: pendingWithCredentials}, "1.106.5",
			[]string{"Do not roll back", "status=pending-upgrade", "component install tailscale --version 1.106.5"},
		},
		{
			"downgrade", fakeUpgradeClient{state: newer}, "1.106.5",
			[]string{"older than the installed 1.106.10"},
		},
		{
			"uninstalled with history",
			fakeUpgradeClient{state: &helm.ReleaseState{Status: "uninstalled"}}, "1.106.5",
			[]string{"not installed", "helm uninstall tailscale-operator -n tailscale"},
		},
		{
			"OAuth credentials stored as values", fakeUpgradeClient{state: withValue("oauth.clientId")}, "1.106.5",
			[]string{"operator-oauth", "component install tailscale --version 1.106.5", "oauth.clientId", "operatorConfig.hostname"},
		},
		{
			"OAuth secret in the manifest", fakeUpgradeClient{state: chartOwnedSecret}, "1.106.5",
			[]string{"operator-oauth"},
		},
		{
			"image tag pinned", fakeUpgradeClient{state: withValue("operatorConfig.image.tag")}, "1.106.5",
			[]string{"would not move to 1.106.5", "--set operatorConfig.image=null"},
		},
		{
			"image digest pinned", fakeUpgradeClient{state: withValue("operatorConfig.image.digest")}, "1.106.5",
			[]string{"would not move to 1.106.5"},
		},
		{
			"repository unreachable",
			fakeUpgradeClient{state: deployedState(), mockHelmClient: mockHelmClient{addRepoErr: fmt.Errorf("repo unreachable")}},
			"1.106.5", []string{"repo unreachable"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &tt.client
			upgrader := newTestUpgrader(t, client)

			upgradeErr := upgrader.Upgrade(context.Background(), tt.version)
			_, previewErr := upgrader.Preview(context.Background(), tt.version)
			for _, want := range tt.wantErr {
				assert.ErrorContains(t, upgradeErr, want)
				assert.ErrorContains(t, previewErr, want)
			}
			// A pasted command must never act on the shell's current context.
			commands := strings.ReplaceAll(upgradeErr.Error(), "\\\n", "")
			for _, line := range strings.Split(commands, "\n") {
				if strings.HasPrefix(line, "  helm ") || strings.HasPrefix(line, "  kubectl ") {
					assert.Contains(t, line, "--kubeconfig ~/.foundry/kubeconfig")
				}
			}

			assert.Empty(t, client.upgradeCalls)
			assert.Empty(t, client.previewCalls)
		})
	}
}

func TestUpgraderAllowsHarmlessState(t *testing.T) {
	failed := deployedState()
	failed.Status = "failed"
	// An audience selects workload identity, for which the chart has no secret.
	workloadIdentity := deployedState()
	workloadIdentity.SetValues = []string{"oauth.audience", "oauth.clientId"}
	// A repository override alone still follows the chart's version.
	sameVersion := deployedState()
	sameVersion.ChartVersion = "1.106.5"
	mirror := deployedState()
	mirror.SetValues = []string{"operatorConfig.image.repository"}

	for name, state := range map[string]*helm.ReleaseState{
		"failed upgrade": failed, "workload identity": workloadIdentity, "image mirror": mirror, "same version": sameVersion,
	} {
		t.Run(name, func(t *testing.T) {
			client := &fakeUpgradeClient{state: state}
			require.NoError(t, newTestUpgrader(t, client).Upgrade(context.Background(), " 1.106.5 "))
			require.Len(t, client.upgradeCalls, 1)
			assert.Equal(t, "1.106.5", client.upgradeCalls[0].Version)
		})
	}
}

func TestUpgraderPropagatesHelmFailure(t *testing.T) {
	client := &fakeUpgradeClient{
		state:          deployedState(),
		mockHelmClient: mockHelmClient{upgradeErr: fmt.Errorf("timed out")},
		previewErr:     fmt.Errorf("invalid manifest"),
	}
	upgrader := newTestUpgrader(t, client)

	err := upgrader.Upgrade(context.Background(), "1.106.5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.Len(t, client.upgradeCalls, 1)

	_, err = upgrader.Preview(context.Background(), "1.106.5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid manifest")
}

func TestComponentPointsAtCommands(t *testing.T) {
	comp := &Component{}
	assert.ErrorContains(t, comp.Install(context.Background(), nil), "component install tailscale")
	assert.ErrorContains(t, comp.Upgrade(context.Background(), nil), "component upgrade tailscale")
	assert.NotContains(t, comp.Uninstall(context.Background()).Error(), "install tailscale'")
}

// clusterRecordingUpgradeClient is an upgrade client that could also write to
// the cluster, so a test can prove Upgrade never reaches for those methods.
type clusterRecordingUpgradeClient struct {
	fakeUpgradeClient
	mockKubernetesClient
}

// Upgrade must never change the tailnet DNS forward, even when its client
// could: it only moves the chart version. Re-running install applies it.
func TestUpgraderNeverWritesTailnetDNS(t *testing.T) {
	client := &clusterRecordingUpgradeClient{fakeUpgradeClient: fakeUpgradeClient{state: deployedState()}}
	upgrader := newTestUpgrader(t, client)

	require.NoError(t, upgrader.Upgrade(context.Background(), "1.106.5"))
	_, err := upgrader.Preview(context.Background(), "1.106.5")
	require.NoError(t, err)

	assert.Len(t, client.upgradeCalls, 1)
	assert.Empty(t, client.configMapsApplied, "upgrade must not touch CoreDNS")
	assert.Empty(t, client.manifestsApplied, "upgrade must not apply a Connector or DNSConfig")
}

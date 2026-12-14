package tailscale

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/catalystcommunity/foundry/v1/internal/helm"
)

// UpgradeClient is the Helm access an upgrade needs. *helm.Client satisfies it.
type UpgradeClient interface {
	repoAdder
	ReleaseState(ctx context.Context, name, namespace string) (*helm.ReleaseState, error)
	Upgrade(ctx context.Context, opts helm.UpgradeOptions) error
	PreviewUpgrade(ctx context.Context, opts helm.UpgradeOptions) (string, error)
}

// Upgrader moves an existing operator release to another chart version, keeping
// the values it was deployed with. Use Installer to apply stack.yaml settings.
//
// It writes only through Helm, so it cannot create a Connector or DNSConfig.
// Helm could still rewrite the OAuth secret when the chart owns it, so such
// releases are refused; see checkUpgradable.
type Upgrader struct {
	client UpgradeClient
}

// NewUpgrader creates an upgrader over the given Helm client.
func NewUpgrader(client UpgradeClient) (*Upgrader, error) {
	if client == nil {
		return nil, fmt.Errorf("helm client cannot be nil")
	}
	return &Upgrader{client: client}, nil
}

// Upgrade moves the operator release to the given chart version, keeping the
// values the release already has, and waits for the operator to become ready.
//
// The version must be exact. It fails when the operator is not installed or the
// release cannot be upgraded safely.
func (u *Upgrader) Upgrade(ctx context.Context, version string) error {
	opts, err := u.prepare(ctx, version)
	if err != nil {
		return err
	}
	if err := u.client.Upgrade(ctx, opts); err != nil {
		return fmt.Errorf("failed to upgrade Tailscale operator to %s: %w", opts.Version, err)
	}
	return nil
}

// Preview returns the manifest Upgrade would apply for the given chart version,
// without changing the cluster. It has the same preconditions as Upgrade.
func (u *Upgrader) Preview(ctx context.Context, version string) (string, error) {
	opts, err := u.prepare(ctx, version)
	if err != nil {
		return "", err
	}
	manifest, err := u.client.PreviewUpgrade(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("failed to preview Tailscale operator %s: %w", opts.Version, err)
	}
	return manifest, nil
}

// prepare checks the preconditions and builds the options shared by Upgrade and
// Preview, so a preview always describes the upgrade that would run.
func (u *Upgrader) prepare(ctx context.Context, version string) (helm.UpgradeOptions, error) {
	version, err := exactVersion(version)
	if err != nil {
		return helm.UpgradeOptions{}, err
	}

	state, err := u.client.ReleaseState(ctx, OperatorReleaseName, DefaultNamespace)
	if errors.Is(err, helm.ErrReleaseNotFound) {
		return helm.UpgradeOptions{}, fmt.Errorf(
			"Tailscale operator is not installed; run 'foundry component install tailscale' first")
	}
	if err != nil {
		return helm.UpgradeOptions{}, fmt.Errorf("failed to read the Tailscale operator release: %w", err)
	}
	if err := checkUpgradable(state, version); err != nil {
		return helm.UpgradeOptions{}, err
	}

	if err := addOperatorRepository(ctx, u.client); err != nil {
		return helm.UpgradeOptions{}, err
	}

	return helm.UpgradeOptions{
		ReleaseName:  OperatorReleaseName,
		Namespace:    DefaultNamespace,
		Chart:        operatorChart,
		Version:      version,
		ValuesPolicy: helm.ValuesMerge,
		DisableRetry: true,
		Wait:         true,
		Timeout:      DefaultInstallTimeout,
	}, nil
}

// exactVersion returns the trimmed version, rejecting the ranges Helm would
// accept: a preview and a later upgrade could resolve those differently.
func exactVersion(version string) (string, error) {
	version = strings.TrimSpace(version)
	if version == "" {
		return "", fmt.Errorf("a chart version is required to upgrade the Tailscale operator")
	}
	if _, err := semver.StrictNewVersion(version); err != nil {
		return "", fmt.Errorf("%q is not an exact chart version; use one like 1.106.5", version)
	}
	return version, nil
}

// kubeconfigFlag points the suggested helm and kubectl commands at the cluster
// Foundry manages. Without it they would act on the shell's current context.
const kubeconfigFlag = "--kubeconfig ~/.foundry/kubeconfig"

// installReplacesValues warns about what the suggested install command discards.
const installReplacesValues = "Install replaces all of the release's Helm values with the settings from stack.yaml."

// checkUpgradable refuses releases an upgrade would damage or not really move,
// and says how to get each one into an upgradable state.
func checkUpgradable(state *helm.ReleaseState, version string) error {
	install := "foundry component install tailscale --version " + version
	release := fmt.Sprintf("%s -n %s %s", OperatorReleaseName, DefaultNamespace, kubeconfigFlag)
	// Removing an unfinished revision's record leaves the cluster objects alone.
	clearRecord := fmt.Sprintf("kubectl delete secret -n %s %s -l owner=helm,name=%s,status=%s",
		DefaultNamespace, kubeconfigFlag, OperatorReleaseName, state.Status)

	switch {
	case state.Status == "pending-install":
		// There is no earlier revision to roll back to, and uninstalling would
		// delete the chart's CRDs. Helm adopts what the first attempt created.
		return fmt.Errorf("the Tailscale operator's first install did not finish (release status %s)\n\n"+
			"If no Helm operation is still running, clear the unfinished release record and install again.\n"+
			"%s\n  %s\n  %s",
			state.Status, installReplacesValues, clearRecord, install)

	case state.Pending && chartOwnsOAuthSecret(state):
		// Rolling back would write the stored credentials over the live secret.
		return fmt.Errorf("the Tailscale operator release has an unfinished Helm operation (release status %s), "+
			"and holds its OAuth credentials as Helm values\n\n"+
			"Do not roll back: that could restore old credentials. If no Helm operation is still running, clear "+
			"the unfinished release record and install again.\n"+
			"%s\n  %s\n  %s",
			state.Status, installReplacesValues, clearRecord, install)

	case state.Pending:
		return fmt.Errorf("the Tailscale operator release has an unfinished Helm operation (release status %s)\n\n"+
			"If it is no longer running, roll back to the last good revision and retry:\n"+
			"  helm history %s\n"+
			"  helm rollback %s <revision> -n %s %s",
			state.Status, release, OperatorReleaseName, DefaultNamespace, kubeconfigFlag)

	case state.Status == "uninstalled" || state.Status == "uninstalling":
		return fmt.Errorf("the Tailscale operator is not installed, but its Helm history remains (release status %s)\n\n"+
			"Clear the history and install again:\n"+
			"  helm uninstall %s\n"+
			"  %s",
			state.Status, release, install)

	case isDowngrade(state.ChartVersion, version):
		return fmt.Errorf("chart version %s is older than the installed %s\n\n"+
			"The chart owns its CRDs, so a downgrade deletes any CRD the older chart lacks, along with every "+
			"object of that kind. To undo an upgrade deliberately, use 'helm rollback'",
			version, state.ChartVersion)

	case chartOwnsOAuthSecret(state):
		return fmt.Errorf("the Tailscale operator release holds its OAuth credentials as Helm values, so upgrading "+
			"would write them back over the live %s secret\n\n"+
			"Run this instead, to move the credentials out of the release. %s "+
			"These stored values would be replaced: %s\n"+
			"  %s",
			OAuthSecretName, installReplacesValues, strings.Join(state.SetValues, ", "), install)

	case state.HasValue("operatorConfig.image.tag") || state.HasValue("operatorConfig.image.digest"):
		return fmt.Errorf("the Tailscale operator release pins its image (operatorConfig.image), so the operator "+
			"would not move to %[1]s\n\n"+
			"Clear the image override, including its repository, and upgrade in one step:\n"+
			"  helm upgrade %[2]s %[3]s --repo %[4]s \\\n"+
			"    --version %[1]s --reset-then-reuse-values --set operatorConfig.image=null --wait\n\n"+
			"To keep a private mirror, clear only the pin instead:\n"+
			"    --set operatorConfig.image.tag=null,operatorConfig.image.digest=null",
			version, release, OperatorChartName, TailscaleRepoURL)
	}
	return nil
}

// isDowngrade reports whether target is older than the installed chart. An
// installed version that cannot be parsed is not treated as newer.
func isDowngrade(installed, target string) bool {
	from, err := semver.NewVersion(installed)
	if err != nil {
		return false
	}
	to, err := semver.NewVersion(target)
	return err == nil && to.LessThan(from)
}

// chartOwnsOAuthSecret reports whether the chart renders the OAuth secret. It
// does so when given a client ID, unless an audience selects workload identity,
// which has no client secret.
func chartOwnsOAuthSecret(state *helm.ReleaseState) bool {
	if state.HasResource("Secret", OAuthSecretName) {
		return true
	}
	return state.HasValue("oauth.clientId") && !state.HasValue("oauth.audience")
}

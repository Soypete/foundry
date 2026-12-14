package component

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/catalystcommunity/foundry/v1/internal/helm"
	"github.com/urfave/cli/v3"
)

// UpgradeCommand upgrades an installed component in place.
var UpgradeCommand = &cli.Command{
	Name:      "upgrade",
	Usage:     "Upgrade an installed component to a specific version",
	ArgsUsage: "<name>",
	Description: `Upgrades a component that is already installed, keeping its current settings.

Only tailscale is supported. The upgrade moves the operator's Helm release and
does not apply stack.yaml. It refuses to run when the release holds the OAuth
credentials as Helm values or pins the operator image, and says how to fix it.

Examples:
  foundry component upgrade tailscale --version 1.106.5 --dry-run
  foundry component upgrade tailscale --version 1.106.5`,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  "version",
			Usage: "Exact version to upgrade to, such as 1.106.5 (required)",
		},
		&cli.BoolFlag{
			Name:    "dry-run",
			Usage:   "Print the manifest the upgrade would apply, without changing the cluster",
			Aliases: []string{"n"},
		},
	},
	Action: runUpgrade,
}

func runUpgrade(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() == 0 {
		return fmt.Errorf("component name required\n\nUsage: foundry component upgrade <name> --version <version>")
	}
	if name := cmd.Args().Get(0); name != "tailscale" {
		return fmt.Errorf("component %q cannot be upgraded with this command; only tailscale is supported", name)
	}
	version := cmd.String("version")
	if version == "" {
		return fmt.Errorf("--version is required")
	}

	kubeconfigBytes, err := readKubeconfig()
	if err != nil {
		return err
	}
	helmClient, err := helm.NewClient(kubeconfigBytes, tailscale.DefaultNamespace)
	if err != nil {
		return fmt.Errorf("failed to create helm client: %w", err)
	}
	defer helmClient.Close()

	upgrader, err := tailscale.NewUpgrader(helmClient)
	if err != nil {
		return fmt.Errorf("failed to create Tailscale upgrader: %w", err)
	}

	if cmd.Bool("dry-run") {
		return previewTailscaleUpgrade(ctx, os.Stdout, upgrader, version)
	}
	return upgradeTailscale(ctx, os.Stdout, upgrader, version)
}

// previewTailscaleUpgrade prints the manifest an upgrade would apply. The notes
// around it are YAML comments, so the output can be saved and diffed as is.
func previewTailscaleUpgrade(ctx context.Context, out io.Writer, upgrader *tailscale.Upgrader, version string) error {
	manifest, err := upgrader.Preview(ctx, version)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "# Tailscale operator %s would apply:\n", version)
	fmt.Fprintln(out, manifest)
	fmt.Fprintln(out, "# Dry run: nothing was changed.")
	return nil
}

// upgradeTailscale upgrades the operator release.
func upgradeTailscale(ctx context.Context, out io.Writer, upgrader *tailscale.Upgrader, version string) error {
	fmt.Fprintf(out, "Upgrading Tailscale operator to %s...\n", version)
	if err := upgrader.Upgrade(ctx, version); err != nil {
		return err
	}
	fmt.Fprintf(out, "✓ Tailscale operator upgraded to %s\n", version)
	fmt.Fprintln(out, "  Ingress proxies may still be restarting; check them with 'foundry component tailscale health'")
	fmt.Fprintf(out, "  If stack.yaml sets a tailscale version, change it to %s, or the next install will move the operator back\n", version)
	return nil
}

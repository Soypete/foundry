package cluster

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/catalystcommunity/foundry/v1/internal/apivip"
	"github.com/catalystcommunity/foundry/v1/internal/component/k3s"
	"github.com/catalystcommunity/foundry/v1/internal/component/openbao"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/urfave/cli/v3"
)

func apiVIPCommand() *cli.Command {
	return &cli.Command{
		Name:  "api-vip",
		Usage: "Put the running API servers behind a Tailscale Service",
		Description: "Creates the Tailscale Service if it is missing, offers it from every control plane\n" +
			"that runs K3s, and approves those devices. It does not touch K3s or stack.yaml.\n" +
			"Requires cluster.vip_provider: tailscale.",
		Flags: []cli.Flag{&cli.BoolFlag{Name: "dry-run", Usage: "Show the changes without making any"}},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			path, err := config.FindConfig(cmd.String("config"))
			if err != nil {
				return err
			}
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			if !cfg.Cluster.UsesTailscaleVIP() {
				return fmt.Errorf("cluster.vip_provider must be %s in %s; with kube-vip there is no Tailscale Service", config.VIPProviderTailscale, path)
			}
			store, err := clusterSecretStore(cfg)
			if err != nil {
				return err
			}
			dryRun := cmd.Bool("dry-run")
			vip, err := newTailscaleVIP(ctx, cfg, store, dryRun)
			if err != nil {
				return err
			}
			return vip.publishRunning(ctx, cfg, dryRun)
		},
	}
}

func clusterSecretStore(cfg *config.Config) (*openbao.Client, error) {
	address, err := cfg.GetPrimaryOpenBAOURL()
	if err != nil {
		return nil, fmt.Errorf("failed to get OpenBAO address: %w", err)
	}
	configDir, err := config.GetConfigDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get config directory: %w", err)
	}
	keys, err := openbao.LoadKeyMaterial(filepath.Join(configDir, "openbao-keys"), cfg.Cluster.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to load OpenBAO keys (has OpenBAO been initialized?): %w", err)
	}
	return openbao.NewClient(address, keys.RootToken), nil
}

// publishRunning puts every control plane that already runs K3s behind the
// Service. It leaves K3s and the stack file alone.
func (v *tailscaleVIP) publishRunning(ctx context.Context, cfg *config.Config, dryRun bool) error {
	nodes, closeAll, err := v.connectAll(cfg.GetClusterControlPlaneHosts())
	defer closeAll()
	if err != nil {
		return err
	}
	var running []apivip.Node
	for _, node := range nodes {
		active, err := k3s.IsK3sInstalled(node.Executor)
		if err != nil {
			return fmt.Errorf("check K3s on %s: %w", node.Hostname, err)
		}
		if !active {
			fmt.Printf("Skipping %s: K3s is not running there\n", node.Hostname)
			continue
		}
		running = append(running, node)
	}
	if len(running) == 0 {
		return fmt.Errorf("K3s is not running on any control plane; run 'foundry cluster init' instead")
	}

	if err := v.ensureEndpoint(ctx, cfg, running); err != nil {
		return err
	}
	for _, node := range running {
		if err := v.publisher.Offer(ctx, node); err != nil {
			return err
		}
	}
	if dryRun {
		fmt.Println("Dry run: nothing was changed")
		return nil
	}
	if err := v.waitReachable(ctx); err != nil {
		return err
	}
	fmt.Printf("\nAPI VIP:  %s\n", v.endpoint.Address)
	if v.endpoint.DNSName != "" {
		fmt.Printf("DNS name: %s\n", v.endpoint.DNSName)
	}
	if cfg.Cluster.VIP == "" {
		fmt.Printf("stack.yaml was not changed; the next cluster reconcile records cluster.vip: %s\n", v.endpoint.Address)
	}
	return nil
}

package k3s

import (
	"context"
	"fmt"

	"github.com/catalystcommunity/foundry/v1/internal/config"
)

const serverUnitPath = "/etc/systemd/system/k3s.service"

// usesTailscaleVIP reports whether a Tailscale Service provides the VIP. The
// VIP is then never on a node interface, so K3s needs no kube-vip, no VIP
// interface isolation and no VIP handoff before a restart.
func (c *Config) usesTailscaleVIP() bool {
	return c.VIPProvider != nil && *c.VIPProvider == config.VIPProviderTailscale
}

// validateVIP checks the VIP against the ranges its provider can use. A
// Tailscale Service address is always in the CGNAT range.
func (c *Config) validateVIP() error {
	allowCGNAT := c.usesTailscaleVIP() || (c.AllowCGNATVIP != nil && *c.AllowCGNATVIP)
	if err := ValidateVIP(c.VIP, allowCGNAT); err != nil {
		return fmt.Errorf("VIP validation failed: %w", err)
	}
	return nil
}

// reconcileServerNetwork prepares an installed server for its VIP provider
// before anything else on it changes.
func reconcileServerNetwork(ctx context.Context, executor SSHExecutor, cfg *Config) error {
	if cfg.usesTailscaleVIP() {
		return RequireNoKubeVIP(executor)
	}
	return reconcileVIPNetwork(ctx, executor, cfg, DefaultRetryConfig())
}

// RequireNoKubeVIP stops a cluster that still runs kube-vip from being
// reconciled for the Tailscale provider. It passes when K3s is not running on
// the server, and changes nothing. Restarting K3s without the VIP handoff
// while kube-vip is running can move Flannel onto the VIP.
func RequireNoKubeVIP(executor SSHExecutor) error {
	installed, err := IsK3sInstalled(executor)
	if err != nil || !installed {
		return err
	}
	found, err := restartExec(executor, localRestartKubectl+" -n kube-system get daemonset kube-vip --ignore-not-found -o name")
	if err != nil {
		return fmt.Errorf("check for kube-vip: %w", err)
	}
	if found != "" {
		return fmt.Errorf("vip_provider is %s, but kube-vip still runs in this cluster; Foundry does not convert a kube-vip cluster. Remove the kube-vip DaemonSet first, or set vip_provider to %s",
			config.VIPProviderTailscale, config.VIPProviderKubeVIP)
	}
	return nil
}

// restartServer runs a command that restarts K3s on an installed server.
func restartServer(ctx context.Context, executor SSHExecutor, cfg *Config, command string) error {
	if !cfg.usesTailscaleVIP() {
		return withVIPSafeRestart(ctx, executor, cfg, command)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := restartExec(executor, command); err != nil {
		return fmt.Errorf("K3s restart or upgrade failed: %w", err)
	}
	return waitForK3sReady(executor, DefaultRetryConfig())
}

// ensureVIPInCertificate reinstalls the running K3s version with the VIP in its
// flags when an installed server was set up without it. It looks only for the
// address, which is what nodes join through; a MagicDNS name that changes later
// is added by the next K3s upgrade. Only the command line
// works: K3s ignores tls-san from a config file when the flag is present too.
func ensureVIPInCertificate(ctx context.Context, executor SSHExecutor, cfg *Config) error {
	if !cfg.usesTailscaleVIP() {
		return nil
	}
	// grep -q, so that the tokens in the unit never leave the node.
	result, err := executor.Exec(fmt.Sprintf("sudo grep -qwF -- %s %s", shellQuote(cfg.VIP), serverUnitPath))
	if err != nil {
		return fmt.Errorf("check the K3s certificate names: %w", err)
	}
	switch result.ExitCode {
	case 0:
		return nil
	case 1:
	default:
		return fmt.Errorf("cannot read %s to check the K3s certificate names (exit %d)", serverUnitPath, result.ExitCode)
	}
	installed, err := GetInstalledVersion(executor)
	if err != nil {
		return err
	}
	fmt.Println("   Adding the VIP to the API server certificate (restarts K3s)...")
	sameVersion := *cfg
	sameVersion.Version = installed
	return restartServer(ctx, executor, cfg, GenerateK3sInstallCommand(&sameVersion))
}

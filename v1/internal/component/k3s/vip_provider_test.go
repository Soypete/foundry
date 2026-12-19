package k3s

import (
	"context"
	"strings"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverNode records commands and behaves like a healthy server.
type serverNode struct {
	commands  []string
	installed bool
	overrides map[string]*ssh.ExecResult // by command substring
}

func (n *serverNode) Exec(command string) (*ssh.ExecResult, error) {
	n.commands = append(n.commands, command)
	for part, result := range n.overrides {
		if strings.Contains(command, part) {
			return result, nil
		}
	}
	switch {
	case strings.Contains(command, "cgroup.controllers"):
		return &ssh.ExecResult{Stdout: "ok"}, nil
	case strings.Contains(command, "is-active k3s ") && n.installed:
		return &ssh.ExecResult{Stdout: "active"}, nil
	case command == "k3s --version":
		return &ssh.ExecResult{Stdout: "k3s version v1.33.1+k3s1"}, nil
	case command == "hostname":
		return &ssh.ExecResult{Stdout: "cp2"}, nil
	case strings.Contains(command, "jsonpath"):
		return &ssh.ExecResult{Stdout: "true"}, nil
	case strings.Contains(command, "ip addr show"):
		return &ssh.ExecResult{Stdout: "192.168.1.100"}, nil
	}
	return &ssh.ExecResult{}, nil
}

func (n *serverNode) ran(part string) []string {
	var matches []string
	for _, command := range n.commands {
		if strings.Contains(command, part) {
			matches = append(matches, command)
		}
	}
	return matches
}

// assertNoVIPOnNode checks that nothing put a VIP, or an address choice, on the
// node. Reading whether kube-vip exists is allowed.
func assertNoVIPOnNode(t *testing.T, node *serverNode) {
	t.Helper()
	for _, command := range node.commands {
		if strings.Contains(command, "get daemonset kube-vip --ignore-not-found -o name") {
			continue
		}
		for _, forbidden := range []string{
			"kube-vip", VIPInterfaceName, "kubectl apply", "node-ip", "advertise-address",
			"flannel-iface", "ip addr", "ip route", isolationConfigPath,
		} {
			assert.NotContains(t, command, forbidden)
		}
	}
}

func tailscaleConfig() *Config {
	provider := "tailscale"
	return &Config{
		VIP: "100.64.0.50", VIPProvider: &provider, ClusterInit: true, ClusterToken: "cluster", AgentToken: "agent",
		TLSSANs: []string{"k8s-api.example.ts.net"}, Version: "v1.33.1+k3s1",
	}
}

func TestTailscaleVIPInstallSkipsKubeVIP(t *testing.T) {
	node := &serverNode{}
	require.NoError(t, InstallControlPlane(context.Background(), node, tailscaleConfig()))
	assertNoVIPOnNode(t, node)
	install := node.ran("get.k3s.io")
	require.Len(t, install, 1)
	assert.Contains(t, install[0], "--tls-san 100.64.0.50")
	assert.Contains(t, install[0], "--tls-san k8s-api.example.ts.net")
}

func TestTailscaleVIPReconcileSkipsKubeVIP(t *testing.T) {
	for name, reconcile := range map[string]func(*serverNode, *Config) error{
		"first": func(n *serverNode, c *Config) error { return InstallControlPlane(context.Background(), n, c) },
		"joined": func(n *serverNode, c *Config) error {
			return JoinControlPlane(context.Background(), n, "https://100.64.0.50:6443", &Tokens{ClusterToken: "cluster", AgentToken: "agent"}, c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			node := &serverNode{installed: true}
			cfg := tailscaleConfig()
			require.NoError(t, reconcile(node, cfg))
			assertNoVIPOnNode(t, node)
			assert.Empty(t, node.ran("get.k3s.io"), "the certificate already covers the VIP")
			assert.Empty(t, node.ran("systemctl restart"))

			// A config change restarts K3s without the kube-vip handoff.
			cfg.RegistryConfig = "mirrors: {}"
			require.NoError(t, reconcile(node, cfg))
			assertNoVIPOnNode(t, node)
			assert.Equal(t, []string{"sudo systemctl restart k3s"}, node.ran("systemctl restart"))
		})
	}
}

func TestTailscaleVIPAddsMissingCertificateName(t *testing.T) {
	node := &serverNode{installed: true, overrides: map[string]*ssh.ExecResult{"grep -qwF": {ExitCode: 1}}}
	cfg := tailscaleConfig()
	cfg.Version = ""
	require.NoError(t, InstallControlPlane(context.Background(), node, cfg))
	install := node.ran("get.k3s.io")
	require.Len(t, install, 1)
	assert.Contains(t, install[0], "INSTALL_K3S_VERSION=v1.33.1+k3s1 ", "adding a name must not upgrade K3s")
	assert.Contains(t, install[0], "--tls-san 100.64.0.50")
	assertNoVIPOnNode(t, node)

	node.overrides["grep -qwF"] = &ssh.ExecResult{ExitCode: 2}
	require.ErrorContains(t, InstallControlPlane(context.Background(), node, cfg), "cannot read")
}

func TestTailscaleVIPRefusesRunningKubeVIP(t *testing.T) {
	node := &serverNode{installed: true, overrides: map[string]*ssh.ExecResult{
		"get daemonset kube-vip": {Stdout: "daemonset.apps/kube-vip"},
	}}
	cfg := tailscaleConfig()
	cfg.RegistryConfig = "mirrors: {}"
	require.ErrorContains(t, InstallControlPlane(context.Background(), node, cfg), "kube-vip still runs")
	assert.Empty(t, node.ran("restart"))
	assert.Empty(t, node.ran("registries.yaml"))
}

func TestKubeVIPStaysTheDefault(t *testing.T) {
	explicit := "kube-vip"
	for _, provider := range []*string{nil, &explicit} {
		node := &serverNode{}
		cfg := &Config{VIP: "192.168.1.100", VIPProvider: provider, Interface: "eth0", ClusterInit: true}
		require.NoError(t, InstallControlPlane(context.Background(), node, cfg))
		applied := node.ran("kubectl apply")
		require.Len(t, applied, 1)
		assert.Contains(t, applied[0], "kube-vip")
		assert.Contains(t, applied[0], VIPInterfaceName)
		assert.Empty(t, node.ran("grep -qwF"))

		// A CGNAT address still needs the opt-in.
		cfg.VIP = "100.64.0.50"
		require.ErrorContains(t, cfg.Validate(), "allow_cgnat_vip")
	}
}

package apivip

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/catalystcommunity/foundry/v1/internal/ssh"
)

const (
	apiPort = "tcp:6443"
	// apiTarget is the loopback address of the API server on the same node.
	apiTarget = "tcp://127.0.0.1:6443"

	statusCommand = "tailscale status --json --peers=false"
	// serveConfigCommand prints nothing on a host without Tailscale, which
	// therefore offers nothing.
	serveConfigCommand = "command -v tailscale >/dev/null 2>&1 || exit 0; sudo tailscale serve get-config --all"
)

// Executor runs a command on a cluster host.
type Executor interface {
	Exec(command string) (*ssh.ExecResult, error)
}

// Node is a cluster host that can offer the API.
type Node struct {
	Hostname string
	Executor Executor
}

// nodeIdentity is what tailscaled on a node says about that node.
type nodeIdentity struct {
	addresses []netip.Addr
	dnsSuffix string
}

// inspectNode reads a node's tailnet identity and fails when the node cannot
// host a Tailscale Service. It changes nothing.
func inspectNode(node Node) (nodeIdentity, error) {
	result, err := run(node, "command -v tailscale")
	if err != nil {
		return nodeIdentity{}, err
	}
	if result.ExitCode != 0 {
		return nodeIdentity{}, fmt.Errorf("Tailscale is not installed on %s; install it, join the node to your tailnet with a tag, and retry", node.Hostname)
	}

	result, err = run(node, statusCommand)
	if err != nil {
		return nodeIdentity{}, err
	}
	notRunning := fmt.Errorf("Tailscale is not running on %s; start it with 'sudo systemctl enable --now tailscaled' and 'sudo tailscale up', then retry", node.Hostname)
	if result.ExitCode != 0 {
		return nodeIdentity{}, notRunning
	}
	var status struct {
		BackendState   string
		MagicDNSSuffix string
		Self           struct {
			TailscaleIPs []netip.Addr
			Tags         []string
		}
	}
	if err := json.Unmarshal([]byte(result.Stdout), &status); err != nil {
		return nodeIdentity{}, fmt.Errorf("cannot read the Tailscale status of %s", node.Hostname)
	}
	if status.BackendState != "Running" || len(status.Self.TailscaleIPs) == 0 {
		return nodeIdentity{}, notRunning
	}
	if len(status.Self.Tags) == 0 {
		return nodeIdentity{}, fmt.Errorf("%s is not a tagged device, and only tagged devices can host a Tailscale Service; add a tag to it in the Tailscale admin console or with 'sudo tailscale up --advertise-tags=tag:<name>', then retry", node.Hostname)
	}
	return nodeIdentity{addresses: status.Self.TailscaleIPs, dnsSuffix: strings.Trim(status.MagicDNSSuffix, ".")}, nil
}

// isOffered reports whether the node serves serviceName with Foundry's
// configuration. It fails when the node serves something else under that name,
// because that configuration is not Foundry's to change.
func isOffered(node Node, serviceName string) (bool, error) {
	entry, err := readServeEntry(node, serviceName)
	if err != nil || entry == nil {
		return false, err
	}
	if len(entry.Endpoints) != 1 || entry.Endpoints[apiPort] != apiTarget {
		return false, fmt.Errorf("%s already serves %s with a different configuration; Foundry needs only %s to %s. If nothing else uses it, run 'sudo tailscale serve clear %s' on the node and retry", node.Hostname, serviceName, apiPort, apiTarget, serviceName)
	}
	// A drained host keeps its configuration but takes no traffic.
	return entry.Advertised == nil || *entry.Advertised, nil
}

type serveEntry struct {
	Endpoints  map[string]string `json:"endpoints"`
	Advertised *bool             `json:"advertised"`
}

// readServeEntry returns the node's configuration for serviceName, or nil.
func readServeEntry(node Node, serviceName string) (*serveEntry, error) {
	result, err := runChecked(node, serveConfigCommand)
	if err != nil {
		return nil, fmt.Errorf("read the Tailscale serve configuration: %w", err)
	}
	if strings.TrimSpace(result.Stdout) == "" {
		return nil, nil
	}
	var current struct {
		Services map[string]*serveEntry `json:"services"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &current); err != nil {
		return nil, fmt.Errorf("cannot read the Tailscale serve configuration of %s", node.Hostname)
	}
	return current.Services[serviceName], nil
}

// startServing adds the Service to the node's serve configuration and leaves
// everything else the node serves alone.
func startServing(node Node, serviceName string) error {
	_, err := runChecked(node, fmt.Sprintf("sudo tailscale serve --service=%s --tcp=6443 %s", serviceName, apiTarget))
	return err
}

// stopServing removes only serviceName. 'tailscale serve reset' would also
// remove whatever else the node serves, so it must never be used here.
func stopServing(node Node, serviceName string) error {
	_, err := runChecked(node, "sudo tailscale serve clear "+serviceName)
	return err
}

func run(node Node, command string) (*ssh.ExecResult, error) {
	result, err := node.Executor.Exec(command)
	if err != nil {
		return nil, fmt.Errorf("run a command on %s: %w", node.Hostname, err)
	}
	if result == nil {
		return nil, errors.New("a command on " + node.Hostname + " returned no result")
	}
	return result, nil
}

func runChecked(node Node, command string) (*ssh.ExecResult, error) {
	result, err := run(node, command)
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("command failed on %s (exit %d): %s", node.Hostname, result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return result, nil
}

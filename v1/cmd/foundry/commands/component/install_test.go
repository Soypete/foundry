package component

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	clustercommands "github.com/catalystcommunity/foundry/v1/cmd/foundry/commands/cluster"
	"github.com/catalystcommunity/foundry/v1/cmd/foundry/registry"
	"github.com/catalystcommunity/foundry/v1/internal/component"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/catalystcommunity/foundry/v1/internal/host"
	"github.com/catalystcommunity/foundry/v1/internal/setup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestInstallCommand_DryRun(t *testing.T) {
	// Create a temporary directory for test isolation
	tmpDir := t.TempDir()

	// Set HOME environment variable to use temp directory
	// This ensures no real config file interferes with the test
	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", oldHome)

	// Create a fresh registry for testing
	testRegistry := component.NewRegistry()

	// Temporarily replace the default registry
	oldRegistry := component.DefaultRegistry
	component.DefaultRegistry = testRegistry
	defer func() { component.DefaultRegistry = oldRegistry }()

	// Initialize component registry
	err := registry.InitComponents()
	require.NoError(t, err)

	// Initialize host registry (needed for install command)
	err = registry.InitHostRegistry()
	require.NoError(t, err)

	tests := []struct {
		name          string
		args          []string
		expectError   bool
		expectOutput  []string
		errorContains string
	}{
		{
			name:          "no arguments",
			args:          []string{"test", "install"},
			expectError:   true,
			errorContains: "component name required",
		},
		{
			name:          "non-existent component",
			args:          []string{"test", "install", "nonexistent"},
			expectError:   true,
			errorContains: "not found",
		},
		{
			name:          "dry-run openbao (requires config)",
			args:          []string{"test", "install", "openbao", "--dry-run"},
			expectError:   true, // Will fail without stack config
			errorContains: "config file not found",
		},
		{
			name:          "dry-run with version (requires config)",
			args:          []string{"test", "install", "openbao", "--dry-run", "--version", "2.0.0"},
			expectError:   true, // Will fail without stack config
			errorContains: "config file not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Capture stdout
			oldStdout := os.Stdout
			r, w, _ := os.Pipe()
			os.Stdout = w

			// Create CLI command
			cmd := &cli.Command{
				Commands: []*cli.Command{
					InstallCommand,
				},
			}

			// Run the install command
			err := cmd.Run(context.Background(), tt.args)

			// Restore stdout and read captured output
			w.Close()
			os.Stdout = oldStdout
			var buf bytes.Buffer
			io.Copy(&buf, r)
			output := buf.String()

			// Check error expectation
			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}

			// Check output contains expected strings
			for _, expected := range tt.expectOutput {
				assert.Contains(t, output, expected)
			}
		})
	}
}

func TestApplyConfiguredComponentValues(t *testing.T) {
	pinnedVersion := "4.0.401"
	stackConfig := &config.Config{
		Components: config.ComponentMap{
			"seaweedfs": {
				Version: &pinnedVersion,
				Config: map[string]any{
					"access_key": "configured-key",
					"buckets":    []any{"loki", "velero"},
				},
			},
		},
	}
	runtimeConfig := component.ComponentConfig{"access_key": "command-key"}

	applyConfiguredComponentValues(stackConfig, "seaweedfs", runtimeConfig)

	assert.Equal(t, "command-key", runtimeConfig["access_key"])
	assert.Equal(t, []any{"loki", "velero"}, runtimeConfig["buckets"])
	assert.Equal(t, pinnedVersion, runtimeConfig["version"])
}

func TestApplyClusterRuntimeValuesForContour(t *testing.T) {
	stackConfig := &config.Config{
		Cluster: config.ClusterConfig{
			VIP:           "192.168.1.100",
			PrimaryDomain: "example.test",
		},
	}
	runtimeConfig := component.ComponentConfig{}

	applyClusterRuntimeValues(stackConfig, "contour", runtimeConfig)

	assert.Equal(t, "192.168.1.100", runtimeConfig["cluster_vip"])
	assert.Equal(t, "example.test", runtimeConfig["gateway_domain"])
}

func TestApplyClusterRuntimeValuesDoesNotSetGatewayDomainForOtherComponents(t *testing.T) {
	stackConfig := &config.Config{
		Cluster: config.ClusterConfig{
			VIP:           "192.168.1.100",
			PrimaryDomain: "example.test",
		},
	}
	runtimeConfig := component.ComponentConfig{}

	applyClusterRuntimeValues(stackConfig, "grafana", runtimeConfig)

	assert.Equal(t, "192.168.1.100", runtimeConfig["cluster_vip"])
	assert.NotContains(t, runtimeConfig, "gateway_domain")
}

func TestInstallCommand_DependencyCheck(t *testing.T) {
	// Create a temporary directory for the test config
	tmpDir := t.TempDir()

	// Set HOME environment variable to use temp directory
	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", oldHome)

	// Create .foundry directory
	foundryDir := filepath.Join(tmpDir, ".foundry")
	err := os.MkdirAll(foundryDir, 0755)
	require.NoError(t, err)

	// Create a minimal stack config
	configPath := filepath.Join(foundryDir, "stack.yaml")
	configContent := `cluster:
  name: test-cluster
  domain: test.local
  vip: 192.168.1.100
network:
  gateway: 192.168.1.1
  netmask: 255.255.255.0
hosts:
  - hostname: test-host
    address: 192.168.1.10
    port: 22
    user: root
    roles:
      - openbao
      - dns
      - zot
dns:
  backend: gsqlite3
  api_key: test-api-key
  infrastructure_zones:
    - name: infra.local
  kubernetes_zones:
    - name: k8s.local
components:
  openbao: {}
  dns: {}
  zot: {}
`
	err = os.WriteFile(configPath, []byte(configContent), 0644)
	require.NoError(t, err)

	// Create a fresh registry for testing
	testRegistry := component.NewRegistry()

	// Temporarily replace the default registry
	oldRegistry := component.DefaultRegistry
	component.DefaultRegistry = testRegistry
	defer func() { component.DefaultRegistry = oldRegistry }()

	// Initialize component registry
	err = registry.InitComponents()
	require.NoError(t, err)

	// Capture stdout
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	// Create CLI command
	cmd := &cli.Command{
		Commands: []*cli.Command{
			InstallCommand,
		},
	}

	// Try to install k3s with --dry-run (should show dependencies)
	err = cmd.Run(context.Background(), []string{"test", "install", "k3s", "--dry-run"})

	// Restore stdout and read captured output
	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	io.Copy(&buf, r)
	output := buf.String()

	// K3s depends on openbao, dns, and zot
	// Since they're not installed, the command should fail
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not installed")
	// Check that dependencies are shown in output
	assert.Contains(t, output, "depends on")
}

func TestInstallCommand_K3sDryRun(t *testing.T) {
	tmpDir := t.TempDir()

	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", oldHome)

	foundryDir := filepath.Join(tmpDir, ".foundry")
	err := os.MkdirAll(foundryDir, 0755)
	require.NoError(t, err)

	configPath := filepath.Join(foundryDir, "stack.yaml")
	configContent := `cluster:
  name: test-cluster
  primary_domain: test.local
  vip: 192.168.1.100
network:
  gateway: 192.168.1.1
  netmask: 255.255.255.0
hosts:
  - hostname: test-cp
    address: 192.168.1.10
    port: 22
    user: root
    roles:
      - cluster-control-plane
      - openbao
      - dns
      - zot
  - hostname: test-worker
    address: 192.168.1.11
    port: 22
    user: root
    roles:
      - cluster-worker
dns:
  backend: gsqlite3
  api_key: test-api-key
  infrastructure_zones:
    - name: infra.local
  kubernetes_zones:
    - name: k8s.local
components:
  openbao:
    installed: true
  dns:
    installed: true
  zot:
    installed: true
  k3s:
    installed: true
setup_state:
  openbao_installed: true
  dns_installed: true
  zot_installed: true
  k8s_installed: true
`
	err = os.WriteFile(configPath, []byte(configContent), 0644)
	require.NoError(t, err)

	testRegistry := component.NewRegistry()
	oldRegistry := component.DefaultRegistry
	component.DefaultRegistry = testRegistry
	defer func() { component.DefaultRegistry = oldRegistry }()

	err = registry.InitComponents()
	require.NoError(t, err)

	tests := []struct {
		name         string
		args         []string
		expectOutput []string
	}{
		{
			name:         "k3s dry-run single node",
			args:         []string{"test", "--config", configPath, "install", "k3s", "--dry-run"},
			expectOutput: []string{"Would reconcile the K3s cluster on every node", "test-cp", "test-worker"},
		},
		{
			name:         "k3s dry-run all nodes",
			args:         []string{"test", "--config", configPath, "install", "k3s", "--dry-run", "--all-nodes"},
			expectOutput: []string{"--all-nodes is no longer needed", "test-cp", "test-worker"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldStdout := os.Stdout
			r, w, _ := os.Pipe()
			os.Stdout = w

			cmd := &cli.Command{
				Name: "test",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "config",
						Aliases: []string{"c"},
						Usage:   "path to config file",
					},
				},
				Commands: []*cli.Command{
					InstallCommand,
				},
			}

			err := cmd.Run(context.Background(), tt.args)

			w.Close()
			os.Stdout = oldStdout
			var buf bytes.Buffer
			io.Copy(&buf, r)
			output := buf.String()

			assert.NoError(t, err)
			for _, expected := range tt.expectOutput {
				assert.Contains(t, output, expected, "expected output to contain: %s", expected)
			}
		})
	}
}

func TestInstallCommand_K3sAllNodesFlag(t *testing.T) {
	tmpDir := t.TempDir()

	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", oldHome)

	foundryDir := filepath.Join(tmpDir, ".foundry")
	err := os.MkdirAll(foundryDir, 0755)
	require.NoError(t, err)

	configPath := filepath.Join(foundryDir, "stack.yaml")
	configContent := `cluster:
  name: test-cluster
  primary_domain: test.local
  vip: 192.168.1.100
hosts:
  - hostname: cp1
    address: 192.168.1.10
    port: 22
    user: root
    roles:
      - cluster-control-plane
      - openbao
      - dns
      - zot
  - hostname: worker1
    address: 192.168.1.11
    port: 22
    user: root
    roles:
      - cluster-worker
  - hostname: worker2
    address: 192.168.1.12
    port: 22
    user: root
    roles:
      - cluster-worker
dns:
  backend: gsqlite3
  api_key: test-api-key
components:
  openbao:
    installed: true
  dns:
    installed: true
  zot:
    installed: true
  k3s:
    installed: true
setup_state:
  openbao_installed: true
  dns_installed: true
  zot_installed: true
  k8s_installed: true
`
	err = os.WriteFile(configPath, []byte(configContent), 0644)
	require.NoError(t, err)

	testRegistry := component.NewRegistry()
	oldRegistry := component.DefaultRegistry
	component.DefaultRegistry = testRegistry
	defer func() { component.DefaultRegistry = oldRegistry }()

	err = registry.InitComponents()
	require.NoError(t, err)

	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := &cli.Command{
		Name: "test",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Aliases: []string{"c"},
				Usage:   "path to config file",
			},
		},
		Commands: []*cli.Command{
			InstallCommand,
		},
	}

	err = cmd.Run(context.Background(), []string{"test", "--config", configPath, "install", "k3s", "--dry-run", "--all-nodes"})

	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	io.Copy(&buf, r)
	output := buf.String()

	assert.NoError(t, err)
	assert.Contains(t, output, "--all-nodes is no longer needed")
	assert.Contains(t, output, "cp1")
	assert.Contains(t, output, "worker1")
	assert.Contains(t, output, "worker2")
}

// recordingReconciler stands in for the cluster reconcile path.
type recordingReconciler struct {
	calls int
	err   error
}

func (r *recordingReconciler) reconcile(_ context.Context, _ *config.Config, options clustercommands.ReconcileOptions) error {
	r.calls++
	if options.Upgrade {
		return fmt.Errorf("component install must not request an upgrade")
	}
	return r.err
}

func k3sTestConfig() *config.Config {
	return &config.Config{
		Cluster: config.ClusterConfig{Name: "test", PrimaryDomain: "example.com", VIP: "192.168.1.100"},
		Hosts: []*host.Host{
			{Hostname: "cp1", Address: "192.168.1.10", Roles: []string{host.RoleClusterControlPlane}},
			{Hostname: "worker1", Address: "192.168.1.11", Roles: []string{host.RoleClusterWorker}},
		},
	}
}

func TestInstallK3sComponent_DelegatesToClusterReconcile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r := &recordingReconciler{}
	// The kubeconfig endpoint step has no OpenBAO here; it only warns.
	require.NoError(t, installK3sComponent(context.Background(), k3sTestConfig(), "stack.yaml", r.reconcile, false))
	assert.Equal(t, 1, r.calls)
}

func TestInstallK3sComponent_DryRunDoesNotReconcile(t *testing.T) {
	r := &recordingReconciler{}
	require.NoError(t, installK3sComponent(context.Background(), k3sTestConfig(), "stack.yaml", r.reconcile, true))
	assert.Equal(t, 0, r.calls)
}

func TestInstallK3sComponent_ReconcileErrorIsReturned(t *testing.T) {
	r := &recordingReconciler{err: fmt.Errorf("network preflight failed")}
	err := installK3sComponent(context.Background(), k3sTestConfig(), "stack.yaml", r.reconcile, false)
	require.ErrorContains(t, err, "network preflight failed")
}

func TestInstallK3sComponent_NoClusterHosts(t *testing.T) {
	r := &recordingReconciler{}
	cfg := k3sTestConfig()
	cfg.Hosts = nil
	require.ErrorContains(t, installK3sComponent(context.Background(), cfg, "stack.yaml", r.reconcile, false), "no cluster hosts")
	assert.Equal(t, 0, r.calls)
}

func TestInstallK3sComponent_NoControlPlane(t *testing.T) {
	r := &recordingReconciler{}
	cfg := k3sTestConfig()
	cfg.Hosts = cfg.Hosts[1:]
	require.ErrorContains(t, installK3sComponent(context.Background(), cfg, "stack.yaml", r.reconcile, false), "no control plane")
	assert.Equal(t, 0, r.calls)
}

func TestTailscaleVIPIsNotPassedAsClusterVIP(t *testing.T) {
	cfg := k3sTestConfig()
	provider := config.VIPProviderTailscale
	cfg.Cluster.VIPProvider, cfg.Cluster.VIP = &provider, "100.64.0.50"
	runtimeConfig := component.ComponentConfig{}
	applyClusterRuntimeValues(cfg, "contour", runtimeConfig)
	assert.NotContains(t, runtimeConfig, "cluster_vip")
	assert.Equal(t, "example.com", runtimeConfig["gateway_domain"])

	// No DNS record is attempted: there is no DNS host, so one would fail.
	cfg.Network = &config.NetworkConfig{}
	cfg.SetupState = &setup.SetupState{DNSInstalled: true}
	require.NoError(t, handleDNSRegistration(context.Background(), "k3s", cfg))
}

func TestInstallK3sComponent_PassesConfigPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var got string
	reconcile := func(_ context.Context, _ *config.Config, options clustercommands.ReconcileOptions) error {
		got = options.ConfigPath
		return nil
	}
	require.NoError(t, installK3sComponent(context.Background(), k3sTestConfig(), "stack.yaml", reconcile, false))
	assert.Equal(t, "stack.yaml", got)
}

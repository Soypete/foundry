package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/apivip"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/catalystcommunity/foundry/v1/internal/host"
	"github.com/catalystcommunity/foundry/v1/internal/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

const testTailVIP = "100.64.0.50"

// vipRecorder stands in for the tailnet and the hosts, and logs every step in
// the order it happens.
type vipRecorder struct {
	events     []string
	running    map[string]bool // hosts on which K3s is active
	offering   map[string]bool
	kubeVIP    bool
	unreadable map[string]bool
	fail       map[string]error // by event
}

func (r *vipRecorder) log(event string) error {
	r.events = append(r.events, event)
	return r.fail[event]
}

func (r *vipRecorder) Inspect(_ context.Context, nodes ...apivip.Node) error {
	var names []string
	for _, node := range nodes {
		names = append(names, node.Hostname)
	}
	return r.log("inspect " + strings.Join(names, ","))
}

func (r *vipRecorder) EnsureService(_ context.Context, configured string) (apivip.Endpoint, error) {
	return apivip.Endpoint{Address: testTailVIP, DNSName: "k8s-api.example.ts.net"}, r.log("ensure service")
}

func (r *vipRecorder) Offer(_ context.Context, node apivip.Node) error {
	return r.log("offer " + node.Hostname)
}

func (r *vipRecorder) WaitReachable(context.Context, string) (bool, error) {
	return true, r.log("wait")
}

func (r *vipRecorder) WaitReachableFrom(_ context.Context, node apivip.Node, address string) error {
	return r.log("wait from " + node.Hostname + " for " + address)
}

// fakeHost answers the few commands the sequencing itself runs.
type fakeHost struct {
	recorder *vipRecorder
	name     string
}

func (h *fakeHost) Close() error { return nil }

func (h *fakeHost) Exec(command string) (*ssh.ExecResult, error) {
	switch {
	case strings.HasPrefix(command, "systemctl is-active"):
		if h.recorder.running[h.name] {
			return &ssh.ExecResult{Stdout: "active"}, nil
		}
		return &ssh.ExecResult{ExitCode: 3}, nil
	case strings.Contains(command, "get daemonset kube-vip"):
		if h.recorder.kubeVIP {
			return &ssh.ExecResult{Stdout: "daemonset.apps/kube-vip"}, nil
		}
		return &ssh.ExecResult{}, nil
	case strings.Contains(command, "serve get-config"):
		if h.recorder.offering[h.name] {
			return &ssh.ExecResult{Stdout: `{"services":{"svc:k8s-api":{"endpoints":{"tcp:6443":"tcp://127.0.0.1:6443"}}}}`}, nil
		}
		return &ssh.ExecResult{}, nil
	case command == "sudo tailscale serve clear svc:k8s-api":
		return &ssh.ExecResult{}, h.recorder.log("withdraw " + h.name)
	}
	return nil, errors.New("unexpected command: " + command)
}

func (r *vipRecorder) connect(hostname string) (nodeConnection, error) {
	if r.unreadable[hostname] {
		return nil, errors.New("no route to host")
	}
	return &fakeHost{recorder: r, name: hostname}, nil
}

func newTestVIP() (*vipRecorder, *tailscaleVIP) {
	r := &vipRecorder{running: map[string]bool{}, offering: map[string]bool{}, unreadable: map[string]bool{}, fail: map[string]error{}}
	return r, &tailscaleVIP{
		publisher: r, serviceName: "k8s-api", connect: r.connect,
		endpoint: apivip.Endpoint{Address: testTailVIP, DNSName: "k8s-api.example.ts.net"},
	}
}

func tailscaleClusterConfig(controlPlanes ...string) *config.Config {
	provider := config.VIPProviderTailscale
	cfg := &config.Config{
		Cluster:    config.ClusterConfig{Name: "example", PrimaryDomain: "example.com", VIPProvider: &provider},
		Components: config.ComponentMap{"k3s": {}},
	}
	for i, name := range controlPlanes {
		cfg.Hosts = append(cfg.Hosts, &host.Host{
			Hostname: name, Address: "192.168.1.1" + string(rune('0'+i)), Port: 22, User: "root",
			Roles: []string{host.RoleClusterControlPlane},
		})
	}
	return cfg
}

func writeStackFile(t *testing.T, cfg *config.Config) string {
	path := filepath.Join(t.TempDir(), "stack.yaml")
	require.NoError(t, config.Save(cfg, path))
	return path
}

func TestTailscaleVIPPrepareRecordsAddress(t *testing.T) {
	r, vip := newTestVIP()
	cfg := tailscaleClusterConfig("cp1", "cp2")
	path := writeStackFile(t, cfg)

	require.NoError(t, vip.prepare(context.Background(), cfg, path, cfg.Hosts))
	assert.Equal(t, []string{"inspect cp1,cp2", "ensure service"}, r.events, "every node is checked before the first change")
	assert.Equal(t, testTailVIP, cfg.Cluster.VIP)
	assert.Equal(t, []string{"k8s-api.example.ts.net"}, vip.certificateNames())
	saved, err := config.Load(path)
	require.NoError(t, err)
	assert.Equal(t, testTailVIP, saved.Cluster.VIP)
	assert.Nil(t, saved.Cluster.AllowCGNATVIP)
}

func TestTailscaleVIPPrepareErrors(t *testing.T) {
	ctx := context.Background()
	r, vip := newTestVIP()
	cfg := tailscaleClusterConfig("cp1", "cp2")
	path := writeStackFile(t, cfg)

	require.ErrorContains(t, vip.prepare(ctx, cfg, "", cfg.Hosts), "no stack file")
	r.unreadable["cp2"] = true
	require.ErrorContains(t, vip.prepare(ctx, cfg, path, cfg.Hosts), "connect to cp2")
	assert.Empty(t, r.events)

	r.unreadable["cp2"] = false
	r.running["cp1"], r.kubeVIP = true, true
	require.ErrorContains(t, vip.prepare(ctx, cfg, path, cfg.Hosts), "kube-vip still runs")
	assert.Empty(t, r.events, "the refusal comes before the Service is created")

	r.kubeVIP = false
	r.fail["inspect cp1,cp2"] = errors.New("untagged")
	require.ErrorContains(t, vip.prepare(ctx, cfg, path, cfg.Hosts), "untagged")
	assert.NotContains(t, r.events, "ensure service")
	assert.Empty(t, cfg.Cluster.VIP)
}

func TestControlPlaneOffersOnlyAfterJoining(t *testing.T) {
	r, vip := newTestVIP()
	r.offering["cp2"] = true // left over from an earlier installation
	conn, _ := r.connect("cp2")
	require.NoError(t, vip.joinControlPlane(context.Background(), "cp2", conn, func() error { return r.log("join cp2") }))
	assert.Equal(t, []string{"withdraw cp2", "wait from cp2 for " + testTailVIP, "join cp2", "offer cp2"}, r.events)
}

func TestInstalledControlPlaneIsNotProbed(t *testing.T) {
	r, vip := newTestVIP()
	r.running["cp2"], r.offering["cp2"] = true, true
	conn, _ := r.connect("cp2")
	require.NoError(t, vip.joinControlPlane(context.Background(), "cp2", conn, func() error { return r.log("reconcile cp2") }))
	assert.Equal(t, []string{"reconcile cp2", "offer cp2"}, r.events)
}

func TestFailedJoinIsNotOffered(t *testing.T) {
	r, vip := newTestVIP()
	conn, _ := r.connect("cp2")
	err := vip.joinControlPlane(context.Background(), "cp2", conn, func() error { return errors.New("join failed") })
	require.ErrorContains(t, err, "join failed")
	assert.NotContains(t, r.events, "offer cp2")

	r.events = nil
	r.fail["wait from cp2 for "+testTailVIP] = errors.New("unreachable")
	err = vip.joinControlPlane(context.Background(), "cp2", conn, func() error { return r.log("join cp2") })
	require.ErrorContains(t, err, "unreachable")
	assert.NotContains(t, r.events, "join cp2")
}

func TestWorkerJoinsButNeverOffers(t *testing.T) {
	r, vip := newTestVIP()
	conn, _ := r.connect("worker1")
	require.NoError(t, vip.joinWorker(context.Background(), "worker1", conn, func() error { return r.log("join worker1") }))
	assert.Equal(t, []string{"wait from worker1 for " + testTailVIP, "join worker1"}, r.events)
}

func TestKubeVIPJoinsAreUnchanged(t *testing.T) {
	var vip *tailscaleVIP
	joins := 0
	join := func() error { joins++; return nil }
	// A nil connection proves that no extra command runs.
	require.NoError(t, vip.joinControlPlane(context.Background(), "cp2", nil, join))
	require.NoError(t, vip.joinWorker(context.Background(), "worker1", nil, join))
	assert.Equal(t, 2, joins)
	assert.Empty(t, vip.certificateNames())
}

func TestPrepareNodeAdd(t *testing.T) {
	ctx := context.Background()
	r, vip := newTestVIP()
	cfg := tailscaleClusterConfig("cp1", "cp2")
	path := writeStackFile(t, cfg)

	require.ErrorContains(t, vip.prepareNodeAdd(ctx, cfg, path, "cp2", true), "K3s is not running on cp1")
	assert.Empty(t, r.events)

	r.running["cp1"] = true
	require.NoError(t, vip.prepareNodeAdd(ctx, cfg, path, "cp2", true))
	assert.Equal(t, []string{"inspect cp1,cp2", "ensure service", "offer cp1", "wait"}, r.events)

	r.events = nil
	require.NoError(t, vip.prepareNodeAdd(ctx, cfg, path, "worker1", false))
	assert.Equal(t, "inspect cp1", r.events[0], "a worker does not host the Service")

	require.ErrorContains(t, vip.prepareNodeAdd(ctx, tailscaleClusterConfig("cp1"), path, "cp1", true), "no control plane other than cp1")
}

func TestPublishRunning(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		r, vip := newTestVIP()
		cfg := tailscaleClusterConfig("cp1", "cp2", "cp3")
		path := writeStackFile(t, cfg)
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		r.running["cp1"], r.running["cp3"] = true, true

		require.NoError(t, vip.publishRunning(context.Background(), cfg, dryRun))
		want := []string{"inspect cp1,cp3", "ensure service", "offer cp1", "offer cp3"}
		if !dryRun {
			want = append(want, "wait")
		}
		assert.Equal(t, want, r.events)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after, "the command leaves stack.yaml alone")
		assert.Empty(t, cfg.Cluster.VIP)
	}
}

func TestPublishRunningNeedsARunningServer(t *testing.T) {
	r, vip := newTestVIP()
	require.ErrorContains(t, vip.publishRunning(context.Background(), tailscaleClusterConfig("cp1"), false), "not running on any control plane")
	assert.Empty(t, r.events)
}

func TestAPIVIPCommandNeedsTailscaleProvider(t *testing.T) {
	cfg := tailscaleClusterConfig("cp1")
	cfg.Cluster.VIPProvider, cfg.Cluster.VIP = nil, "192.168.1.100"
	command := &cli.Command{
		Flags:    []cli.Flag{&cli.StringFlag{Name: "config"}},
		Commands: []*cli.Command{Commands()},
	}
	err := command.Run(context.Background(), []string{"foundry", "--config", writeStackFile(t, cfg), "cluster", "api-vip"})
	require.ErrorContains(t, err, "cluster.vip_provider must be tailscale")
}

func TestWithdrawFromRemovedNode(t *testing.T) {
	r, _ := newTestVIP()
	cfg := tailscaleClusterConfig("cp1", "cp2")
	r.offering["cp2"] = true
	withdrawFromTailscaleVIP(cfg, "cp2", r.connect)
	withdrawFromTailscaleVIP(cfg, "worker1", r.connect)
	r.unreadable["cp2"] = true
	withdrawFromTailscaleVIP(cfg, "cp2", r.connect)
	assert.Equal(t, []string{"withdraw cp2"}, r.events)
}

func TestClusterNetworkSkipsTailscaleVIP(t *testing.T) {
	// The hosts do not exist, so touching any of them would fail.
	cfg := tailscaleClusterConfig("cp1")
	require.NoError(t, reconcileClusterNetwork(context.Background(), cfg, false))
	cfg.Cluster.VIPProvider, cfg.Cluster.VIP = nil, "192.168.1.100"
	require.Error(t, reconcileClusterNetwork(context.Background(), cfg, false))
}

// memoryStore is an OpenBAO stand-in that counts writes.
type memoryStore struct {
	data   map[string]interface{}
	writes int
}

func (s *memoryStore) ReadSecretV2(context.Context, string, string) (map[string]interface{}, error) {
	return s.data, nil
}

func (s *memoryStore) WriteSecretV2(_ context.Context, _, _ string, data map[string]interface{}) error {
	s.writes++
	s.data = data
	return nil
}

func TestTailscaleAPICredentials(t *testing.T) {
	ctx := context.Background()
	cfg := tailscaleClusterConfig("cp1")
	store := &memoryStore{}

	_, err := newTailscaleVIP(ctx, cfg, store, false)
	require.ErrorContains(t, err, "credentials are missing")
	require.ErrorContains(t, err, apivip.RequiredScopes)

	cfg.Components["tailscale"] = config.ComponentConfig{Config: map[string]any{
		"oauth_client_id": "example-id", "oauth_client_secret": "example-secret",
	}}
	id, secret, err := tailscaleAPICredentials(ctx, cfg, store)
	require.NoError(t, err)
	assert.Equal(t, "example-id example-secret", id+" "+secret)

	store.data = map[string]interface{}{"client_id": "stored-id", "client_secret": "stored-secret"}

	cfg.Components["tailscale"].Config["oauth_client_id"] = "${secret:tailscale:client_id}"
	cfg.Components["tailscale"].Config["oauth_client_secret"] = "${secret:tailscale:client_secret}"
	id, _, err = tailscaleAPICredentials(ctx, cfg, store)
	require.NoError(t, err)
	assert.Equal(t, "stored-id", id)
	assert.Zero(t, store.writes, "the VIP code must not write to OpenBAO")
}

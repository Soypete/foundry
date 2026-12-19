package cluster

import (
	"context"
	"fmt"

	"github.com/catalystcommunity/foundry/v1/internal/apivip"
	"github.com/catalystcommunity/foundry/v1/internal/component/k3s"
	"github.com/catalystcommunity/foundry/v1/internal/component/tailscale"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/catalystcommunity/foundry/v1/internal/host"
	"github.com/catalystcommunity/foundry/v1/internal/secrets"
)

// nodeConnection is an open connection to a cluster host.
type nodeConnection interface {
	SSHExecutor
	Close() error
}

// nodeConnector opens a connection to a host by name. Injected so that tests
// need no SSH server.
type nodeConnector func(hostname string) (nodeConnection, error)

func connectForVIP(hostname string) (nodeConnection, error) {
	conn, err := connectToHost(hostname)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// vipPublisher puts API servers behind the VIP. *apivip.Publisher satisfies it.
type vipPublisher interface {
	Inspect(ctx context.Context, nodes ...apivip.Node) error
	EnsureService(ctx context.Context, configuredVIP string) (apivip.Endpoint, error)
	Offer(ctx context.Context, node apivip.Node) error
	WaitReachable(ctx context.Context, address string) (certificateCovers bool, err error)
	WaitReachableFrom(ctx context.Context, node apivip.Node, address string) error
}

// tailscaleVIP sequences the Tailscale Service with K3s cluster operations.
//
// A nil *tailscaleVIP means kube-vip provides the VIP: the join methods then
// only run the join, and there are no extra certificate names.
type tailscaleVIP struct {
	publisher   vipPublisher
	serviceName string
	connect     nodeConnector
	endpoint    apivip.Endpoint
}

func newTailscaleVIP(ctx context.Context, cfg *config.Config, store tailscale.SecretStore, dryRun bool) (*tailscaleVIP, error) {
	clientID, clientSecret, err := tailscaleAPICredentials(ctx, cfg, store)
	if err != nil {
		return nil, fmt.Errorf("%w\n\nThe Tailscale VIP also needs the OAuth scopes %s", err, apivip.RequiredScopes)
	}
	name := cfg.Cluster.TailscaleServiceName()
	return &tailscaleVIP{
		publisher:   apivip.NewPublisher(apivip.NewClient(clientID, clientSecret), name, apivip.Options{DryRun: dryRun}),
		serviceName: name,
		connect:     connectForVIP,
	}, nil
}

// tailscaleAPICredentials returns the credentials of the Tailscale component.
// Literal ones in stack.yaml are used as they are: storing them in OpenBAO is
// left to 'foundry component install tailscale', which also removes them from
// the file. Nothing is written here.
func tailscaleAPICredentials(ctx context.Context, cfg *config.Config, store tailscale.SecretStore) (clientID, clientSecret string, err error) {
	settings := cfg.Components["tailscale"].Config
	clientID, _ = settings["oauth_client_id"].(string)
	clientSecret, _ = settings["oauth_client_secret"].(string)
	if clientID != "" && clientSecret != "" && !secrets.IsSecretRef(clientID) && !secrets.IsSecretRef(clientSecret) {
		return clientID, clientSecret, nil
	}
	clientID, clientSecret, _, err = tailscale.ResolveCredentials(ctx, store, "", "")
	return clientID, clientSecret, err
}

// prepare checks every control plane, then makes sure the Service exists and
// records its address as cluster.vip, in cfg and in the file at configPath.
func (v *tailscaleVIP) prepare(ctx context.Context, cfg *config.Config, configPath string, controlPlanes []*host.Host) error {
	if cfg.Cluster.VIP == "" && configPath == "" {
		return fmt.Errorf("no stack file to record the VIP in")
	}
	nodes, closeAll, err := v.connectAll(controlPlanes)
	defer closeAll()
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if err := k3s.RequireNoKubeVIP(node.Executor); err != nil {
			return fmt.Errorf("%s: %w", node.Hostname, err)
		}
	}
	if err := v.ensureEndpoint(ctx, cfg, nodes); err != nil {
		return err
	}
	if cfg.Cluster.VIP == v.endpoint.Address {
		return nil
	}
	if err := saveClusterVIP(configPath, v.endpoint.Address); err != nil {
		return fmt.Errorf("record the VIP %s in %s: %w", v.endpoint.Address, configPath, err)
	}
	cfg.Cluster.VIP = v.endpoint.Address
	fmt.Printf("✓ Recorded cluster.vip %s in %s\n", v.endpoint.Address, configPath)
	return nil
}

// ensureEndpoint inspects every node before it lets anything change.
func (v *tailscaleVIP) ensureEndpoint(ctx context.Context, cfg *config.Config, nodes []apivip.Node) error {
	if err := v.publisher.Inspect(ctx, nodes...); err != nil {
		return err
	}
	endpoint, err := v.publisher.EnsureService(ctx, cfg.Cluster.VIP)
	if err != nil {
		return err
	}
	v.endpoint = endpoint
	return nil
}

// saveClusterVIP reloads the file, so that nothing else held in memory is
// written with the address.
func saveClusterVIP(configPath, address string) error {
	stored, err := config.Load(configPath)
	if err != nil {
		return err
	}
	stored.Cluster.VIP = address
	return config.Save(stored, configPath)
}

// prepareNodeAdd makes the running cluster reachable through the VIP, so that
// hostname can join through it.
func (v *tailscaleVIP) prepareNodeAdd(ctx context.Context, cfg *config.Config, configPath, hostname string, controlPlane bool) error {
	var existing *host.Host
	for _, candidate := range cfg.GetClusterControlPlaneHosts() {
		if candidate.Hostname != hostname {
			existing = candidate
			break
		}
	}
	if existing == nil {
		return fmt.Errorf("no control plane other than %s is configured", hostname)
	}
	inspect := []*host.Host{existing}
	if controlPlane {
		inspect = append(inspect, &host.Host{Hostname: hostname})
	}
	conn, err := v.connect(existing.Hostname)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", existing.Hostname, err)
	}
	defer conn.Close()
	running, err := k3s.IsK3sInstalled(conn)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("K3s is not running on %s; run 'foundry cluster init' first", existing.Hostname)
	}
	if err := v.prepare(ctx, cfg, configPath, inspect); err != nil {
		return err
	}
	return v.publish(ctx, existing.Hostname, conn)
}

// certificateNames returns the VIP's DNS name for the API certificate. K3s
// configuration carries the address itself.
func (v *tailscaleVIP) certificateNames() []string {
	if v == nil || v.endpoint.DNSName == "" {
		return nil
	}
	return []string{v.endpoint.DNSName}
}

// publish offers the Service from a control plane whose API is up, and waits
// until this machine reaches the API through the VIP.
func (v *tailscaleVIP) publish(ctx context.Context, hostname string, conn SSHExecutor) error {
	if err := v.publisher.Offer(ctx, apivip.Node{Hostname: hostname, Executor: conn}); err != nil {
		return err
	}
	return v.waitReachable(ctx)
}

func (v *tailscaleVIP) waitReachable(ctx context.Context) error {
	fmt.Printf("Waiting for the API at https://%s:6443...\n", v.endpoint.Address)
	covered, err := v.publisher.WaitReachable(ctx, v.endpoint.Address)
	if err != nil {
		return err
	}
	fmt.Printf("✓ The API answers at https://%s:6443\n", v.endpoint.Address)
	if !covered {
		fmt.Printf("⚠ Its certificate does not cover %s yet, so kubectl and joining nodes will reject it. 'foundry component install k3s' adds it, which restarts K3s.\n", v.endpoint.Address)
	}
	return nil
}

// joinControlPlane runs join through the VIP, then offers the Service from the
// new server. The order matters: a server that offers the Service before it
// has joined can be routed to itself.
func (v *tailscaleVIP) joinControlPlane(ctx context.Context, hostname string, conn SSHExecutor, join func() error) error {
	if v == nil {
		return join()
	}
	joined, err := k3s.IsK3sInstalled(conn)
	if err != nil {
		return err
	}
	if !joined {
		// Left over from an earlier installation of this node.
		withdrawn, err := apivip.Withdraw(apivip.Node{Hostname: hostname, Executor: conn}, v.serviceName)
		if err != nil {
			return err
		}
		if withdrawn {
			fmt.Printf("  %s no longer offers the Tailscale Service until it has joined\n", hostname)
		}
	}
	if err := v.runJoin(ctx, hostname, conn, joined, join); err != nil {
		return err
	}
	return v.publisher.Offer(ctx, apivip.Node{Hostname: hostname, Executor: conn})
}

// joinWorker runs join once the worker can reach the API through the VIP.
func (v *tailscaleVIP) joinWorker(ctx context.Context, hostname string, conn SSHExecutor, join func() error) error {
	if v == nil {
		return join()
	}
	joined, err := k3s.IsK3sAgentInstalled(conn)
	if err != nil {
		return err
	}
	return v.runJoin(ctx, hostname, conn, joined, join)
}

func (v *tailscaleVIP) runJoin(ctx context.Context, hostname string, conn SSHExecutor, joined bool, join func() error) error {
	if !joined {
		if err := v.publisher.WaitReachableFrom(ctx, apivip.Node{Hostname: hostname, Executor: conn}, v.endpoint.Address); err != nil {
			return err
		}
	}
	return join()
}

// connectAll opens a connection to every host. The returned function closes
// those that were opened, and is valid even with an error.
func (v *tailscaleVIP) connectAll(hosts []*host.Host) ([]apivip.Node, func(), error) {
	var nodes []apivip.Node
	var open []nodeConnection
	closeAll := func() {
		for _, conn := range open {
			conn.Close()
		}
	}
	for _, h := range hosts {
		conn, err := v.connect(h.Hostname)
		if err != nil {
			return nil, closeAll, fmt.Errorf("connect to %s: %w", h.Hostname, err)
		}
		open = append(open, conn)
		nodes = append(nodes, apivip.Node{Hostname: h.Hostname, Executor: conn})
	}
	return nodes, closeAll, nil
}

// withdrawFromTailscaleVIP stops hostname from offering the Service. It only
// warns on failure: a node that is being removed may already be unreachable,
// and Tailscale sends no traffic to an offline device.
func withdrawFromTailscaleVIP(cfg *config.Config, hostname string, connect nodeConnector) {
	name := cfg.Cluster.TailscaleServiceName()
	conn, err := connect(hostname)
	withdrawn := false
	if err == nil {
		defer conn.Close()
		withdrawn, err = apivip.Withdraw(apivip.Node{Hostname: hostname, Executor: conn}, name)
	}
	if err != nil {
		fmt.Printf("⚠ Warning: could not stop %s from offering the Tailscale Service svc:%s: %v\n", hostname, name, err)
		fmt.Printf("  If the node comes back, run 'sudo tailscale serve clear svc:%s' on it\n", name)
		return
	}
	if withdrawn {
		fmt.Printf("✓ %s no longer offers the Tailscale Service svc:%s\n", hostname, name)
	}
}

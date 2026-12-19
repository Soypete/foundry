// Package apivip publishes the Kubernetes API behind a Tailscale Service.
//
// Tailscale allocates the Service's address (the TailVIP) and DNS name. They
// belong to the tailnet rather than to a machine, and control planes offer
// TCP 6443 behind them. Foundry never configures the address on a node
// interface and never passes it to K3s as a node address.
package apivip

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"
)

// RequiredScopes are the OAuth scopes the Tailscale Service calls need.
const RequiredScopes = "services and devices:core"

const servicePrefix = "svc:"

// errCertificate reports that the API answered with a certificate that does
// not cover the VIP.
var errCertificate = errors.New("the API server certificate does not cover the VIP")

// Endpoint is where clients reach the API through the Service.
type Endpoint struct {
	// Address is the Service's IPv4 address. It is empty in a dry run when the
	// Service does not exist yet.
	Address string
	// DNSName is the MagicDNS name, or empty when the tailnet has no suffix.
	DNSName string
}

// Probe returns the certificate an API server presents at address (host:port).
type Probe func(ctx context.Context, address string) (*x509.Certificate, error)

// Options adjusts a Publisher. The zero value is ready to use.
type Options struct {
	// DryRun reports changes without making them, on nodes or in the tailnet.
	DryRun bool
	// Out receives progress messages (default: standard output).
	Out io.Writer
	// PollInterval and PollTimeout bound each wait (default: 5s and 2m).
	PollInterval, PollTimeout time.Duration
	// Probe contacts the API from this machine (default: a TLS connection).
	Probe Probe
}

// Publisher keeps one Tailscale Service in front of the control planes.
//
// Call Inspect for the nodes first, then EnsureService, then Offer for each
// node whose API server is up. Inspect changes nothing, so every problem it can
// find is reported before the first change.
type Publisher struct {
	client    *Client
	service   string
	options   Options
	dnsSuffix string
	deviceIDs map[string]string // by node hostname
}

// NewPublisher returns a Publisher for serviceName, given without "svc:".
func NewPublisher(client *Client, serviceName string, options Options) *Publisher {
	if options.Out == nil {
		options.Out = os.Stdout
	}
	if options.PollInterval == 0 {
		options.PollInterval = 5 * time.Second
	}
	if options.PollTimeout == 0 {
		options.PollTimeout = 2 * time.Minute
	}
	if options.Probe == nil {
		options.Probe = servedCertificate
	}
	return &Publisher{
		client: client, service: servicePrefix + serviceName, options: options,
		deviceIDs: map[string]string{},
	}
}

// Inspect checks that every node can host the Service and finds the tailnet
// device behind each one. It changes nothing.
func (p *Publisher) Inspect(ctx context.Context, nodes ...Node) error {
	identities := make([]nodeIdentity, len(nodes))
	for i, node := range nodes {
		var err error
		if identities[i], err = inspectNode(node); err != nil {
			return err
		}
		if _, err = isOffered(node, p.service); err != nil {
			return err
		}
	}
	devices, err := p.client.listDevices(ctx)
	if err != nil {
		return fmt.Errorf("list tailnet devices: %w", err)
	}
	for i, node := range nodes {
		id, err := deviceWithAddress(devices, identities[i].addresses)
		if err != nil {
			return fmt.Errorf("find the tailnet device of %s: %w", node.Hostname, err)
		}
		p.deviceIDs[node.Hostname] = id
		p.dnsSuffix = identities[i].dnsSuffix
	}
	return nil
}

// deviceWithAddress matches on the address tailscaled reports, because
// hostnames are not unique in a tailnet.
func deviceWithAddress(devices []device, addresses []netip.Addr) (string, error) {
	for _, candidate := range devices {
		for _, raw := range candidate.Addresses {
			address, err := netip.ParseAddr(raw)
			if err == nil && slices.Contains(addresses, address) && candidate.NodeID != "" {
				return candidate.NodeID, nil
			}
		}
	}
	return "", errors.New("no device the OAuth client can see has its Tailscale address; check that the credentials belong to the same tailnet")
}

// EnsureService creates the Service if it is missing and returns its endpoint.
//
// configuredVIP is the cluster.vip already recorded, or empty. A value that is
// not the Service's address is an error: Foundry does not overwrite it. An
// existing Service with other ports is an error too, not something to change.
func (p *Publisher) EnsureService(ctx context.Context, configuredVIP string) (Endpoint, error) {
	if len(p.deviceIDs) == 0 {
		return Endpoint{}, errors.New("no node was inspected before ensuring the Tailscale Service")
	}
	found, err := p.client.getService(ctx, p.service)
	if errors.Is(err, errNotFound) {
		if configuredVIP != "" {
			return Endpoint{}, fmt.Errorf("cluster.vip is %s, but the Tailscale Service %s does not exist and Tailscale chooses its address; remove cluster.vip from stack.yaml and retry", configuredVIP, p.service)
		}
		if p.options.DryRun {
			p.printf("Would create the Tailscale Service %s (%s)\n", p.service, apiPort)
			return p.endpoint(""), nil
		}
		found, err = p.createService(ctx)
	}
	if err != nil {
		return Endpoint{}, fmt.Errorf("ensure the Tailscale Service %s: %w", p.service, err)
	}
	if len(found.Ports) != 1 || found.Ports[0] != apiPort {
		return Endpoint{}, fmt.Errorf("the Tailscale Service %s already exists with ports %v, not [%s]; set cluster.vip_service_name to an unused name, or fix the Service in the Tailscale admin console", p.service, found.Ports, apiPort)
	}
	address, err := found.ipv4()
	if err != nil {
		return Endpoint{}, err
	}
	if configuredVIP != "" && configuredVIP != address {
		return Endpoint{}, fmt.Errorf("cluster.vip is %s, but the Tailscale Service %s has the address %s; remove cluster.vip from stack.yaml to use the Service", configuredVIP, p.service, address)
	}
	p.printf("✓ Tailscale Service %s has the address %s\n", p.service, address)
	return p.endpoint(address), nil
}

func (p *Publisher) createService(ctx context.Context) (*service, error) {
	created, err := p.client.createService(ctx, service{
		Name: p.service, Ports: []string{apiPort}, Comment: "Kubernetes API, managed by Foundry",
	})
	if err != nil {
		return nil, err
	}
	p.printf("✓ Created the Tailscale Service %s\n", p.service)
	if len(created.Addrs) > 0 {
		return created, nil
	}
	return p.client.getService(ctx, p.service)
}

func (s service) ipv4() (string, error) {
	for _, raw := range s.Addrs {
		if address, err := netip.ParseAddr(raw); err == nil && address.Is4() {
			return address.String(), nil
		}
	}
	return "", fmt.Errorf("the Tailscale Service %s has no IPv4 address", s.Name)
}

func (p *Publisher) endpoint(address string) Endpoint {
	endpoint := Endpoint{Address: address}
	if p.dnsSuffix != "" {
		endpoint.DNSName = strings.TrimPrefix(p.service, servicePrefix) + "." + p.dnsSuffix
	}
	return endpoint
}

// Offer serves the node's own API server behind the Service and approves
// exactly that device. The node must have been inspected, and its API server
// must be up: the Service sends it traffic immediately.
func (p *Publisher) Offer(ctx context.Context, node Node) error {
	deviceID, inspected := p.deviceIDs[node.Hostname]
	if !inspected {
		return fmt.Errorf("%s was not inspected before offering %s", node.Hostname, p.service)
	}
	offered, err := isOffered(node, p.service)
	if err != nil {
		return err
	}
	switch {
	case offered:
		p.printf("✓ %s already offers %s\n", node.Hostname, p.service)
	case p.options.DryRun:
		p.printf("Would offer %s from %s (%s to %s)\n", p.service, node.Hostname, apiPort, apiTarget)
	default:
		if err := startServing(node, p.service); err != nil {
			return fmt.Errorf("offer %s: %w", p.service, err)
		}
		p.printf("✓ %s offers %s\n", node.Hostname, p.service)
	}
	return p.approve(ctx, node.Hostname, deviceID)
}

func (p *Publisher) approve(ctx context.Context, hostname, deviceID string) error {
	if p.options.DryRun {
		approved, err := p.client.isApproved(ctx, p.service, deviceID)
		if err != nil && !errors.Is(err, errNotFound) {
			return fmt.Errorf("check the approval of %s: %w", hostname, err)
		}
		if approved {
			p.printf("✓ %s is already approved\n", hostname)
		} else {
			p.printf("Would approve %s as a host of %s\n", hostname, p.service)
		}
		return nil
	}
	err := p.poll(ctx, func() (bool, error) {
		approved, err := p.client.isApproved(ctx, p.service, deviceID)
		if err == nil && !approved {
			err = p.client.approve(ctx, p.service, deviceID)
		}
		// The API does not know a host until its new offer reaches Tailscale.
		return !errors.Is(err, errNotFound), err
	})
	if err != nil {
		return fmt.Errorf("approve %s as a host of %s: %w", hostname, p.service, err)
	}
	p.printf("✓ %s is approved as a host of %s\n", hostname, p.service)
	return nil
}

// WaitReachable waits until the API answers at address from this machine, and
// reports whether its certificate covers address.
func (p *Publisher) WaitReachable(ctx context.Context, address string) (certificateCovers bool, err error) {
	var certificate *x509.Certificate
	err = p.poll(ctx, func() (bool, error) {
		var probeErr error
		certificate, probeErr = p.options.Probe(ctx, net.JoinHostPort(address, "6443"))
		return probeErr == nil, probeErr
	})
	if err != nil {
		return false, unreachable("this machine", address, err)
	}
	return certificate.VerifyHostname(address) == nil, nil
}

// WaitReachableFrom waits until node can join through address: the API answers
// and its certificate covers the address, which K3s verifies when it joins.
func (p *Publisher) WaitReachableFrom(ctx context.Context, node Node, address string) error {
	err := p.poll(ctx, func() (bool, error) {
		result, err := run(node, joinProbeCommand(address))
		if err != nil {
			return false, err
		}
		switch result.ExitCode {
		case 0:
			return true, nil
		case 51, 60: // curl: the certificate does not match, or is not trusted
			return false, errCertificate
		default:
			return false, fmt.Errorf("curl exited with status %d", result.ExitCode)
		}
	})
	if errors.Is(err, errCertificate) {
		return fmt.Errorf("%s cannot join through %s: %w; run 'foundry component install k3s' to add the VIP to the certificate of every control plane", node.Hostname, address, err)
	}
	if err != nil {
		return unreachable(node.Hostname, address, err)
	}
	return nil
}

// joinProbeCommand does what a joining K3s node does first: it downloads the
// cluster CA without verification, then verifies the API server against it.
func joinProbeCommand(address string) string {
	url := "https://" + net.JoinHostPort(address, "6443")
	const curl = "curl -s --connect-timeout 5 --max-time 10 "
	return `ca=$(mktemp) && ` + curl + `-fk -o "$ca" ` + url + `/cacerts && ` +
		curl + `-o /dev/null --cacert "$ca" ` + url + `/version; status=$?; rm -f "$ca"; exit $status`
}

func unreachable(from, address string, cause error) error {
	return fmt.Errorf("the API at %s:6443 is not reachable from %s: %w\n\n"+
		"Check that:\n"+
		"  - %s is connected to the tailnet\n"+
		"  - the tailnet policy grants it access to the Service on TCP 6443\n"+
		"  - on Linux with Tailscale older than 1.94, it accepts routes: 'sudo tailscale set --accept-routes' (Foundry does not change this setting)\n"+
		"  - it is not itself hosting the Service; Tailscale does not document reaching a Service from its own host",
		address, from, cause, from)
}

// Withdraw stops node from offering serviceName, given without "svc:", and
// reports whether it did. Other things the node serves are not touched.
func Withdraw(node Node, serviceName string) (bool, error) {
	name := servicePrefix + serviceName
	offered, err := isOffered(node, name)
	if err != nil || !offered {
		return false, err
	}
	if err := stopServing(node, name); err != nil {
		return false, fmt.Errorf("stop offering %s: %w", name, err)
	}
	return true, nil
}

// poll calls check until it is done, waiting between attempts. When time runs
// out it returns the last error.
func (p *Publisher) poll(ctx context.Context, check func() (done bool, err error)) error {
	deadline := time.Now().Add(p.options.PollTimeout)
	for {
		done, err := check()
		if done {
			return err
		}
		if time.Now().Add(p.options.PollInterval).After(deadline) {
			return fmt.Errorf("gave up after %s: %w", p.options.PollTimeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.options.PollInterval):
		}
	}
}

func (p *Publisher) printf(format string, args ...any) {
	fmt.Fprintf(p.options.Out, format, args...)
}

// servedCertificate is the default Probe. It accepts any certificate because
// the cluster CA is not known here; it only reads the certificate and sends
// nothing.
func servedCertificate(ctx context.Context, address string) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dialer := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // see above
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return connection.(*tls.Conn).ConnectionState().PeerCertificates[0], nil
}

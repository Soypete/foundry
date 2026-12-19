package config

import (
	"fmt"
	"regexp"
)

// Providers of the Kubernetes API VIP, the values of cluster.vip_provider.
const (
	// VIPProviderKubeVIP announces cluster.vip on the LAN. It is the default.
	VIPProviderKubeVIP = "kube-vip"
	// VIPProviderTailscale puts the API behind a Tailscale Service, whose
	// address Tailscale allocates and Foundry records in cluster.vip.
	VIPProviderTailscale = "tailscale"
)

// DefaultVIPServiceName names the Tailscale Service, without "svc:".
const DefaultVIPServiceName = "k8s-api"

// TailscaleVIPNoIngress tells the user what a Tailscale VIP leaves out.
const TailscaleVIPNoIngress = "The Tailscale VIP serves only the Kubernetes API, so Foundry adds no ingress address, wildcard record or k8s record for it. " +
	"See docs/tailscale-integration.md to expose services."

var vipServiceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// UsesTailscaleVIP reports whether a Tailscale Service provides the API VIP.
func (c ClusterConfig) UsesTailscaleVIP() bool {
	return c.VIPProvider != nil && *c.VIPProvider == VIPProviderTailscale
}

// TailscaleServiceName returns the name of the API's Tailscale Service,
// without "svc:".
func (c ClusterConfig) TailscaleServiceName() string {
	if c.VIPServiceName == nil || *c.VIPServiceName == "" {
		return DefaultVIPServiceName
	}
	return *c.VIPServiceName
}

// IngressVIP returns the VIP that serves cluster ingress, for Gateway and DNS
// records. It is empty when the VIP is a Tailscale Service, because that
// forwards only the Kubernetes API port.
func (c ClusterConfig) IngressVIP() string {
	if c.UsesTailscaleVIP() {
		return ""
	}
	return c.VIP
}

// DescribeVIP returns the VIP for display, including one that does not exist yet.
func (c ClusterConfig) DescribeVIP() string {
	if !c.UsesTailscaleVIP() {
		return c.VIP
	}
	if c.VIP == "" {
		return fmt.Sprintf("allocated during setup by the Tailscale Service svc:%s", c.TailscaleServiceName())
	}
	return fmt.Sprintf("%s (Tailscale Service svc:%s)", c.VIP, c.TailscaleServiceName())
}

// ValidateVIPPresent checks that cluster.vip is set. A Tailscale Service fills
// it in during cluster setup, so it may be empty until then.
func (c ClusterConfig) ValidateVIPPresent() error {
	if c.VIP == "" && !c.UsesTailscaleVIP() {
		return fmt.Errorf("cluster.vip is required")
	}
	return nil
}

func (c ClusterConfig) validateVIPProvider() error {
	if c.VIPProvider != nil {
		switch *c.VIPProvider {
		case "", VIPProviderKubeVIP, VIPProviderTailscale:
		default:
			return fmt.Errorf("vip_provider %q is invalid; use %s or %s", *c.VIPProvider, VIPProviderKubeVIP, VIPProviderTailscale)
		}
	}
	if c.VIPServiceName == nil {
		return nil
	}
	if !c.UsesTailscaleVIP() {
		return fmt.Errorf("vip_service_name is set, but vip_provider is not %s", VIPProviderTailscale)
	}
	if !vipServiceNamePattern.MatchString(c.TailscaleServiceName()) {
		return fmt.Errorf("vip_service_name %q is invalid; use lowercase letters, digits and hyphens, without the svc: prefix", *c.VIPServiceName)
	}
	return nil
}

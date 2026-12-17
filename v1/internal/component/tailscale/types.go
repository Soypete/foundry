package tailscale

import (
	"fmt"
	"net"
	"strings"
)

// DefaultTailnetDNS is Tailscale's MagicDNS resolver. It answers on every node
// that runs tailscaled, which is what lets CoreDNS forward to it.
const DefaultTailnetDNS = "100.100.100.100"

// tailnetDomainSuffix is the suffix every Tailscale tailnet domain carries.
const tailnetDomainSuffix = ".ts.net"

// Config is the Tailscale operator component configuration.
//
// Hand-written (like grafana/velero) rather than CSIL-generated: the Tailscale
// component is not persisted through the stack config schema, so it does not
// have a csil/v1/components/tailscale.csil source.
//
// Optional fields left unset are not passed to the chart, so the chart's own
// defaults apply. Those defaults track the chart version; restating them here
// would pin an upgraded release to stale values.
type Config struct {
	// OAuthClientID is the Tailscale OAuth client ID (required).
	OAuthClientID *string `json:"oauth_client_id,omitempty" yaml:"oauth_client_id,omitempty"`

	// OAuthClientSecret is the Tailscale OAuth client secret (required).
	OAuthClientSecret *string `json:"oauth_client_secret,omitempty" yaml:"oauth_client_secret,omitempty"`

	// Version is the operator chart version to install
	// (default: the newest in the chart repository).
	Version string `json:"version,omitempty" yaml:"version,omitempty"`

	// OperatorImage overrides the operator image
	// (default: the image matching the chart version).
	OperatorImage *string `json:"operator_image,omitempty" yaml:"operator_image,omitempty"`

	// Tags are the ACL tags applied to the operator and to any Connector. They
	// must match the OAuth client's tags, and the tailnet policy must let the
	// operator own them (default: tag:k8s-operator for the operator and tag:k8s
	// for a Connector, both chosen by Tailscale).
	Tags []string `json:"tags,omitempty" yaml:"tags,omitempty"`

	// AdvertiseRoutes are the subnet routes to advertise through a Connector
	// (default: none, which creates no Connector).
	AdvertiseRoutes []string `json:"advertise_routes,omitempty" yaml:"advertise_routes,omitempty"`

	// DNSConfig deploys a nameserver that resolves tailnet names from inside
	// the cluster (default: false).
	DNSConfig bool `json:"dns_config,omitempty" yaml:"dns_config,omitempty"`

	// TailnetDomain is the tailnet's MagicDNS domain (e.g. tail1234.ts.net).
	// When set, install points the cluster's CoreDNS at TailnetDNS for names
	// under it, so pods resolve tailnet names (default: unset, which leaves
	// CoreDNS alone).
	TailnetDomain string `json:"tailnet_domain,omitempty" yaml:"tailnet_domain,omitempty"`

	// TailnetDNS is the resolver CoreDNS forwards tailnet names to
	// (default: 100.100.100.100, Tailscale's MagicDNS resolver).
	TailnetDNS string `json:"tailnet_dns,omitempty" yaml:"tailnet_dns,omitempty"`
}

// Validate checks that the Tailscale configuration is valid.
// It ensures required OAuth credentials are provided.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config cannot be nil")
	}

	// OAuth credentials are required
	if c.OAuthClientID == nil || *c.OAuthClientID == "" {
		return fmt.Errorf("oauth_client_id is required")
	}
	if c.OAuthClientSecret == nil || *c.OAuthClientSecret == "" {
		return fmt.Errorf("oauth_client_secret is required")
	}

	if _, err := c.TailnetDomainName(); err != nil {
		return err
	}
	if _, err := c.TailnetResolver(); err != nil {
		return err
	}

	return nil
}

// TailnetDNSEnabled reports whether install manages the CoreDNS forward for
// tailnet names.
func (c *Config) TailnetDNSEnabled() bool {
	return strings.TrimSpace(c.TailnetDomain) != ""
}

// TailnetDomainName returns the normalized tailnet domain: trimmed, lowercased,
// without a trailing dot. Returns "" when tailnet_domain is unset.
func (c *Config) TailnetDomainName() (string, error) {
	raw := strings.TrimSpace(c.TailnetDomain)
	if raw == "" {
		return "", nil
	}
	domain := strings.ToLower(strings.TrimSuffix(raw, "."))

	if !strings.HasSuffix(domain, tailnetDomainSuffix) || domain == strings.TrimPrefix(tailnetDomainSuffix, ".") {
		return "", fmt.Errorf("tailnet_domain %q must be a tailnet MagicDNS domain ending in .ts.net, like tail1234.ts.net "+
			"(shown under DNS in the Tailscale admin console)", raw)
	}
	for _, label := range strings.Split(domain, ".") {
		if !validDNSLabel(label) {
			return "", fmt.Errorf("tailnet_domain %q is not a valid DNS name: label %q must be 1-63 letters, "+
				"digits or hyphens, not starting or ending with a hyphen", raw, label)
		}
	}
	return domain, nil
}

// TailnetResolver returns the address CoreDNS forwards tailnet names to,
// defaulting to Tailscale's MagicDNS resolver.
func (c *Config) TailnetResolver() (string, error) {
	raw := strings.TrimSpace(c.TailnetDNS)
	if raw == "" {
		return DefaultTailnetDNS, nil
	}
	if !c.TailnetDNSEnabled() {
		return "", fmt.Errorf("tailnet_dns is set but tailnet_domain is not; set tailnet_domain to enable the forward")
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return "", fmt.Errorf("tailnet_dns %q must be an IP address, like %s", raw, DefaultTailnetDNS)
	}
	return ip.String(), nil
}

// validDNSLabel reports whether label is a lowercase RFC 1123 DNS label.
func validDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, r := range label {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

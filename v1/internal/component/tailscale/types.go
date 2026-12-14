package tailscale

import (
	"fmt"
)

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

	return nil
}

package tailscale

import (
	"context"
	"fmt"
)

const (
	// CoreDNSCustomNamespace and CoreDNSCustomConfigMap name the ConfigMap
	// k3s's CoreDNS imports extra server blocks from: every key ending in
	// .server is loaded as its own server block.
	CoreDNSCustomNamespace = "kube-system"
	CoreDNSCustomConfigMap = "coredns-custom"

	// TailnetServerKey is the one key Foundry owns in coredns-custom. Other
	// keys in the ConfigMap belong to whoever wrote them and are kept.
	TailnetServerKey = "tailnet.server"
)

// ConfigMapDataApplier sets keys in a ConfigMap without disturbing the keys it
// does not name. *KubeAdapter satisfies it with server-side apply.
type ConfigMapDataApplier interface {
	ApplyConfigMapData(ctx context.Context, namespace, name string, data map[string]string) error
}

// TailnetDNSInstaller manages the CoreDNS forward that lets pods resolve
// tailnet (*.ts.net) names through Tailscale's MagicDNS resolver.
//
// It works only where the nodes run tailscaled: CoreDNS forwards to the
// resolver address, which tailscaled answers on each node.
type TailnetDNSInstaller struct {
	client ConfigMapDataApplier
	config *Config
}

// NewTailnetDNSInstaller creates an installer for the tailnet DNS forward.
func NewTailnetDNSInstaller(client ConfigMapDataApplier, config *Config) (*TailnetDNSInstaller, error) {
	if client == nil {
		return nil, fmt.Errorf("configmap client cannot be nil")
	}
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	return &TailnetDNSInstaller{client: client, config: config}, nil
}

// DeployTailnetDNS writes the tailnet server block into coredns-custom.
//
// No-op unless tailnet_domain is set. Only the tailnet.server key is written;
// any other keys already in the ConfigMap are kept. Turning the setting off
// later does not remove the key.
func (t *TailnetDNSInstaller) DeployTailnetDNS(ctx context.Context) error {
	if !t.config.TailnetDNSEnabled() {
		return nil
	}

	data, err := t.configMapData()
	if err != nil {
		return err
	}
	if err := t.client.ApplyConfigMapData(ctx, CoreDNSCustomNamespace, CoreDNSCustomConfigMap, data); err != nil {
		return fmt.Errorf("failed to apply %s/%s: %w", CoreDNSCustomNamespace, CoreDNSCustomConfigMap, err)
	}
	return nil
}

// configMapData renders the keys Foundry owns in coredns-custom.
func (t *TailnetDNSInstaller) configMapData() (map[string]string, error) {
	domain, err := t.config.TailnetDomainName()
	if err != nil {
		return nil, err
	}
	resolver, err := t.config.TailnetResolver()
	if err != nil {
		return nil, err
	}
	return map[string]string{TailnetServerKey: tailnetServerBlock(domain, resolver)}, nil
}

// tailnetServerBlock renders a CoreDNS server block forwarding the tailnet
// domain to the resolver.
func tailnetServerBlock(domain, resolver string) string {
	return fmt.Sprintf(`%s:53 {
    errors
    cache 30
    forward . %s
}
`, domain, resolver)
}

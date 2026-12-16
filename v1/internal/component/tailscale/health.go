package tailscale

import (
	"context"
	"fmt"
	"sort"
)

// IngressLister reports the Tailscale-backed ingresses in the cluster and the
// operator's own tailnet address.
//
// Kept narrow and Tailscale-specific so the health command does not depend on
// the whole Kubernetes client surface.
type IngressLister interface {
	// ListTailscaleIngresses returns every Ingress whose ingressClassName is
	// "tailscale", with the hostname the operator assigned.
	ListTailscaleIngresses(ctx context.Context) ([]Ingress, error)

	// OperatorAddressState returns the operator's tailnet address, and when it
	// is empty, why: no Service found versus a Service with no address.
	OperatorAddressState(ctx context.Context) (string, AddressState, error)
}

// HealthChecker reports the observable state of the Tailscale integration.
type HealthChecker struct {
	helm    *HelmInstaller
	ingress IngressLister
}

// NewHealthChecker creates a health checker.
func NewHealthChecker(helmInstaller *HelmInstaller, ingress IngressLister) (*HealthChecker, error) {
	if helmInstaller == nil {
		return nil, fmt.Errorf("helm installer cannot be nil")
	}
	if ingress == nil {
		return nil, fmt.Errorf("ingress lister cannot be nil")
	}
	return &HealthChecker{helm: helmInstaller, ingress: ingress}, nil
}

// Check gathers the current state of the Tailscale integration.
//
// When the operator is not installed it returns early: the address and ingress
// lookups would be meaningless, and reporting "not installed" is more useful
// than a list of lookup failures.
func (h *HealthChecker) Check(ctx context.Context) (*Health, error) {
	release, err := h.helm.ReleaseInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read operator release status: %w", err)
	}
	if release == nil {
		return &Health{}, nil
	}

	health := &Health{Installed: true, ReleaseStatus: release.Status, OperatorVersion: release.Version}

	// A missing address is a reportable state, not a failure: the operator may
	// still be registering with the tailnet.
	addr, state, err := h.ingress.OperatorAddressState(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read operator address: %w", err)
	}
	health.OperatorAddress = addr
	health.AddressState = state

	ingresses, err := h.ingress.ListTailscaleIngresses(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list Tailscale ingresses: %w", err)
	}
	sort.Slice(ingresses, func(i, j int) bool { return ingresses[i].Name < ingresses[j].Name })
	health.Ingresses = ingresses

	return health, nil
}

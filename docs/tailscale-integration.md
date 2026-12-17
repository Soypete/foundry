# Tailscale Integration

Foundry uses Tailscale for **external access to the cluster**: remote `kubectl`
and services exposed on the tailnet by the Tailscale Kubernetes operator, which
Foundry installs and upgrades as the `tailscale` component.

## Separate the VIP from the node address

Foundry creates `foundry-vip`, a Linux macvlan interface, on each control plane.
Kube-vip puts its API and service addresses on that interface. Foundry sets the
K3s node address and Flannel interface separately, in a managed K3s config file
(`/etc/rancher/k3s/config.yaml.d/90-foundry-network.yaml`). The startup helper
creates `foundry-vip` before each K3s start, including automatic service
restarts. Every cluster needs `cluster.vip`, including a single control plane,
and the VIP must differ from every node address.

For a node with a Tailscale InternalIP, Foundry keeps that address and uses
`tailscale0` for Flannel. The macvlan parent must be an Ethernet interface with
ARP. Foundry does not create a macvlan on `tailscale0`. A host without a suitable
Ethernet interface cannot use this conversion.

Keep `allow_cgnat_vip: true` for a CGNAT VIP. The VIP subnet route must point to
the active VIP holder. The Tailscale operator does not change route
advertisements, and ARP on the Ethernet interface does not advertise a route to
the tailnet. Test route changes when the VIP moves between nodes.

The Tailscale path has code and interface-selection tests. It has not had a
live tailnet test. See [VIP network conversion](vip-network-isolation.md) for
conversion commands and limits.

## Host configuration

A cluster host may carry a `tailscale_address` next to its `address`:

```yaml
hosts:
  - hostname: blue1
    address: 192.168.1.185          # address Foundry connects to; K3s node address
    tailscale_address: 100.81.89.62 # tailnet address for remote access
    roles: [cluster-control-plane]

cluster:
  vip: 10.0.0.11                    # API VIP on foundry-vip; must differ from node addresses
```

`tailscale_address` is used for two things:

1. It is added to the API server's TLS SANs, so a remote client can present it.
2. It becomes the server URL in the generated kubeconfig.

It does not choose the K3s node address or the Flannel interface; the VIP
conversion selects those on each node.

## Remote kubectl

With `tailscale_address` set on a control plane host, Foundry points the
kubeconfig at it:

```
server: https://100.81.89.62:6443
```

Without one, the kubeconfig uses the API VIP. `foundry stack validate` warns
when a control plane host has no `tailscale_address`.

### Repairing an existing cluster

Adding `tailscale_address` to `stack.yaml` does not by itself update a
kubeconfig that was generated earlier. `foundry component install k3s`
reconciles the cluster (including the VIP conversion) and then re-points the
stored kubeconfig and exports it to `~/.foundry/kubeconfig`. A kubeconfig
already using the right endpoint is reported unchanged. Verify:

```bash
grep server: ~/.foundry/kubeconfig
kubectl --kubeconfig ~/.foundry/kubeconfig get nodes
```

## The Tailscale operator

The operator exposes selected services on the tailnet. It runs as a pod; it does
**not** put the cluster's nodes or pods on Tailscale.

### Prerequisites

An OAuth client with the `devices:write` and `auth_keys` scopes. See the
[Tailscale Kubernetes operator documentation](https://tailscale.com/kb/1236/kubernetes-operator#prerequisites).

Foundry requires OpenBAO and K3s to be installed first.

### Configuration

```yaml
components:
  tailscale:
    # Literal values are written to OpenBAO on first install, and this file is
    # rewritten to reference them so plaintext does not persist here.
    oauth_client_id: ${secret:tailscale:client_id}
    oauth_client_secret: ${secret:tailscale:client_secret}

    # Optional: operator chart version. Defaults to the newest available;
    # --version on the command line takes precedence.
    # version: 1.106.5

    # Optional: override the operator image. Leave this unset to run the image
    # that matches the chart version. `component upgrade` refuses to run while
    # a release pins an image tag, because the operator would not move.
    # operator_image: tailscale/k8s-operator:v1.106.5

    # Optional: ACL tags for the operator, and for the Connector if there is
    # one. They must match the OAuth client's tags, and the tailnet policy must
    # let the operator own them. Defaults to tag:k8s-operator for the operator
    # and tag:k8s for a Connector.
    # tags:
    #   - tag:k8s-operator

    # Optional: subnet routes to advertise on the tailnet.
    #
    # Only set this to reach a non-cluster network through the cluster. Never
    # list pod, Service, or VIP ranges here. With no routes configured, no
    # Connector is created at all -- which is the correct default.
    # advertise_routes:
    #   - 172.16.5.0/24

    # Optional: deploy a nameserver so pods can resolve tailnet names. Off by
    # default; exposing services on the tailnet does not need it.
    # dns_config: true
```

Credentials are stored in OpenBAO at `foundry-core/tailscale` with keys
`client_id` and `client_secret`. If they are absent from both the config and
OpenBAO, installation fails with a link to the documentation above.

### Installing

```bash
foundry component install tailscale
```

Idempotent, and it converges onto an operator that was installed outside
Foundry rather than failing on the existing Helm release. Converging replaces
the release's Helm values with the settings in `stack.yaml`, rewrites the
`operator-oauth` secret, and without `--version` (or `version` in the config)
moves the operator to the newest chart.

### Upgrading

To change only the operator's version, preview the upgrade and then run it:

```bash
foundry component upgrade tailscale --version 1.106.5 --dry-run
foundry component upgrade tailscale --version 1.106.5
```

The release keeps the values it already has, and `stack.yaml` is not applied.
Foundry does not write the OAuth secret or create a Connector or DNSConfig.

The upgrade stops, with instructions, if the release passes OAuth credentials as
Helm values (Helm would write them back over the live secret), pins the operator
image, is already on a newer version, or has an unfinished Helm operation. A
pinned proxy image (`proxyConfig.image`) does not stop it, but those proxies
stay on the pinned version.

If `stack.yaml` sets `version`, update it too, or the next
`foundry component install tailscale` moves the operator back.

### Checking state

```bash
foundry component tailscale health
```

```
Tailscale integration

  Operator:  deployed
  Address:   operator.tail-scale.ts.net

  Ingress:
    ✓ kei/kei-web                              kei-web.tail-scale.ts.net
    ✗ kei/kei-oidc                             no address assigned
```

Exits non-zero when the operator is not deployed or an ingress is not serving,
so it can be used as a check. An ingress with no assigned address means the
operator has not finished provisioning its proxy, or the proxy is failing.

### Exposing a service

Set the ingress class to `tailscale`:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: my-app
spec:
  ingressClassName: tailscale
  defaultBackend:
    service:
      name: my-app
      port:
        number: 80
```

The operator provisions a proxy and publishes its tailnet hostname on the
ingress status, which is what `tailscale health` reports.

### Resolving tailnet names from pods

Pods resolve names through the cluster's CoreDNS, which does not know the
tailnet. To let them resolve `*.ts.net` names, set the tailnet's MagicDNS
domain (shown under DNS in the Tailscale admin console):

```yaml
components:
  tailscale:
    tailnet_domain: tail1234.ts.net
    # Optional: the resolver to forward to (default: 100.100.100.100, MagicDNS)
    # tailnet_dns: 100.100.100.100
```

`foundry component install tailscale` then writes a server block forwarding
that domain to the resolver into the `tailnet.server` key of the
`kube-system/coredns-custom` ConfigMap, which k3s's CoreDNS imports. It is off
unless `tailnet_domain` is set, and it requires tailscaled on every node, since
100.100.100.100 is answered by the node's own tailscaled.

Only the `tailnet.server` key is written, with server-side apply, so other keys
in `coredns-custom` are kept. Removing `tailnet_domain` later does not delete
the key. `component upgrade` never changes it; re-run
`foundry component install tailscale` to apply a change.

Pods on Alpine (musl) also need sane search domains: a stray search domain such
as `example.com` in the tailnet's DNS settings can break their lookups.

## Troubleshooting

### Remote kubectl times out

Check what the kubeconfig points at:

```bash
grep server: ~/.foundry/kubeconfig
```

A VIP address means remote clients depend on the VIP subnet route. Either fix
the route to the active VIP holder, or set `tailscale_address` on the control
plane and run `foundry component install k3s`.

### Cross-node pod traffic fails for one node

Compare each node's InternalIP against its Flannel public-IP annotation:

```bash
kubectl get nodes -o custom-columns=\
NAME:.metadata.name,\
FLANNEL:.metadata.annotations.flannel\\.alpha\\.coreos\\.com/public-ip
```

A node advertising the VIP has Flannel on the VIP's interface. Run
`foundry cluster network --dry-run`, then `foundry cluster network`; see
[VIP network conversion](vip-network-isolation.md).

### An ingress shows no address

The operator has not provisioned its proxy. Check the operator's own logs and
the proxy pods in the `tailscale` namespace, and confirm the OAuth client still
has the required scopes and its ACL tags are authorized.

## References

- [VIP network conversion](vip-network-isolation.md)
- [Tailscale Kubernetes operator](https://tailscale.com/kb/1236/kubernetes-operator)
- [Tailscale subnet routers](https://tailscale.com/kb/1019/subnets)
- [RFC 6598 — Shared Address Space (CGNAT)](https://www.rfc-editor.org/rfc/rfc6598)

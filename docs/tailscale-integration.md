# Tailscale Integration

Foundry uses Tailscale for **external access to the cluster** — remote `kubectl`,
ingress, and administration — while all internal cluster traffic stays on the
physical LAN.

Treat the cluster as though there is no LAN to reach it from: everything coming
from outside arrives over the tailnet.

## The rule

**Cluster-internal networks never go on the tailnet.**

Pod addresses, Service ClusterIPs, and the API VIP are internal to the cluster
data plane. Advertising any of them as a Tailscale subnet route puts cluster
traffic on the overlay, which is the failure mode this integration exists to
avoid. Foundry will not do it, and you should not configure it by hand.

See [K3s network planes](./network-planes.md) for the full model. In short:

| Plane | Purpose | Carried by |
|---|---|---|
| Node underlay | Node identity, Flannel VXLAN underlay | `node_ip`, `flannel_interface` |
| Pod network | Pod-to-pod traffic | Flannel over the node underlay |
| Service network | ClusterIPs, including in-cluster DNS | kube-proxy |
| API VIP | Stable API endpoint for in-cluster clients, HA failover | kube-vip, **never on the tailnet** |
| Tailscale | Remote kubectl, ingress, administration | Tailscale operator |

The node underlay is the LAN by default. `cluster.network_substrate: tailscale`
moves it to the tailnet for clusters whose nodes have no shared layer 2; see
[K3s network planes](./network-planes.md#substrate-selection) for the trade-offs.
This is independent of the operator, which exposes *services* and never carries
pod-to-pod traffic in either mode.

### Why the API VIP stays internal

kube-vip assigns the VIP as a secondary address on a node's LAN interface. If
that node's K3s configuration does not pin `node_ip` and `flannel_interface`,
Flannel can select the VIP as the node's VXLAN endpoint — an address the other
nodes cannot reach coherently. Cross-node pod traffic involving that node then
fails while the remaining nodes stay healthy.

Foundry guards against this at four layers, so a misconfiguration fails loudly
rather than silently breaking the overlay:

- Foundry does not deploy kube-vip at all for a single control plane, where the
  VIP provides no failover. This removes the collision at its source: there is
  no second address on the interface to select.
- `Host.K3sNodeIP()` refuses to infer a node IP from a CGNAT (`100.64.0.0/10`)
  address and requires an explicit `node_ip`.
- `ResolveNodeNetwork` refuses an empty `node_ip`, refuses `node_ip == VIP`,
  derives the Flannel interface from the node IP, and then enumerates that
  interface's addresses and refuses to converge if the VIP is among them.
  Pinning by interface *name* alone is not enough: K3s resolves the name to
  whichever address it picks, so the VIP must be excluded by address.
- `ValidateFlannelPublicIPs` reads each node's
  `flannel.alpha.coreos.com/public-ip` after installation, rejects it if it
  equals the VIP or differs from the configured node IP, and verifies another
  node can reach it.

## Host configuration

Each cluster host carries three distinct addresses. They are not
interchangeable.

```yaml
hosts:
  - hostname: blue1
    address: 192.168.1.185          # SSH/management address Foundry connects to
    node_ip: 192.168.1.185          # LAN address K3s and Flannel use
    flannel_interface: enp1s0       # interface that owns node_ip
    tailscale_address: 100.81.89.62 # tailnet address for remote access
    roles: [cluster-control-plane]

  - hostname: blue2
    address: 192.168.1.97
    node_ip: 192.168.1.97
    flannel_interface: enp1s0
    tailscale_address: 100.125.196.1
    roles: [cluster-worker]

cluster:
  vip: 10.0.0.11                    # internal only; never advertised on Tailscale
```

`tailscale_address` is used for two things and nothing else:

1. It is added to the API server's TLS SANs, so a remote client can present it.
2. It becomes the server URL in the generated kubeconfig.

It is never used as a node address, an advertise address, or a Flannel endpoint.

## Remote kubectl

With `tailscale_address` set on a control plane host, Foundry points the
kubeconfig at it:

```
server: https://100.81.89.62:6443
```

Without one, the kubeconfig falls back to the API VIP, which is only reachable
from the cluster LAN. `foundry stack validate` warns when a control plane host
has no `tailscale_address`.

### Repairing an existing cluster

Adding `tailscale_address` to `stack.yaml` does not by itself update a
kubeconfig that was generated earlier. Converge it:

```bash
foundry component install k3s --all-nodes
```

This re-points the stored kubeconfig and exports it to `~/.foundry/kubeconfig`.
It is idempotent — a kubeconfig already using the right endpoint is reported
unchanged. Verify:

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

A `192.168.x` or VIP address means the endpoint was never converged — set
`tailscale_address` and run `foundry component install k3s --all-nodes`.

### Cross-node pod traffic fails for one node

Compare each node's Flannel endpoint against its configured LAN address:

```bash
kubectl get nodes -o custom-columns=\
NAME:.metadata.name,\
FLANNEL:.metadata.annotations.flannel\\.alpha\\.coreos\\.com/public-ip
```

Every value must be that node's `node_ip`. A node advertising the VIP or a
`100.x` address has lost its network identity; add `node_ip` and
`flannel_interface` to `stack.yaml` and run
`foundry component install k3s --all-nodes`.

### An ingress shows no address

The operator has not provisioned its proxy. Check the operator's own logs and
the proxy pods in the `tailscale` namespace, and confirm the OAuth client still
has the required scopes and its ACL tags are authorized.

### Worker nodes cannot join

Node joins use the LAN, not Tailscale. Confirm `node_ip` is set for every host
and that the nodes can reach each other on the LAN. A join failure against a
`100.x` address means an address was configured in the wrong plane.

## Migrating from a VIP-on-Tailscale setup

Earlier guidance advertised the API VIP as a Tailscale subnet route and used
`100.x` node addresses with `allow_cgnat_vip: true`. That puts cluster traffic
on the overlay and can break Flannel. Foundry no longer generates that topology,
and the guards described above now reject the node-addressing part of it.

To migrate:

1. Give every cluster host an explicit `node_ip` (its LAN address) and
   `flannel_interface`.
2. Move each host's `100.x` address from `address`/`node_ip` to
   `tailscale_address`.
3. Withdraw any VIP subnet route advertisement
   (`tailscale up --advertise-routes=` without the VIP) and remove the
   corresponding route approval in the Tailscale admin console.
4. Run `foundry component install k3s --all-nodes`.
5. Confirm every node's Flannel public IP equals its `node_ip`, then test
   cross-node pod traffic and remote kubectl.

`allow_cgnat_vip` remains a supported flag: it relaxes VIP *format* validation
so a `100.64.0.0/10` address is accepted. It is only needed when the VIP itself
is a CGNAT address, which the topology above avoids. A VIP on the LAN does not
need it.

Back up the K3s datastore before step 4. If a node loses connectivity, restore
that node's previous configuration and revalidate before continuing to the next.

## References

- [K3s network planes](./network-planes.md)
- [Tailscale Kubernetes operator](https://tailscale.com/kb/1236/kubernetes-operator)
- [Tailscale subnet routers](https://tailscale.com/kb/1019/subnets)
- [RFC 6598 — Shared Address Space (CGNAT)](https://www.rfc-editor.org/rfc/rfc6598)

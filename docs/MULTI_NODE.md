# Multi-node clusters

A vmlet cluster is **one shared OVN Northbound/Southbound control plane with N
data-plane nodes**. Every node runs its own `vmlet-http` and its own OVN chassis
(`ovn-controller`), and all of them point at the same
`MICROVM_OVN_NB_ENDPOINT`. A VPC is a logical switch in that shared NB, so two
VMs on different nodes share L2 over geneve without any extra peering.

One node acts as the **front door**. It keeps the node registry, heartbeats the
peers, decides where a new VM goes, and proxies that VM's API calls to the node
that owns it. Every node can be a front door; in practice you point your panel
at one.

## Node identity and configuration

| Variable | Meaning | Default |
|---|---|---|
| `MICROVM_NODE_ID` | This node's identity in the cluster. | `MICROVM_NODE_DOMAIN`, else `local-node` |
| `MICROVM_NODE_ENDPOINT` | URL peers use to reach this node. | `http://<node domain or 127.0.0.1>:<port>` |
| `MICROVM_PEER_NODES` | `id=endpoint,id2=endpoint2` — peers to register at startup. | empty |
| `MICROVM_MIGRATION_TOKEN` | Shared node-to-node secret, also used for registry heartbeats and proxied calls. | empty (peer auth off) |
| `MICROVM_NODE_HEARTBEAT_SEC` | Heartbeat interval. | `15` |
| `MICROVM_SERVICE_TEMPLATE` | systemd unit template prefix. | `firecracker-vm@` |
| `MICROVM_WORK_DIR` | Per-node state (its own `vms-state.db`). | `./work` |
| `MICROVM_OVN_GATEWAY_CHASSIS` | Comma-separated chassis names, in failover order, that may host a VPC gateway. Defaults to this host's chassis. | local chassis |

Two vmlet processes on one host **must** have different `MICROVM_WORK_DIR`,
`PORT` and `MICROVM_SERVICE_TEMPLATE`. Otherwise they install the same systemd
unit and start each other's VMs.

A node is **online** when its last heartbeat is under 45 s old. A peer that
stops answering stays registered and simply reads offline; it comes back when
the process does.

## API

| Endpoint | Purpose |
|---|---|
| `GET /nodes` | This node plus every peer, with capacity and `online`. |
| `POST /nodes` | Register a peer: `{"id":"node-b","endpoint":"http://10.0.0.2:8081","token":"…"}`. Token defaults to `MICROVM_MIGRATION_TOKEN`. |
| `DELETE /nodes/{id}` | Remove a peer from the registry. Does not touch its VMs. |
| `GET /node/info` | This node's self-report (what peers heartbeat). |
| `POST /vms` with `node_id` | Pin the VM to a node. Without it, the least-allocated node with capacity wins. |
| `POST /vms` with `spread_group` | Prefer the node with the fewest VMs in the same group, then least-allocated. Distributes a set of VMs across nodes. |

Everything under `/vms/{id}/…` — start, stop, delete, console, console input,
logs, floating IPs, port forwards, stats — is proxied to the owning node, so a
caller only ever talks to the front door.

## How placement and proxying work

* **Placement** picks the candidate with the lowest memory-utilisation ratio
  among nodes that have capacity. With `spread_group`, the node hosting the
  fewest members of that group wins first, and utilisation only breaks ties. A
  node with unknown capacity is not excluded (a failed probe must not blacklist
  a node forever). This node is always a candidate, so a cluster of one behaves
  exactly like a standalone server.
* **Shadow records.** When the front door places a VM elsewhere it stores a
  shadow record (`node_id` set, `auto_start` false). That is what makes the VM
  appear in `GET /vms` and lets the proxy find its owner without asking every
  peer on every request. A shadow is never booted locally: `autoStartVMs` and
  the status sync both skip VMs this node does not own.
* **Shadow cleanup.** A proxied `DELETE /vms/{id}` retires the shadow; a `404`
  from the owner during a list does the same, so deleted VMs do not linger.
* **Loops.** A proxied request carries `X-Vmlet-Forwarded: 1`. A node that sees
  it serves locally and never proxies again, so two front doors cannot bounce a
  request between themselves.
* **VPC replication.** The NB is shared, but each node keeps its own network
  rows (CIDR, gateway, DNS) to allocate addresses from. Creating a VPC on the
  front door pushes it to every peer, and registering a peer pushes all
  existing VPCs to it. Deleting a VPC or one of its subnets is replicated too,
  so a peer does not keep serving a network that no longer exists.
* Asking for a network a node does not know is an **error**, not a silent
  fallback to `default`. (It used to attach the VM to `vm-default` with an
  address from a different subnet.)

## Verified on a two-node laptop cluster

Two processes on one host, one OVN chassis, shared NB:

```
laptop-a  :8080  /opt/vmlet/data    firecracker-vm@     (front door)
laptop-b  :8081  /opt/vmlet/data-b  firecracker-vm-b@
```

* `GET /nodes` showed both online with live capacity.
* `POST /vms {"node_id":"laptop-b", …}` created `node-b-vm-2` on B, in the same
  VPC as A's VMs: it got **10.90.0.8** in `lab-alpha` (10.90.0.0/24).
* East-west both ways, 3/3: `lab-vm-6` (A, 10.90.0.7) ↔ `node-b-vm-2` (B, 10.90.0.8).
* Console through the front door: `POST /vms/node-b-vm-2/console/input` and
  offset-polled `GET /console` returned the guest's own output.
* Floating IP through the front door: attach → 3/3 inbound pings and a real SSH
  handshake; detach → 100 % loss to 1.1.1.1; re-attach → 2/2. So a VPC still has
  no internet until it gets a floating IP, on every node.
* Automatic placement (no `node_id`) chose the emptier node.
* Gateway HA: both VPCs have an `HA_Chassis_Group`, their external router ports
  reference it, and no router carries `options:chassis`. Floating IPs on both
  nodes still answered inbound pings and completed an SSH handshake.
* Spread placement: three VMs with the same `spread_group` landed two on B and
  one on A (balanced for two nodes), then were deleted.
* After restarting both services the VM was still running on B, the proxy and
  console still worked, and A never tried to boot a second copy.

**Limit of that test:** both processes share one OVN chassis, so the geneve
cross-host transport itself is not exercised. That needs two real hosts (or two
OVS instances in separate network namespaces).

## Not done yet

* **Gateway failover is untested across real chassis.** The HA group is built
  and referenced, and a one-member group works (verified live), but both laptop
  processes share one OVN chassis. Proving OVN actually moves the gateway needs
  a second host — deliberately not done here because production nodes were off
  limits.
* **Live migration** between cluster nodes uses the existing
  `internal/migration` transport; it is not wired into placement.
* Spread placement counts the VMs this front door knows about (local VMs plus
  shadow records for remote ones). A VM created directly on a peer, bypassing
  the front door, is invisible to the next placement decision.
* `GET /vms` fetches remote VMs from their owners, so a cluster with many
  remote VMs makes one HTTP call per remote VM per list.

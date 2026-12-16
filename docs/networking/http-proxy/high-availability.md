# High availability

The HTTP proxy cluster has 1 to 5 nodes in one region. Each node serves traffic from its local route map. Existing routes keep working when the cluster cannot accept a new route change. One elected leader orders changes and sends them to peers before it reports success.

Atlas manages the nodes, Domain Name System (DNS) records, peer membership, certificates, and cluster passwords. See the [control daemon guide](control-daemon.md) for the public API.

Peers talk over the VM mesh. Atlas writes each peer name with its mesh address into `/etc/hosts` on every node.

## Addresses and health

Atlas publishes node, regional, and wildcard names in that order. [Proxy provisioning](provisioning.md#which-dns-names-atlas-publishes) lists their records and TTLs. Peers use stable node addresses. Public clients use regional DNS.

Route 53 normally removes an unhealthy node from its answers. If all nodes are unhealthy, Route 53 returns all records. See [Multivalue answer routing](https://docs.aws.amazon.com/Route53/latest/DeveloperGuide/routing-policy-multivalue.html).

## State

Each node stores the site map, domain map, blocked clients, election term, last vote, last operation ID, and generation. The file is `/var/lib/nginx/cluster-state.json`.

A node appends each change and each vote to a log file next to the snapshot, such as `cluster-state.json.42-<operation ID>.log`. After 10,000 log records, or after a full map replacement, the node writes a new snapshot and starts an empty log. At start, the node loads the snapshot and then applies the log.

The generation increases for each change. The operation ID identifies a change when 2 snapshots have the same generation.

## Leader election

A follower starts an election after its leader heartbeats stop. The election timeout is a random value from 1000 ms through 1500 ms.

A candidate needs a majority of votes. Each voter compares the candidate's term and generation with its local values.

The leader sends a heartbeat every 100 ms. It becomes a follower if a heartbeat response shows a higher term, or when no majority acknowledges its heartbeats for 1000 ms. One slow heartbeat round does not end the leadership.

## Write path

```mermaid
sequenceDiagram
    participant Client as Central or Atlas
    participant Node as Any ready node
    participant Leader
    participant Peers as Other nodes
    Client->>Node: Route change
    Node->>Leader: Forward, if this node is a follower
    Leader->>Leader: Validate, apply, next generation
    Leader->>Peers: Send the change
    Peers-->>Leader: Acknowledge
    Leader-->>Node: Enough acknowledgements
    Node-->>Client: Success
```

Any ready node accepts a route change. A follower forwards the change to the leader and waits up to 61.4 s. This covers one batch and one snapshot repair of a peer.

The leader applies the change locally and assigns the next generation. It collects the changes that arrive while a batch is in progress, and handles up to 100 changes as one batch. It writes the batch to its log with one disk sync and sends it to all other nodes at the same time.

Each peer request has a timeout of 200 ms plus 5 ms for each change in the batch. The leader returns success only after it receives the required acknowledgements.

When 500 changes wait for the leader, it rejects new changes with `503`, `retryable: true` and `Retry-After: 1`. Clients must wait and send the change again.

A rejected change keeps the leader status, such as `409`. A follower returns `503` when it cannot reach the leader, and `502` when the cluster password fails.

| Configured nodes | Required acknowledgements | Unavailable nodes allowed |
| ---------------- | ------------------------- | ------------------------- |
| 1                | 1                         | 0                         |
| 2                | 2                         | 0                         |
| 3                | 3                         | 0                         |
| 4                | 3                         | 1                         |
| 5                | 3                         | 2                         |

The acknowledgement count includes the leader. Thus, a 5-node cluster continues to accept writes while 2 nodes are unavailable.

A successful response can leave an unavailable node behind. The leader sends its snapshot, compressed with gzip, when the node rejects the next batch. A node that makes no progress for 5 s also downloads the leader snapshot.

A `503` response can mean that some nodes applied the change. Send the same route change again because every route change is safe to repeat.

## Node start and recovery

A node first loads its stored snapshot and applies it to OpenResty. It then asks all configured peers for their status.

The node selects the available peer with the highest generation. It downloads that snapshot when the peer generation is higher than its generation.

Atlas does not send route state to a new node.

The readiness route returns `503` until the node has synchronized and knows a leader. Atlas uses it before it publishes a new node. Route 53 checks `/healthz`, so a node can keep serving its existing maps during a write outage.

## Authentication

Peers use the regional password in `X-Atlas-Cluster-Password`. Public route clients use a Bearer password or a signed token. [Control daemon authentication](control-daemon.md#authentication) defines access rules. [proxy provisioning](provisioning.md#how-configuration-stays-current) owns password rotation.

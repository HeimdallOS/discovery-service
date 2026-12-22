# discovery-service

An open-source cluster discovery service for HeimdallOS and Talos Linux nodes, licensed under Apache-2.0.

## Why it exists

HeimdallOS and Talos Linux nodes find each other through a discovery service. Each node publishes a short record about itself: its addresses, its KubeSpan public key and the endpoints where other nodes can reach it. Each node also watches the records of the other members of its cluster. KubeSpan, the WireGuard mesh between nodes, and `talosctl get members` rely on this information.

By default, nodes use the hosted service at `discovery.talos.dev`. This project is an independent server for the same protocol, so you can run discovery inside your own infrastructure: in an air-gapped network, in a region without access to the hosted service, or simply under your own control.

The server implements the `Cluster` gRPC service defined in [siderolabs/discovery-api](https://github.com/siderolabs/discovery-api), which it uses as an unmodified Go dependency. It is tested with the client library that nodes use, [siderolabs/discovery-client](https://github.com/siderolabs/discovery-client).

## How it works

Nodes encrypt their records with a key derived from the cluster secret before sending them, so the server stores opaque blobs and cannot read them. The server keys these blobs by cluster ID and affiliate (node) ID.

- `Hello` returns the client IP address as the server sees it. Nodes use it as their public address for KubeSpan. The server never redirects clients to another instance.
- `AffiliateUpdate` creates or updates a node record. New endpoints are merged with the stored ones, and every record and endpoint expires after the TTL sent in the request (nodes send 30 minutes and refresh the data every 15 minutes).
- `AffiliateDelete` removes a record; nodes call it when they leave the cluster.
- `List` returns the current records of a cluster.
- `Watch` sends a snapshot of the cluster and then streams every update and deletion.

The state is kept in memory. A background task removes expired records every minute. With `--snapshot-path`, the server writes the state to a file every minute and on shutdown, and restores it on start, so a restart does not make nodes lose sight of each other while they wait for the next refresh.

Limits protect the server from misbehaving clients: the number of clusters, nodes per cluster, endpoints per node, watch streams per cluster, and the size of node records. A request that would exceed a limit fails with the gRPC code `RESOURCE_EXHAUSTED` and a message that names the limit, for example `cluster already has 1024 affiliates, the limit is 1024`. Malformed requests fail with `INVALID_ARGUMENT`.

## Running

Build and run locally:

```sh
go build -o discovery-service ./cmd/discovery-service
./discovery-service --listen-addr=:3000 --metrics-addr=:2122 --snapshot-path=./state.json
```

Or build the container image:

```sh
docker build -t discovery-service --build-arg VERSION=v0.1.0 .
docker run --rm -p 3000:3000 -p 2122:2122 discovery-service
```

The CI workflow publishes images to `ghcr.io/heimdallos/discovery-service` for every push to `main` (tag `main` and `latest`) and for every `v*` tag.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--listen-addr` | `:3000` | gRPC listen address. |
| `--metrics-addr` | `:2122` | HTTP listen address for `/metrics` (Prometheus) and `/healthz`. An empty value disables the HTTP server. |
| `--tls-cert-file` | | PEM certificate for the gRPC listener. TLS is enabled when both this flag and `--tls-key-file` are set. The files are re-read when they change, so renewed certificates are picked up without a restart. |
| `--tls-key-file` | | PEM private key for the gRPC listener. |
| `--client-ip-header` | | Request header with the client address set by a trusted reverse proxy, for example `x-real-ip` or `x-forwarded-for`. For a comma-separated list, the last address is used. When empty, the server uses the address of the TCP connection. |
| `--cluster-id` | | Accept only this cluster ID. Requests for other clusters fail with `PERMISSION_DENIED`, so a service that runs inside one cluster cannot be used by others. A snapshot restored on start brings back only this cluster. When empty, every cluster is accepted. |
| `--snapshot-path` | | File for state snapshots. When set, the state is restored from it on start. |
| `--snapshot-interval` | `1m` | Interval between snapshots. |
| `--gc-interval` | `1m` | Interval between removals of expired records. |
| `--max-request-size` | `262144` | Maximum size of one gRPC request in bytes. |
| `--max-clusters` | `10000` | Maximum number of clusters. |
| `--max-affiliates-per-cluster` | `1024` | Maximum number of nodes in one cluster. |
| `--max-endpoints-per-affiliate` | `64` | Maximum number of endpoints stored for one node. |
| `--max-watchers-per-cluster` | `1024` | Maximum number of open watch streams for one cluster. |
| `--max-affiliate-data-size` | `16384` | Maximum size of one encrypted node record in bytes. |
| `--max-total-bytes` | `0` | Memory budget in bytes for all clusters together. A request that would go over it fails with `RESOURCE_EXHAUSTED`, and clusters already stored keep working; a snapshot restored on start is loaded only up to the budget. `0` uses a quarter of the memory limit of the container, or 128 MiB when the container has no limit. |
| `--max-watchers` | `16384` | Maximum number of open watch streams for all clusters together. |
| `--max-affiliates-per-client` | `4096` | Maximum number of nodes that one client address may create, so that one client cannot use up the budget for everyone. An IPv6 client is counted by its /64 network. Nodes restored from a snapshot belong to no client. |
| `--max-ttl` | `1h` | Upper bound for the TTL requested by clients; longer TTLs are shortened to this value. |
| `--log-level` | `info` | Log level: `debug`, `info`, `warn` or `error`. Logs are written to stderr as JSON. |
| `--version` | | Print the version and exit. |

### Metrics

The `/metrics` endpoint exposes, among the standard Go and process metrics:

- `discovery_clusters`, `discovery_affiliates`, `discovery_endpoints`, `discovery_watchers`: the current size of the state;
- `discovery_state_bytes`: the estimated memory that the state takes, to compare with `--max-total-bytes`;
- `discovery_grpc_requests_total{method,code}` and `discovery_grpc_request_duration_seconds{method}`;
- `discovery_hello_requests_total{client_version}`;
- `discovery_limit_rejections_total{limit}`;
- `discovery_gc_removed_total{kind}`;
- `discovery_snapshot_duration_seconds` and `discovery_snapshot_errors_total`.

## Deploying to Kubernetes

[deploy/discovery-service.yaml](deploy/discovery-service.yaml) creates a namespace, a volume for snapshots, a single-replica Deployment and a Service:

```sh
kubectl apply -f deploy/discovery-service.yaml
```

Run exactly one replica. The state lives in the memory of one process, and two replicas behind one Service would each see only part of every cluster.

Nodes connect to the gRPC port, so it must be reachable from them. There are two ways to expose it.

**TLS at an ingress controller.** [deploy/ingress-nginx.yaml](deploy/ingress-nginx.yaml) publishes the service through ingress-nginx with a certificate from cert-manager. The ingress terminates TLS and forwards plain gRPC to the service. In this setup the server sees the address of the ingress controller, not of the node, so add `--client-ip-header=x-real-ip` to the container arguments. Otherwise every node would learn the ingress address as its public IP.

**TLS at the server.** Expose the Service through a `LoadBalancer` or `NodePort` that preserves the client address (`externalTrafficPolicy: Local`), mount a certificate from a Secret and pass `--tls-cert-file` and `--tls-key-file`.

Plain gRPC without TLS also works and is acceptable inside a trusted network: node records are encrypted end to end in any case, but TLS also protects the cluster ID and the metadata of the connection.

## Running inside a Talos cluster

The service can also run in the cluster that uses it, as a static pod on every control plane node, so the cluster needs no outside service to discover its members. [docs/talos-in-cluster.md](docs/talos-in-cluster.md) describes the machine configuration patches, the script that generates them and a test on a three-node control plane with KubeSpan.

## Pointing nodes at the service

Set the discovery service endpoint in the machine configuration of every node. The cluster ID and secret in `cluster.id` and `cluster.secret` stay as they are: all nodes of a cluster must share them.

With TLS (port 443 when the URL has no port):

```yaml
cluster:
  discovery:
    enabled: true
    registries:
      service:
        endpoint: https://discovery.example.com/
```

Without TLS, use the `http` scheme and the port of the service:

```yaml
cluster:
  discovery:
    enabled: true
    registries:
      service:
        endpoint: http://10.0.0.10:3000/
```

With `https`, nodes verify the server certificate against the system trust store, so the certificate must be issued by a public CA or by a CA that the nodes trust.

To apply the change to a running node, save one of these snippets as `discovery-patch.yaml` and patch the machine configuration:

```sh
talosctl -n 10.0.0.2 patch machineconfig --patch @discovery-patch.yaml
```

Then check that the nodes see each other:

```sh
talosctl -n 10.0.0.2 get members
talosctl -n 10.0.0.2 get affiliates
```

`get affiliates` lists the merged node records. The records received from the discovery service are also listed separately with IDs that start with `service/`:

```sh
talosctl -n 10.0.0.2 get affiliates --namespace cluster-raw
```

## Development

```sh
go vet ./...
go test -race ./...
```

The integration tests in `pkg/service` start the server on random local ports and drive it with the real `discovery-client` library: two nodes in one cluster discover each other, deletion and expiry propagate, TLS works, and a restarted server restores its state from the snapshot.

## Use as a Go library

The `pkg/service` package runs the whole service from Go code, which is how HeimdallOS embeds it in its control plane nodes:

```go
cfg := service.DefaultConfig()
cfg.ClusterID = clusterID
cfg.TLSCertFile, cfg.TLSKeyFile = "/run/discovery/tls.crt", "/run/discovery/tls.key"
cfg.SnapshotPath = "/var/lib/discovery/state.binpb"

err := service.Run(ctx, cfg, slog.Default(), nil)
```

`service.Run` blocks until the context is canceled, then writes a final snapshot and returns.

## License

Apache License 2.0, see [LICENSE](LICENSE).

The protocol definitions come from [siderolabs/discovery-api](https://github.com/siderolabs/discovery-api) and the tests use [siderolabs/discovery-client](https://github.com/siderolabs/discovery-client). Both are licensed under the Mozilla Public License 2.0 and are used as unmodified Go modules. Talos is a trademark of Sidero Labs, Inc.; this project is not affiliated with Sidero Labs.

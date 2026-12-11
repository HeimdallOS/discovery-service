# Running the discovery service inside a Talos cluster

A Talos node finds the other members of its cluster through a discovery service, and by default that service is the hosted one at `discovery.talos.dev`. This recipe moves it into the cluster: the discovery service runs as a static pod on every control plane node, and every node registers with all of them. The cluster then needs no connection to an outside service to form its KubeSpan mesh or to list its members, and it keeps working while one control plane node is down.

The recipe uses only machine configuration documents of Talos 1.14 and a script that generates a CA, a server certificate and two configuration patches. It was tested on a QEMU cluster of three control plane nodes and one worker with KubeSpan enabled; the commands and output below come from that test.

## What the patches change

[`deploy/talos/gen-patches.sh`](../deploy/talos/gen-patches.sh) takes the addresses of the control plane nodes and writes two patches. Both patches carry the documents that every node needs:

- a `TrustedRootsConfig` with the CA that signed the server certificate, so nodes accept it;
- one `DiscoveryServiceConfig` per control plane node. The first is named `default` and replaces the hosted service; the others are named `control-plane-2`, `control-plane-3` and so on. Talos starts one discovery client per document and merges what they return, so a node registers with every instance and sees the records from all of them;
- a `KubeSpanConfig` with `allowDownPeerBypass: true`. The next section explains why.

The control plane patch also writes the certificate and key to `/var/lib/discovery-service/tls` with `machine.files` and adds a `KubeStaticPodConfig` for the pod. The pod runs on the host network on port 3000, serves metrics and `/healthz` on port 2122, and keeps a snapshot of its state in `/var/lib/discovery-service/state.json`, so a restarted instance starts with the records it had.

The script does not enable KubeSpan; pass `--with-kubespan` to `talosctl gen config` or `talosctl cluster create`, or set `enabled: true` in your own `KubeSpanConfig`.

## Why the KubeSpan setting is needed

The discovery service now runs on nodes that are KubeSpan peers. By default KubeSpan sends traffic to a known peer through WireGuard even before the tunnel to that peer is up. When a new node registers, the control plane node learns its key from the service and from then on sends the answers of the service to the new node through the tunnel. The new node does not have the keys of the control plane yet, because it was about to receive them in those answers, so it never joins the mesh. In the test without this setting, `kubespanpeerstatuses` showed one control plane node `down` on every peer and its discovery client logged `hello failed ... context deadline exceeded` in a loop.

With `allowDownPeerBypass: true`, traffic to a peer whose tunnel is not up takes the direct path. The records are encrypted by the nodes before they reach the service and the connection uses TLS, so the direct path exposes nothing that the tunnel would protect. The setting does relax KubeSpan for all traffic to a peer that is down; if your network relies on KubeSpan for confidentiality, run the discovery service outside the cluster instead.

## Why the endpoints are node addresses

The endpoints must be addresses that stay on one node. A virtual IP that moves between control plane nodes, such as the shared address of a Talos VIP, breaks after the first failover. KubeSpan accepts packets from a peer only from the addresses that the peer published, and after the virtual IP moves, the nodes still assign it to the old holder. The answers of the new holder come from the virtual IP through the tunnel and are dropped. In the test this happened after a reboot of the node that held the VIP: the new holder had one record, every other node logged `hello failed`, and `curl` from the worker to the VIP on port 3000 timed out while the same request to the node address of the new holder succeeded.

A load balancer outside the cluster does not have this problem; you can pass its address as the only argument if you have one.

## Generate the patches

The script needs a POSIX shell and `openssl`. Pass the address of every control plane node; each becomes a subject alternative name of the certificate and an endpoint.

```console
$ OUT_DIR=discovery-tls recipe/gen-patches.sh 10.5.0.2 10.5.0.3 10.5.0.4
Creating a new CA in discovery-tls/ca.crt
Issuing a server certificate for IP:10.5.0.2,IP:10.5.0.3,IP:10.5.0.4
Certificate request self-signature ok
subject=CN=discovery-service
Wrote discovery-tls/controlplane-patch.yaml and discovery-tls/worker-patch.yaml
Keep discovery-tls/ca.key private: it signs the certificates that every node trusts.
```

The script keeps `ca.crt` and `ca.key` in `OUT_DIR` and reuses them on the next run, so you can renew the server certificate (365 days by default, set `DAYS` to change it) without changing what the nodes trust. `IMAGE` selects the container image and `PORT` the port.

Apply the patches when you generate the configuration:

```console
$ talosctl gen config my-cluster https://10.5.0.50:6443 --with-kubespan \
    --config-patch-control-plane @discovery-tls/controlplane-patch.yaml \
    --config-patch-worker @discovery-tls/worker-patch.yaml
```

The test used `talosctl cluster create dev` with the same patches:

```console
$ sudo talosctl cluster create dev --name disco --controlplanes 3 --workers 1 --use-vip --with-kubespan \
    --memory 3GiB --registry-mirror ghcr.io=http://10.5.0.1:5000 \
    --config-patch-control-plane @discovery-tls/controlplane-patch.yaml \
    --config-patch-worker @discovery-tls/worker-patch.yaml
```

The registry mirror served a locally built image of this repository; on a real cluster the nodes pull `ghcr.io/heimdallos/discovery-service:main`.

## Switch a running cluster

On a running cluster the order of the steps matters. `talosctl patch mc` changes the discovery endpoints at once, but Talos writes `machine.files` only during boot, so the static pod cannot start before its node reboots. If the patches replace the old endpoint right away, the patched nodes talk only to discovery services that are not running yet. They lose every other affiliate and, with it, every KubeSpan peer, while the unpatched nodes still route traffic to them through the tunnels. In the test that found this ([HeimdallOS/heimdall#54](https://github.com/HeimdallOS/heimdall/issues/54)), requests between patched and unpatched nodes timed out, and `talosctl reboot` could no longer reach the first control plane node.

Keep the old service until the new instances answer. Set `KEEP_ENDPOINT` to the endpoint that the cluster uses now; the script then adds it to both patches under the name `kept` and writes a third patch that removes it:

```console
$ OUT_DIR=discovery-tls KEEP_ENDPOINT=https://discovery.talos.dev/ recipe/gen-patches.sh 10.5.0.2 10.5.0.3 10.5.0.4
Creating a new CA in discovery-tls/ca.crt
Issuing a server certificate for IP:10.5.0.2,IP:10.5.0.3,IP:10.5.0.4
Certificate request self-signature ok
subject=CN=discovery-service
Wrote discovery-tls/controlplane-patch.yaml, discovery-tls/worker-patch.yaml and discovery-tls/drop-kept-endpoint.yaml
Keep discovery-tls/ca.key private: it signs the certificates that every node trusts.
$ cat discovery-tls/drop-kept-endpoint.yaml
apiVersion: v1alpha1
kind: DiscoveryServiceConfig
name: kept
$patch: delete
```

Then switch in three steps, so that no node is ever left without a discovery service that answers:

1. Apply the control plane patch to the control plane nodes and the worker patch to the workers with `talosctl patch mc`. The nodes keep registering with the old service and also try the new endpoints, which do not answer yet.
2. Reboot the control plane nodes one at a time, and wait until each one is back before you reboot the next. After its reboot the static pod on the node starts with its certificate.
3. When every instance runs and holds the records of all nodes (`discovery_affiliates` in the metrics on port 2122 equals the number of nodes), apply `drop-kept-endpoint.yaml` to every node.

The [migration guide on the HeimdallOS website](https://heimdallos.github.io/docs/how-to/move-from-talos/#switch-discovery-to-the-cluster-itself) shows this order on a cluster of three control plane nodes and one worker with KubeSpan, with the output of every step. A client sent a request to a service in that cluster every second during the switch, and none of them failed.

### `machine.files` in Talos v1.15

Talos v1.15 prints `WARNING: .machine.files is deprecated; use dedicated configuration documents instead` for the control plane patch, because the patch writes the certificate and key with `machine.files`. The field still works in v1.15. Its replacement in v1.15 is the `InlineDataVolumeConfig` document, which keeps files in memory and updates them without a reboot; such a volume is mounted by containers declared with `ContainerConfig`, a document that Talos v1.14 does not have. The recipe keeps `machine.files` while it supports Talos v1.14. A HeimdallOS cluster needs neither the files nor the static pod, because HeimdallOS runs the discovery service on its control plane nodes by itself ([HeimdallOS/heimdall#25](https://github.com/HeimdallOS/heimdall/issues/25)).

## Check that nodes use the in-cluster service

Every node has the three endpoints and none of the hosted service (the output of the other three nodes is the same and is left out):

```console
$ talosctl -n 10.5.0.2,10.5.0.3,10.5.0.4,10.5.0.5 get discoveryconfigs -o jsonpath='{.spec.serviceEndpoints}'
[
    {
        "endpoint": "10.5.0.2:3000",
        "insecure": false,
        "name": "default"
    },
    {
        "endpoint": "10.5.0.3:3000",
        "insecure": false,
        "name": "control-plane-2"
    },
    {
        "endpoint": "10.5.0.4:3000",
        "insecure": false,
        "name": "control-plane-3"
    }
]
$ kubectl -n kube-system get pods -l app.kubernetes.io/name=discovery-service -o wide
NAME                                     READY   STATUS    RESTARTS   AGE    IP         NODE                   NOMINATED NODE   READINESS GATES
discovery-service-disco-controlplane-1   1/1     Running   0          117s   10.5.0.2   disco-controlplane-1   <none>           <none>
discovery-service-disco-controlplane-2   1/1     Running   0          114s   10.5.0.3   disco-controlplane-2   <none>           <none>
discovery-service-disco-controlplane-3   1/1     Running   0          109s   10.5.0.4   disco-controlplane-3   <none>           <none>
```

Talos also learns members from the Kubernetes API, so `talosctl get members` alone does not prove that the discovery service works. Records that came from a discovery service have IDs that start with `service/` in the `cluster-raw` namespace (here and below, the ADDRESSES column is cut to fit the page):

```console
$ talosctl -n 10.5.0.5 get affiliates --namespace cluster-raw
NODE       NAMESPACE     TYPE        ID                                                     VERSION   HOSTNAME               MACHINE TYPE
10.5.0.5   cluster-raw   Affiliate   service/ZVSqam5vIwNzH4A4yqtX7UPVqtquBaCXmNeQX4tUYFf    1         disco-controlplane-3   controlplane
10.5.0.5   cluster-raw   Affiliate   service/fBevKXIgztmU0YTQaGDGnEPqDBUYkPdT3Jfkj0J7iQqB   1         disco-controlplane-2   controlplane
10.5.0.5   cluster-raw   Affiliate   service/lQXpb4fLZFiKiHeUEmB2gs21GFV3vtohx5P4VoFPbTfB   2         disco-controlplane-1   controlplane
$ talosctl -n 10.5.0.5 get members
NODE       NAMESPACE   TYPE     ID                     VERSION   HOSTNAME               MACHINE TYPE   OS
10.5.0.5   cluster     Member   disco-controlplane-1   2         disco-controlplane-1   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-controlplane-2   1         disco-controlplane-2   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-controlplane-3   1         disco-controlplane-3   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-worker-1         3         disco-worker-1         worker         Talos (v1.14.8)
```

All twelve KubeSpan connections are up (the output is shortened to the worker; the other three nodes show the same):

```console
$ talosctl -n 10.5.0.2,10.5.0.3,10.5.0.4,10.5.0.5 get kubespanpeerstatuses
NODE       NAMESPACE   TYPE                 ID                                             VERSION   LABEL                  ENDPOINT         STATE   RX        TX
10.5.0.5   kubespan    KubeSpanPeerStatus   c67vlNXhTRmM1rfnfkBEIFmhOBVo3SSoyKgIiN3vq0k=   8         disco-controlplane-1   10.5.0.2:51820   up      330932    195980
10.5.0.5   kubespan    KubeSpanPeerStatus   vqTTqAy4uXwu2OEtOWbMMzU/1jwoGt7VMWJ8tYPfbkk=   8         disco-controlplane-3   10.5.0.4:51820   up      154284    132556
10.5.0.5   kubespan    KubeSpanPeerStatus   vzlGLm352EfuGuZR+Qpz+BTZaStp4kb7gIWl9t0xXA0=   8         disco-controlplane-2   10.5.0.3:51820   up      420300    205768
```

Each instance holds the records of all four nodes and has a watch stream from each of them:

```console
$ for ip in 10.5.0.2 10.5.0.3 10.5.0.4; do echo "== $ip"; curl -s http://$ip:2122/metrics | grep -E "^discovery_(clusters|affiliates|watchers) |^discovery_hello_requests_total"; done
== 10.5.0.2
discovery_affiliates 4
discovery_clusters 1
discovery_hello_requests_total{client_version="v1.14.8"} 4
discovery_watchers 4
== 10.5.0.3
discovery_affiliates 4
discovery_clusters 1
discovery_hello_requests_total{client_version="v1.14.8"} 4
discovery_watchers 4
== 10.5.0.4
discovery_affiliates 4
discovery_clusters 1
discovery_hello_requests_total{client_version="v1.14.8"} 4
discovery_watchers 4
$ talosctl -n 10.5.0.5 logs controller-runtime | grep 'starting discovery client'
10.5.0.5: ... INFO starting discovery client {..., "name": "default", "endpoint": "10.5.0.2:3000", "insecure": false}
10.5.0.5: ... INFO starting discovery client {..., "name": "control-plane-2", "endpoint": "10.5.0.3:3000", "insecure": false}
10.5.0.5: ... INFO starting discovery client {..., "name": "control-plane-3", "endpoint": "10.5.0.4:3000", "insecure": false}
```

To show that no node contacted the hosted service, the test host captured every DNS query from the cluster network with `tcpdump` from before the nodes booted. The nodes looked up the time server and the image registries, and never `discovery.talos.dev`:

```console
$ grep -c 'discovery.talos.dev' dns.log
0
```

![The checks above, recorded on the test cluster](media/verify.gif)

## Restart an instance and reboot a control plane node

A restarted container restores its snapshot and has all four records again before the nodes refresh their data:

```console
$ talosctl -n 10.5.0.2 restart --namespace cri kube-system/discovery-service-disco-controlplane-1:discovery-service:69dd0825eb78
$ kubectl -n kube-system logs discovery-service-disco-controlplane-1
{"time":"2026-12-11T05:28:09.61195652Z","level":"INFO","msg":"starting discovery-service","version":"main-c6be236"}
{"time":"2026-12-11T05:28:09.62056131Z","level":"INFO","msg":"restored snapshot","path":"/data/state.json","affiliates":4}
{"time":"2026-12-11T05:28:10.522908858Z","level":"INFO","msg":"discovery service started","grpc":"[::]:3000","http":":2122","tls":true}
$ for ip in 10.5.0.2 10.5.0.3 10.5.0.4; do echo $ip $(curl -s -m5 http://$ip:2122/metrics | grep -E "^discovery_(affiliates|watchers) "); done
10.5.0.2 discovery_affiliates 4 discovery_watchers 4
10.5.0.3 discovery_affiliates 4 discovery_watchers 4
10.5.0.4 discovery_affiliates 4 discovery_watchers 4
```

While the first control plane node reboots, the other two instances keep the cluster together. Thirty seconds after the reboot started, the worker still lists all members, and its tunnels to the remaining control plane nodes are up:

```console
$ talosctl -n 10.5.0.2 reboot --wait=false
$ sleep 30
$ for ip in 10.5.0.2 10.5.0.3 10.5.0.4; do echo $ip $(curl -s -m5 http://$ip:2122/metrics | grep -E "^discovery_(affiliates|watchers) "); done
10.5.0.2
10.5.0.3 discovery_affiliates 4 discovery_watchers 4
10.5.0.4 discovery_affiliates 4 discovery_watchers 4
$ talosctl -n 10.5.0.5 get members
NODE       NAMESPACE   TYPE     ID                     VERSION   HOSTNAME               MACHINE TYPE   OS
10.5.0.5   cluster     Member   disco-controlplane-1   3         disco-controlplane-1   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-controlplane-2   1         disco-controlplane-2   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-controlplane-3   2         disco-controlplane-3   controlplane   Talos (v1.14.8)
10.5.0.5   cluster     Member   disco-worker-1         3         disco-worker-1         worker         Talos (v1.14.8)
```

When the node is back, its instance starts from the snapshot, the nodes reconnect to it after their retry interval, and every KubeSpan connection is up again, including the three from the rebooted node:

```console
$ for ip in 10.5.0.2 10.5.0.3 10.5.0.4; do echo $ip $(curl -s -m5 http://$ip:2122/metrics | grep -E "^discovery_(affiliates|watchers) "); done
10.5.0.2 discovery_affiliates 4 discovery_watchers 2
10.5.0.3 discovery_affiliates 4 discovery_watchers 4
10.5.0.4 discovery_affiliates 4 discovery_watchers 4
$ talosctl -n 10.5.0.2 get kubespanpeerstatuses
NODE       NAMESPACE   TYPE                 ID                                             VERSION   LABEL                  ENDPOINT         STATE   RX         TX
10.5.0.2   kubespan    KubeSpanPeerStatus   7JSh5mVUOau6o50YZ7zx8s8FYoVh428EokM/oHwy9mI=   3         disco-worker-1         10.5.0.5:51820   up      572        452
10.5.0.2   kubespan    KubeSpanPeerStatus   vqTTqAy4uXwu2OEtOWbMMzU/1jwoGt7VMWJ8tYPfbkk=   3         disco-controlplane-3   10.5.0.4:51820   up      15357560   431308
10.5.0.2   kubespan    KubeSpanPeerStatus   vzlGLm352EfuGuZR+Qpz+BTZaStp4kb7gIWl9t0xXA0=   3         disco-controlplane-2   10.5.0.3:51820   up      855280     218668
```

![Restart and reboot, recorded on the test cluster](media/restart.gif)

The full recordings are in [`docs/media`](media): `1-create.cast` (generating the patches and creating the cluster), `2-verify.cast` and `3-restart.cast`. Play them with `asciinema play`.

## Limits

- The first control plane node of a new cluster forms etcd before any discovery service runs. This is how Talos bootstraps anyway: discovery is not needed to bootstrap etcd, only to build the KubeSpan mesh and the member list afterwards.
- When all control plane nodes are down, no node can register or receive new records. The KubeSpan tunnels that are already up stay up, and a node that boots in this state joins the mesh once a control plane node is back.
- Adding or replacing a control plane node means a new endpoint document and a certificate with its address on every node. Generate the patches again with the new list; the CA stays the same.
- Rotate the server certificate before it expires: run the script again, apply the new control plane patch and reboot the control plane nodes one at a time, because Talos writes `machine.files` only during boot. The other instances serve the cluster while one node reboots.

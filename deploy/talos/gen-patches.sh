#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Copyright The HeimdallOS Authors.
#
# Generates a CA and a server certificate for a discovery service that runs
# as a static pod on the control plane nodes of a Talos cluster, and renders
# two machine configuration patches that use them:
#
#   controlplane-patch.yaml  the static pod, its certificate and key, the CA,
#                            the discovery service endpoints and a KubeSpan setting
#   worker-patch.yaml        the CA, the discovery service endpoints and the
#                            KubeSpan setting
#
# With KEEP_ENDPOINT set, both patches also keep that endpoint, the service
# the cluster uses now, under the name kept, and a third patch removes it:
#
#   drop-kept-endpoint.yaml  deletes the kept endpoint once every in-cluster
#                            instance runs
#
# Usage:
#
#   gen-patches.sh ADDRESS...
#
# Every ADDRESS is the IP address or host name of one control plane node.
# Every node registers with the service on each of them, so the nodes still
# find each other while one control plane node is down. An argument that parses
# as an IP address becomes an IP SAN of the certificate, anything else a DNS SAN.
#
# Do not pass a virtual IP that moves between KubeSpan peers. KubeSpan accepts
# traffic from a peer only from the addresses that peer published, and after
# the virtual IP moves, the new holder answers from an address that the other
# nodes still assign to the old holder, so its answers are dropped.
#
# Environment variables:
#
#   OUT_DIR  where to write the files (default: ./discovery-tls)
#   PORT     the port of the service (default: 3000)
#   IMAGE    the container image (default: ghcr.io/heimdallos/discovery-service:main)
#   DAYS     validity of the server certificate in days (default: 365)
#   KEEP_ENDPOINT
#            the endpoint that a running cluster uses now, for example
#            https://discovery.talos.dev/ (default: none). Set it when you
#            patch a running cluster: the static pod starts only after the
#            node reboots, and until then the nodes need the old service to
#            keep their KubeSpan peers. See docs/talos-in-cluster.md.
#
# An existing ca.crt and ca.key in OUT_DIR are reused, so running the script
# again renews the server certificate without changing the CA that nodes trust.

set -eu

if [ "$#" -lt 1 ]; then
	echo "usage: $0 ADDRESS..." >&2
	exit 2
fi

OUT_DIR=${OUT_DIR:-./discovery-tls}
PORT=${PORT:-3000}
IMAGE=${IMAGE:-ghcr.io/heimdallos/discovery-service:main}
DAYS=${DAYS:-365}
KEEP_ENDPOINT=${KEEP_ENDPOINT:-}

mkdir -p "$OUT_DIR"
cd "$OUT_DIR"

is_ip() {
	case $1 in
	*:*) return 0 ;; # IPv6
	*[!0-9.]*) return 1 ;;
	*.*.*.*) return 0 ;;
	*) return 1 ;;
	esac
}

# Collect the subject alternative names.
sans=""
for name in "$@"; do
	if is_ip "$name"; then
		entry="IP:$name"
	else
		entry="DNS:$name"
	fi

	case ",$sans," in
	*",$entry,"*) ;;
	*) sans="${sans:+$sans,}$entry" ;;
	esac
done

if [ ! -f ca.key ] || [ ! -f ca.crt ]; then
	echo "Creating a new CA in $OUT_DIR/ca.crt"
	openssl ecparam -name prime256v1 -genkey -noout -out ca.key
	openssl req -x509 -new -key ca.key -sha256 -days 3650 \
		-subj "/CN=discovery-service CA" \
		-addext "basicConstraints=critical,CA:TRUE" \
		-addext "keyUsage=critical,keyCertSign,cRLSign" \
		-out ca.crt
else
	echo "Reusing the CA in $OUT_DIR/ca.crt"
fi

echo "Issuing a server certificate for $sans"
openssl ecparam -name prime256v1 -genkey -noout -out tls.key
openssl req -new -key tls.key -subj "/CN=discovery-service" -out tls.csr

cat >tls.ext <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=$sans
EOF

openssl x509 -req -in tls.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
	-days "$DAYS" -sha256 -extfile tls.ext -out tls.crt
rm -f tls.csr tls.ext ca.srl
chmod 600 ca.key tls.key

# indent FILE N prints FILE with every line indented by N spaces.
indent() {
	sed "s/^/$(printf '%*s' "$2" '')/" "$1"
}

# The documents that every node gets: trust in the CA, the endpoints and the
# KubeSpan setting.
common_documents() {
	cat <<EOF
apiVersion: v1alpha1
kind: TrustedRootsConfig
name: discovery-service-ca
certificates: |
$(indent ca.crt 2)
EOF
	# One endpoint per control plane node. The first one replaces the
	# document named default, which points to the hosted service.
	n=0
	for address in "$@"; do
		n=$((n + 1))
		if [ "$n" -eq 1 ]; then
			name=default
		else
			name=control-plane-$n
		fi

		# An IPv6 address needs brackets in a URL.
		case $address in
		*:*) host="[$address]" ;;
		*) host=$address ;;
		esac

		cat <<EOF
---
apiVersion: v1alpha1
kind: DiscoveryServiceConfig
name: $name
endpoint: https://$host:$PORT/
EOF
	done
	if [ -n "$KEEP_ENDPOINT" ]; then
		cat <<EOF
---
# The service the cluster used before. Nodes keep registering with it until
# the in-cluster instances run; drop-kept-endpoint.yaml removes it.
apiVersion: v1alpha1
kind: DiscoveryServiceConfig
name: kept
endpoint: $KEEP_ENDPOINT
EOF
	fi
	cat <<EOF
---
# The discovery service runs on KubeSpan peers. By default KubeSpan sends
# traffic to a peer through WireGuard even before the tunnel is up, so a node
# that has not received the keys of the control plane yet would never receive
# them. With this setting, traffic to such a peer takes the direct path until
# its tunnel is up. The setting does not enable KubeSpan.
apiVersion: v1alpha1
kind: KubeSpanConfig
allowDownPeerBypass: true
EOF
}

common_documents "$@" >worker-patch.yaml

{
	common_documents "$@"
	cat <<EOF
---
# The kubelet sees only part of /etc, so the certificate and key go to /var,
# where Talos writes them on boot.
machine:
  files:
    - path: /var/lib/discovery-service/tls/tls.crt
      permissions: 0o644
      op: create
      content: |
$(indent tls.crt 8)
    - path: /var/lib/discovery-service/tls/tls.key
      permissions: 0o600
      op: create
      content: |
$(indent tls.key 8)
---
apiVersion: v1alpha1
kind: KubeStaticPodConfig
name: discovery-service
pod:
  apiVersion: v1
  kind: Pod
  metadata:
    name: discovery-service
    namespace: kube-system
    labels:
      app.kubernetes.io/name: discovery-service
  spec:
    hostNetwork: true
    priorityClassName: system-node-critical
    securityContext:
      # The key is owned by root with mode 0600. The process runs as root
      # to read it, with every capability dropped.
      runAsUser: 0
      runAsGroup: 0
      seccompProfile:
        type: RuntimeDefault
    containers:
      - name: discovery-service
        image: $IMAGE
        args:
          - --listen-addr=:$PORT
          - --metrics-addr=:2122
          - --tls-cert-file=/data/tls/tls.crt
          - --tls-key-file=/data/tls/tls.key
          - --snapshot-path=/data/state.json
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities:
            drop: [ALL]
        livenessProbe:
          httpGet:
            path: /healthz
            port: 2122
        resources:
          requests:
            cpu: 10m
            memory: 32Mi
          limits:
            memory: 256Mi
        volumeMounts:
          - name: data
            mountPath: /data
    volumes:
      # No hostPath type: the kubelet on Talos does not see this directory
      # and would fail the type check, while the container runtime, which
      # mounts it, does. Talos creates the directory when it writes the files.
      - name: data
        hostPath:
          path: /var/lib/discovery-service
EOF
} >controlplane-patch.yaml

if [ -n "$KEEP_ENDPOINT" ]; then
	cat >drop-kept-endpoint.yaml <<'EOF'
apiVersion: v1alpha1
kind: DiscoveryServiceConfig
name: kept
$patch: delete
EOF
	echo "Wrote $OUT_DIR/controlplane-patch.yaml, $OUT_DIR/worker-patch.yaml and $OUT_DIR/drop-kept-endpoint.yaml"
else
	rm -f drop-kept-endpoint.yaml
	echo "Wrote $OUT_DIR/controlplane-patch.yaml and $OUT_DIR/worker-patch.yaml"
fi
echo "Keep $OUT_DIR/ca.key private: it signs the certificates that every node trusts."

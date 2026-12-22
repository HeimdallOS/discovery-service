// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package service_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	clientpb "github.com/siderolabs/discovery-api/api/v1alpha1/client/pb"
	serverpb "github.com/siderolabs/discovery-api/api/v1alpha1/server/pb"
	"github.com/siderolabs/discovery-client/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/HeimdallOS/discovery-service/internal/state"
	"github.com/HeimdallOS/discovery-service/pkg/service"
)

// startService runs the service on random local ports and stops it when the test ends.
func startService(t *testing.T, mutate func(*service.Config)) service.Addrs {
	t.Helper()

	cfg := service.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.GCInterval = 100 * time.Millisecond
	cfg.ShutdownTimeout = 5 * time.Second

	if mutate != nil {
		mutate(&cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan service.Addrs, 1)
	errCh := make(chan error, 1)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	go func() {
		errCh <- service.Run(ctx, cfg, logger, func(a service.Addrs) { readyCh <- a })
	}()

	var addrs service.Addrs

	select {
	case addrs = <-readyCh:
	case err := <-errCh:
		require.FailNow(t, "service failed to start", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "service did not start")
	}

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-errCh:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			assert.Fail(t, "service did not stop")
		}
	})

	return addrs
}

type node struct {
	id     string
	client *client.Client
	notify chan struct{}
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	t      *testing.T
}

func newCipherKey(t *testing.T) []byte {
	t.Helper()

	key := make([]byte, 32)
	_, err := io.ReadFull(rand.Reader, key)
	require.NoError(t, err)

	return key
}

func startNode(t *testing.T, opts client.Options, key []byte, id string) *node {
	t.Helper()

	cipher, err := aes.NewCipher(key)
	require.NoError(t, err)

	opts.Cipher = cipher
	opts.AffiliateID = id

	c, err := client.NewClient(opts)
	require.NoError(t, err)

	require.NoError(t, c.SetLocalData(&client.Affiliate{
		Affiliate: &clientpb.Affiliate{
			NodeId:      id,
			Hostname:    "host-" + id,
			Nodename:    "node-" + id,
			MachineType: "worker",
			Addresses:   [][]byte{{10, 0, 0, 1}},
		},
		Endpoints: []*clientpb.Endpoint{{Ip: []byte{192, 0, 2, 1}, Port: 51820}},
	}, nil))

	ctx, cancel := context.WithCancel(context.Background())
	n := &node{id: id, client: c, notify: make(chan struct{}, 1), cancel: cancel, done: make(chan error, 1), t: t}

	go func() { n.done <- c.Run(ctx, zaptest.NewLogger(t), n.notify) }()

	t.Cleanup(n.stop)

	return n
}

// stop cancels the client loop; it is safe to call more than once.
func (n *node) stop() {
	n.once.Do(func() {
		n.cancel()

		if err := <-n.done; err != nil {
			n.t.Errorf("client %s returned an error: %v", n.id, err)
		}
	})
}

func (n *node) peers() map[string]*client.Affiliate {
	result := map[string]*client.Affiliate{}
	for _, a := range n.client.GetAffiliates() {
		result[a.Affiliate.NodeId] = a
	}

	return result
}

func waitFor(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()

	assert.Eventually(t, cond, timeout, 50*time.Millisecond, msg)
}

func TestTwoNodesDiscoverEachOther(t *testing.T) {
	t.Parallel()

	addrs := startService(t, nil)
	key := newCipherKey(t)

	opts := client.Options{
		Endpoint:      addrs.GRPC.String(),
		ClusterID:     "cluster-" + t.Name(),
		ClientVersion: "v1.12.0",
		TTL:           2 * time.Second,
		Insecure:      true,
	}

	a := startNode(t, opts, key, "node-a")
	b := startNode(t, opts, key, "node-b")

	waitFor(t, 10*time.Second, "nodes did not discover each other", func() bool {
		_, aSeesB := a.peers()["node-b"]
		_, bSeesA := b.peers()["node-a"]

		return aSeesB && bSeesA
	})

	peer := a.peers()["node-b"]
	require.NotNil(t, peer)
	assert.Equal(t, "host-node-b", peer.Affiliate.Hostname)
	require.Len(t, peer.Endpoints, 1)
	assert.Equal(t, []byte{192, 0, 2, 1}, peer.Endpoints[0].Ip)
	assert.EqualValues(t, 51820, peer.Endpoints[0].Port)

	// Hello reports the address the server sees.
	assert.Equal(t, []byte{127, 0, 0, 1}, a.client.GetPublicIP())

	// Another cluster with the same server sees nothing of the first one.
	otherOpts := opts
	otherOpts.ClusterID = "other-" + t.Name()
	other := startNode(t, otherOpts, newCipherKey(t), "node-c")

	waitFor(t, 10*time.Second, "other cluster node did not connect", func() bool {
		return len(other.client.GetPublicIP()) > 0
	})

	time.Sleep(500 * time.Millisecond)
	assert.Empty(t, other.peers())
	assert.NotContains(t, a.peers(), "node-c")

	// Explicit deletion propagates.
	b.client.DeleteLocalAffiliate()

	waitFor(t, 10*time.Second, "deletion did not propagate", func() bool {
		_, ok := a.peers()["node-b"]

		return !ok
	})
}

func TestExpiryPropagates(t *testing.T) {
	t.Parallel()

	addrs := startService(t, nil)
	key := newCipherKey(t)

	opts := client.Options{
		Endpoint:  addrs.GRPC.String(),
		ClusterID: "cluster-" + t.Name(),
		TTL:       2 * time.Second,
		Insecure:  true,
	}

	a := startNode(t, opts, key, "node-a")
	b := startNode(t, opts, key, "node-b")

	waitFor(t, 10*time.Second, "nodes did not discover each other", func() bool {
		_, ok := a.peers()["node-b"]

		return ok
	})

	// Stop b without deleting its affiliate: it must disappear after its TTL.
	stoppedAt := time.Now()

	b.stop()

	waitFor(t, 10*time.Second, "expiry did not propagate", func() bool {
		_, ok := a.peers()["node-b"]

		return !ok
	})

	assert.GreaterOrEqual(t, time.Since(stoppedAt), time.Second, "affiliate disappeared before its TTL")
}

func TestRawProtocol(t *testing.T) {
	t.Parallel()

	addrs := startService(t, func(cfg *service.Config) {
		cfg.Limits.MaxAffiliatesPerCluster = 1
	})

	conn, err := grpc.NewClient(addrs.GRPC.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer conn.Close() //nolint:errcheck

	ctx := t.Context()
	cl := serverpb.NewClusterClient(conn)

	hello, err := cl.Hello(ctx, &serverpb.HelloRequest{ClusterId: "c", ClientVersion: "test"})
	require.NoError(t, err)
	assert.Nil(t, hello.Redirect)
	assert.Equal(t, []byte{127, 0, 0, 1}, hello.ClientIp)

	watch, err := cl.Watch(ctx, &serverpb.WatchRequest{ClusterId: "c"})
	require.NoError(t, err)

	snapshot, err := watch.Recv()
	require.NoError(t, err)
	assert.Empty(t, snapshot.Affiliates)

	_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{
		ClusterId:          "c",
		AffiliateId:        "a",
		AffiliateData:      []byte("opaque"),
		AffiliateEndpoints: [][]byte{[]byte("ep")},
		Ttl:                durationpb.New(time.Minute),
	})
	require.NoError(t, err)

	update, err := watch.Recv()
	require.NoError(t, err)
	require.Len(t, update.Affiliates, 1)
	assert.Equal(t, "a", update.Affiliates[0].Id)
	assert.Equal(t, []byte("opaque"), update.Affiliates[0].Data)
	assert.Equal(t, [][]byte{[]byte("ep")}, update.Affiliates[0].Endpoints)

	list, err := cl.List(ctx, &serverpb.ListRequest{ClusterId: "c"})
	require.NoError(t, err)
	require.Len(t, list.Affiliates, 1)

	_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{
		ClusterId: "c", AffiliateId: "b", Ttl: durationpb.New(time.Minute),
	})
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), "the limit is 1")

	_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{ClusterId: "c", AffiliateId: "a"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = cl.AffiliateDelete(ctx, &serverpb.AffiliateDeleteRequest{ClusterId: "c", AffiliateId: "a"})
	require.NoError(t, err)

	deleted, err := watch.Recv()
	require.NoError(t, err)
	assert.True(t, deleted.Deleted)
	require.Len(t, deleted.Affiliates, 1)
	assert.Equal(t, "a", deleted.Affiliates[0].Id)

	// metrics and health endpoints
	body := httpGet(t, "http://"+addrs.HTTP.String()+"/healthz")
	assert.Equal(t, "ok\n", body)

	body = httpGet(t, "http://"+addrs.HTTP.String()+"/metrics")
	assert.Contains(t, body, `discovery_hello_requests_total{client_version="test"} 1`)
	assert.Contains(t, body, `discovery_limit_rejections_total{limit="affiliates_per_cluster"} 1`)
	assert.Contains(t, body, "discovery_watchers 1")
}

func TestSingleCluster(t *testing.T) {
	t.Parallel()

	addrs := startService(t, func(cfg *service.Config) { cfg.ClusterID = "own" })

	conn, err := grpc.NewClient(addrs.GRPC.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer conn.Close() //nolint:errcheck

	ctx := t.Context()
	cl := serverpb.NewClusterClient(conn)

	// Requests for the own cluster work.
	_, err = cl.Hello(ctx, &serverpb.HelloRequest{ClusterId: "own"})
	require.NoError(t, err)

	_, err = cl.Hello(ctx, &serverpb.HelloRequest{})
	require.NoError(t, err, "Hello without a cluster ID only reports the client address")

	_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{
		ClusterId: "own", AffiliateId: "a", AffiliateData: []byte("x"), Ttl: durationpb.New(time.Minute),
	})
	require.NoError(t, err)

	list, err := cl.List(ctx, &serverpb.ListRequest{ClusterId: "own"})
	require.NoError(t, err)
	assert.Len(t, list.Affiliates, 1)

	// Every request for another cluster is refused.
	_, err = cl.Hello(ctx, &serverpb.HelloRequest{ClusterId: "other"})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{
		ClusterId: "other", AffiliateId: "a", AffiliateData: []byte("x"), Ttl: durationpb.New(time.Minute),
	})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), `not cluster "other"`)

	_, err = cl.AffiliateDelete(ctx, &serverpb.AffiliateDeleteRequest{ClusterId: "other", AffiliateId: "a"})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	_, err = cl.List(ctx, &serverpb.ListRequest{ClusterId: "other"})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	_, err = cl.List(ctx, &serverpb.ListRequest{})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	watch, err := cl.Watch(ctx, &serverpb.WatchRequest{ClusterId: "other"})
	require.NoError(t, err)

	_, err = watch.Recv()
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestClientIPHeader(t *testing.T) {
	t.Parallel()

	addrs := startService(t, func(cfg *service.Config) { cfg.ClientIPHeader = "X-Forwarded-For" })

	conn, err := grpc.NewClient(addrs.GRPC.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer conn.Close() //nolint:errcheck

	cl := serverpb.NewClusterClient(conn)

	ctx := metadataContext(t.Context(), "x-forwarded-for", "198.51.100.1, 203.0.113.7")

	hello, err := cl.Hello(ctx, &serverpb.HelloRequest{ClusterId: "c"})
	require.NoError(t, err)
	assert.Equal(t, []byte{203, 0, 113, 7}, hello.ClientIp)

	// without the header the peer address is used
	hello, err = cl.Hello(t.Context(), &serverpb.HelloRequest{ClusterId: "c"})
	require.NoError(t, err)
	assert.Equal(t, []byte{127, 0, 0, 1}, hello.ClientIp)
}

func TestTLSAndSnapshotRestore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	certFile, keyFile, pool := writeSelfSignedCert(t, dir)
	snapshotPath := filepath.Join(dir, "state.json")

	clusterID := "cluster-" + t.Name()
	key := newCipherKey(t)

	configure := func(cfg *service.Config) {
		cfg.TLSCertFile = certFile
		cfg.TLSKeyFile = keyFile
		cfg.SnapshotPath = snapshotPath
		cfg.SnapshotInterval = time.Hour // only the final snapshot on shutdown
	}

	tlsConfig := func() *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}
	}

	// First run: one node registers over TLS, then the service shuts down and writes a snapshot.
	{
		ctx, cancel := context.WithCancel(context.Background())

		cfg := service.DefaultConfig()
		cfg.ListenAddr = "127.0.0.1:0"
		cfg.HTTPAddr = ""
		configure(&cfg)

		readyCh := make(chan service.Addrs, 1)
		errCh := make(chan error, 1)

		go func() {
			errCh <- service.Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(a service.Addrs) { readyCh <- a })
		}()

		addrs := <-readyCh

		a := startNode(t, client.Options{
			Endpoint:  addrs.GRPC.String(),
			ClusterID: clusterID,
			TTL:       time.Minute,
			TLSConfig: tlsConfig,
		}, key, "node-a")

		// The client parses the first watch reply only after its first
		// AffiliateUpdate succeeded, so a notification means the data is stored.
		select {
		case <-a.notify:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "node did not register over TLS")
		}

		assert.Equal(t, []byte{127, 0, 0, 1}, a.client.GetPublicIP())

		a.stop()
		cancel()
		require.NoError(t, <-errCh)
	}

	_, err := os.Stat(snapshotPath)
	require.NoError(t, err)

	// Second run: a new node sees the first one restored from the snapshot.
	addrs := startService(t, configure)

	b := startNode(t, client.Options{
		Endpoint:  addrs.GRPC.String(),
		ClusterID: clusterID,
		TTL:       time.Minute,
		TLSConfig: tlsConfig,
	}, key, "node-b")

	waitFor(t, 10*time.Second, "restored affiliate is not visible", func() bool {
		_, ok := b.peers()["node-a"]

		return ok
	})
}

func httpGet(t *testing.T, url string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close() //nolint:errcheck

	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return string(body)
}

func writeSelfSignedCert(t *testing.T, dir string) (string, string, *x509.CertPool) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)

	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")

	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	pool := x509.NewCertPool()
	pool.AddCert(cert)

	return certFile, keyFile, pool
}

func metadataContext(ctx context.Context, kv ...string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, kv...)
}

// TestSingleClusterRestoreSkipsOtherClusters checks that a service restricted
// to one cluster does not restore other clusters from a snapshot written
// before the restriction, and that those entries cannot use up the cluster
// limit (found by verification/tla/discovery-state, OwnClusterOnly).
func TestSingleClusterRestoreSkipsOtherClusters(t *testing.T) {
	t.Parallel()

	snapshotPath := filepath.Join(t.TempDir(), "state.json")

	// A snapshot written while the service served every cluster.
	previous := state.New(state.DefaultLimits())
	require.NoError(t, previous.Update("other", "a", []byte("x"), nil, time.Hour))
	require.NoError(t, previous.SaveFile(snapshotPath))

	addrs := startService(t, func(cfg *service.Config) {
		cfg.ClusterID = "own"
		cfg.SnapshotPath = snapshotPath
		cfg.SnapshotInterval = time.Hour
		cfg.Limits.MaxClusters = 1
	})

	conn, err := grpc.NewClient(addrs.GRPC.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer conn.Close() //nolint:errcheck

	_, err = serverpb.NewClusterClient(conn).AffiliateUpdate(t.Context(), &serverpb.AffiliateUpdateRequest{
		ClusterId: "own", AffiliateId: "a", AffiliateData: []byte("x"), Ttl: durationpb.New(time.Minute),
	})
	require.NoError(t, err, "the configured cluster must not be refused because of restored foreign clusters")
}

// TestTotalBytesOverGRPC reproduces HeimdallOS/heimdall#187 through the
// protocol: a client that stores 16 KiB records under made-up cluster IDs gets
// RESOURCE_EXHAUSTED once the memory budget is used up, and the service keeps
// answering.
func TestTotalBytesOverGRPC(t *testing.T) {
	t.Parallel()

	addrs := startService(t, func(cfg *service.Config) {
		cfg.Limits.MaxTotalBytes = 1 << 20
	})

	conn, err := grpc.NewClient(addrs.GRPC.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer conn.Close() //nolint:errcheck

	ctx := t.Context()
	cl := serverpb.NewClusterClient(conn)
	data := bytes.Repeat([]byte{1}, 16*1024)

	var stored int

	for i := range 1000 {
		_, err = cl.AffiliateUpdate(ctx, &serverpb.AffiliateUpdateRequest{
			ClusterId:     fmt.Sprintf("made-up-%d", i),
			AffiliateId:   "a",
			AffiliateData: data,
			Ttl:           durationpb.New(time.Hour),
		})
		if err != nil {
			break
		}

		stored++
	}

	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Less(t, stored, 64)

	_, err = cl.List(ctx, &serverpb.ListRequest{ClusterId: "made-up-0"})
	require.NoError(t, err)

	body := httpGet(t, "http://"+addrs.HTTP.String()+"/metrics")
	assert.Contains(t, body, `discovery_limit_rejections_total{limit="total_bytes"} 1`)
	assert.Contains(t, body, "discovery_state_bytes")
}

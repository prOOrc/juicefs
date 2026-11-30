/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	kmpb "github.com/juicedata/juicefs/pkg/meta/keymanager_pb"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// fakeSTSProvider delegates to a test-controlled closure.
type fakeSTSProvider struct {
	next  func() (stsCredentials, error)
	calls int
}

func (f *fakeSTSProvider) Credentials(ctx context.Context) (stsCredentials, error) {
	f.calls++
	return f.next()
}

// newTestStorageHolder builds a storageHolder around the in-memory object
// storage so SetCredentials can be exercised without a real cloud.
func newTestStorageHolder(t *testing.T) *storageHolder {
	t.Helper()
	format := &meta.Format{
		Name:      "sts-test",
		Storage:   "mem",
		Bucket:    "test-bucket",
		AccessKey: "static-ak",
		SecretKey: "static-sk",
	}
	blob, err := createStorage(*format)
	require.NoError(t, err)
	return &storageHolder{ObjectStorage: blob, fmt: *format}
}

// TestSTSRefresher_StartAndRefresh (FR-REV-3): Start fetches the initial set
// and swaps it into the storage holder; each refresh installs the next set.
func TestSTSRefresher_StartAndRefresh(t *testing.T) {
	holder := newTestStorageHolder(t)
	now := time.Now()
	seq := []stsCredentials{
		{AccessKey: "AK-1", SecretKey: "SK-1", SessionToken: "TOK-1", Expiry: now.Add(time.Hour)},
		{AccessKey: "AK-2", SecretKey: "SK-2", SessionToken: "TOK-2", Expiry: now.Add(2 * time.Hour)},
	}
	i := 0
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		if i < len(seq) {
			c := seq[i]
			i++
			return c, nil
		}
		return stsCredentials{}, errors.New("no more queued credentials")
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	ref.now = func() time.Time { return now }

	require.NoError(t, ref.Start(context.Background()))
	defer ref.Stop()
	require.Equal(t, "AK-1", holder.fmt.AccessKey, "initial fetch must swap credentials")
	require.Equal(t, "TOK-1", holder.fmt.SessionToken)

	// refresh at margin × TTL (30m for a 1h expiry at margin 0.5) installs the next set
	now = now.Add(30 * time.Minute)
	ref.refresh()
	require.Equal(t, "AK-2", holder.fmt.AccessKey)
	require.Equal(t, "SK-2", holder.fmt.SecretKey)
}

// TestSTSRefresher_FailSafeUntilExpiry (FR-REV-3): a failed refresh keeps the
// previous credentials in place until they expire; once expired the situation
// is reported exactly once and cleared by the next successful refresh.
func TestSTSRefresher_FailSafeUntilExpiry(t *testing.T) {
	holder := newTestStorageHolder(t)
	now := time.Now()
	var fail bool
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		if fail {
			return stsCredentials{}, errors.New("keymanager unavailable")
		}
		fail = true // only the first call succeeds
		return stsCredentials{AccessKey: "AK-1", Expiry: now.Add(time.Hour)}, nil
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	ref.now = func() time.Time { return now }

	require.NoError(t, ref.Start(context.Background()))
	defer ref.Stop()

	// refresh failure: old credentials stay in place
	now = now.Add(30 * time.Minute)
	ref.refresh()
	require.Equal(t, "AK-1", holder.fmt.AccessKey, "failed refresh must keep the current credentials")
	ref.mu.Lock()
	expired := ref.expired
	ref.mu.Unlock()
	require.False(t, expired, "credentials are still valid — no expiry alarm yet")

	// past the expiry with no successful refresh: alarm fires exactly once
	now = now.Add(90 * time.Minute)
	ref.refresh()
	ref.refresh()
	ref.mu.Lock()
	expired = ref.expired
	ref.mu.Unlock()
	require.True(t, expired, "expired credentials without a successful refresh must be reported")

	// recovery: the next success swaps and clears the alarm
	fail = false
	ref.refresh()
	require.Equal(t, "AK-1", holder.fmt.AccessKey)
	ref.mu.Lock()
	expired = ref.expired
	ref.mu.Unlock()
	require.False(t, expired, "a successful refresh must clear the expiry alarm")
}

// TestSTSRefresher_FailFastOnInitialError (spec drive-sts-client): a failure
// to obtain the initial credential set aborts the mount — no silent fallback
// to static credentials, no refresh loop.
func TestSTSRefresher_FailFastOnInitialError(t *testing.T) {
	holder := newTestStorageHolder(t)
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		return stsCredentials{}, errors.New("platform unreachable")
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	err := ref.Start(context.Background())
	require.Error(t, err, "the initial fetch failure must surface (fail-fast)")
	require.Contains(t, err.Error(), "initial credentials")
	require.Equal(t, "static-ak", holder.fmt.AccessKey, "no silent fallback to static credentials")
	require.Equal(t, 1, provider.calls, "the loop must not start and retry")
}

// TestSTSRefresher_Stop verifies the loop terminates cleanly.
func TestSTSRefresher_Stop(t *testing.T) {
	holder := newTestStorageHolder(t)
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		return stsCredentials{AccessKey: "AK-1", Expiry: time.Now().Add(time.Hour)}, nil
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	require.NoError(t, ref.Start(context.Background()))
	done := make(chan struct{})
	go func() { ref.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return")
	}
}

// recordTicks replaces the refresher's ticker factory with one that forwards
// every created ticker's duration to the returned channel — the observable
// trace of the loop re-creating the ticker after each delivery (design D2).
func recordTicks(ref *stsRefresher) chan time.Duration {
	ticks := make(chan time.Duration, 16)
	ref.newTicker = func(d time.Duration) *time.Ticker {
		ticks <- d
		return time.NewTicker(d)
	}
	return ticks
}

// TestSTSRefresher_IntervalFollowsDeliveredTTL (spec drive-sts-client): the
// built-in default applies only until the first delivery; a platform TTL of 6m
// with the default margin polls every 3m.
func TestSTSRefresher_IntervalFollowsDeliveredTTL(t *testing.T) {
	holder := newTestStorageHolder(t)
	now := time.Now()
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		return stsCredentials{AccessKey: "AK-1", Expiry: now.Add(6 * time.Minute)}, nil
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	ref.now = func() time.Time { return now }
	ticks := recordTicks(ref)

	require.NoError(t, ref.Start(context.Background()))
	defer ref.Stop()
	select {
	case d := <-ticks:
		require.Equal(t, defaultSTSTTL/2, d, "the initial ticker must use the built-in default")
	case <-time.After(3 * time.Second):
		t.Fatal("the loop did not create the initial ticker")
	}
	select {
	case d := <-ticks:
		require.Equal(t, 3*time.Minute, d, "the ticker must follow the delivered TTL (6m × 0.5)")
	case <-time.After(3 * time.Second):
		t.Fatal("the first delivery must re-create the ticker")
	}
}

// TestSTSRefresher_IntervalRecomputedAfterSwap (spec drive-sts-client): two
// consecutive deliveries with different TTLs — the interval after the second
// delivery is derived from the second TTL.
func TestSTSRefresher_IntervalRecomputedAfterSwap(t *testing.T) {
	holder := newTestStorageHolder(t)
	now := time.Now()
	var ttl time.Duration = 6 * time.Minute
	provider := &fakeSTSProvider{next: func() (stsCredentials, error) {
		return stsCredentials{AccessKey: "AK-1", Expiry: now.Add(ttl)}, nil
	}}
	ref := newSTSRefresher(provider, holder, defaultSTSRefreshMargin)
	ref.now = func() time.Time { return now }
	ticks := recordTicks(ref)

	require.NoError(t, ref.Start(context.Background()))
	defer ref.Stop()
	require.Equal(t, defaultSTSTTL/2, <-ticks, "the initial ticker must use the built-in default")
	require.Equal(t, 3*time.Minute, <-ticks, "first delivery: 6m × 0.5")

	ttl = 12 * time.Minute
	ref.refresh()
	select {
	case d := <-ticks:
		require.Equal(t, 6*time.Minute, d, "the second delivery must recompute the interval from its own TTL")
	case <-time.After(3 * time.Second):
		t.Fatal("the second delivery must re-create the ticker")
	}
}

// TestSTSRefresher_IntervalClampedBeforeExpiry (spec drive-sts-client, design
// D3): the computed interval never exceeds Expiry−5s and never drops below 5s,
// including an already expired delivery.
func TestSTSRefresher_IntervalClampedBeforeExpiry(t *testing.T) {
	now := time.Now()
	ref := newSTSRefresher(&fakeSTSProvider{next: func() (stsCredentials, error) {
		return stsCredentials{}, errors.New("not used")
	}}, nil, defaultSTSRefreshMargin)
	ref.now = func() time.Time { return now }

	cases := []struct {
		name   string
		ttl    time.Duration
		margin float64
		want   time.Duration
	}{
		{"computed interval inside the clamp is kept", 20 * time.Minute, 0.9, 18 * time.Minute},
		{"tick is scheduled strictly before expiry", time.Minute, 1.0, time.Minute - stsExpiryMargin},
		{"degenerate TTL falls back to the lower bound", 6 * time.Second, defaultSTSRefreshMargin, minSTSRefreshInterval},
		{"already expired delivery ticks at the lower bound", -time.Minute, defaultSTSRefreshMargin, minSTSRefreshInterval},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ref.margin = c.margin
			require.Equal(t, c.want, ref.intervalFor(stsCredentials{Expiry: now.Add(c.ttl)}))
		})
	}
}

// TestPlatformSTSProvider verifies the user-mode provider (task 7.12, ADR-003):
// the request goes through the proxy's StsProxyService addressed by the mount
// root path only — the proxy fills user_id from the authenticated session
// itself — and the response fields are mapped into stsCredentials; the
// delivered working_dir is kept for the mount-time ensure. Proxy errors are
// propagated (fail-fast).
func TestPlatformSTSProvider(t *testing.T) {
	proxy := &fakeStsProxyClient{resp: &pb.StsCredentialsResponse{
		AccessKeyId:     "AK-P",
		SecretAccessKey: "SK-P",
		SessionToken:    "TOK-P",
		ExpirationUnix:  time.Now().Add(time.Hour).Unix(),
		WorkingDir:      "companies/acme",
	}}
	p := &platformSTSProvider{stsProxy: proxy, mountRoot: "/companies/comp-1"}
	cred, err := p.Credentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, "AK-P", cred.AccessKey)
	require.Equal(t, "SK-P", cred.SecretKey)
	require.Equal(t, "TOK-P", cred.SessionToken)
	require.True(t, cred.Expiry.After(time.Now()))
	require.Equal(t, "/companies/comp-1", proxy.lastPath)
	require.Equal(t, "companies/acme", p.WorkingDir(), "the delivered working_dir must be available for the ensure")

	// An older platform that does not send the field keeps the mount behavior.
	p2 := &platformSTSProvider{stsProxy: &fakeStsProxyClient{resp: &pb.StsCredentialsResponse{
		ExpirationUnix: time.Now().Add(time.Hour).Unix(),
	}}, mountRoot: "/companies/comp-1"}
	_, err = p2.Credentials(context.Background())
	require.NoError(t, err)
	require.Empty(t, p2.WorkingDir(), "no delivered working_dir means no ensure")

	proxy.err = errors.New("proxy down")
	_, err = p.Credentials(context.Background())
	require.Error(t, err, "a proxy failure must surface (fail-fast)")
}

// TestPlatformSTSProvider_SendsMountRootPath (drive-sts-client, "STS request is
// addressed by the mount path"): with --subdir companies/acme the request
// carries the cleaned absolute mount root (/companies/acme) and nothing else —
// the wire message has no company identifier field at all.
func TestPlatformSTSProvider_SendsMountRootPath(t *testing.T) {
	root, err := stsMountRoot("companies/acme")
	require.NoError(t, err)
	require.Equal(t, "/companies/acme", root, "the mount root must be the cleaned absolute path")

	proxy := &fakeStsProxyClient{resp: &pb.StsCredentialsResponse{
		ExpirationUnix: time.Now().Add(time.Hour).Unix(),
	}}
	p := &platformSTSProvider{stsProxy: proxy, mountRoot: root}
	_, err = p.Credentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, "/companies/acme", proxy.lastPath, "the request path must be the mount root")
}

// TestPlatformNodeSTSProvider verifies the render-node provider (task 7.11,
// ADR-003): it proxies CompanyId/NodeId to GetNodeSTSCredentials and maps the
// response; a failing node IAM token fails closed before the RPC.
func TestPlatformNodeSTSProvider(t *testing.T) {
	km := &stubKeyManager{stsResp: &kmpb.GetSTSCredentialsResponse{
		AccessKeyId:     "AK-N",
		SecretAccessKey: "SK-N",
		SessionToken:    "TOK-N",
		ExpirationUnix:  time.Now().Add(time.Hour).Unix(),
	}}
	p := &platformNodeSTSProvider{
		keyManager: km,
		token:      &staticTokenProvider{token: "IAM-TOKEN"},
		nodeID:     "render-node-1",
		companyID:  "comp-1",
	}
	cred, err := p.Credentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, "AK-N", cred.AccessKey)
	require.Equal(t, "SK-N", cred.SecretKey)
	require.Equal(t, "TOK-N", cred.SessionToken)
	require.True(t, cred.Expiry.After(time.Now()))
	require.Equal(t, "comp-1", km.lastNodeCompany)
	require.Equal(t, "render-node-1", km.lastNodeID)

	// a failing IAM token must fail closed
	p.token = &staticTokenProvider{err: errors.New("metadata service unreachable")}
	_, err = p.Credentials(context.Background())
	require.Error(t, err)
}

// staticTokenProvider is a fixed IAM token source for provider tests.
type staticTokenProvider struct {
	token string
	err   error
}

func (p *staticTokenProvider) Token(ctx context.Context) (string, error) {
	return p.token, p.err
}

// fakeStsProxyClient is a minimal StsProxyService client for the user-mode
// provider test.
type fakeStsProxyClient struct {
	resp     *pb.StsCredentialsResponse
	err      error
	lastPath string
}

func (f *fakeStsProxyClient) GetSTSCredentials(ctx context.Context, req *pb.StsCredentialsRequest, opts ...grpc.CallOption) (*pb.StsCredentialsResponse, error) {
	f.lastPath = req.GetPath()
	return f.resp, f.err
}

// TestPrefixPolicies pins the AWS policy shape: it carries the s3:prefix
// condition on ListBucket and must be valid JSON with two statements.
func TestPrefixPolicies(t *testing.T) {
	check := func(policy, label string) map[string]interface{} {
		t.Helper()
		var m map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(policy), &m), "%s policy must be valid JSON", label)
		stmts, ok := m["Statement"].([]interface{})
		require.True(t, ok, "%s policy must have a Statement array", label)
		require.Len(t, stmts, 2, "%s policy must have two statements", label)
		return m
	}

	awsPolicy := awsPrefixPolicy("bucket", "companies/acme/")
	check(awsPolicy, "AWS")
	require.Contains(t, awsPolicy, `"s3:prefix"`)
	require.Contains(t, awsPolicy, `arn:aws:s3:::bucket/companies/acme/*`)
}

// stubKeyManager is a minimal KeyManagerClient for the STS provider tests.
type stubKeyManager struct {
	stsResp         *kmpb.GetSTSCredentialsResponse
	lastSTSUser     string
	lastSTSPath     string
	lastNodeID      string
	lastNodeCompany string
}

func (s *stubKeyManager) CreateFileKey(ctx context.Context, req *kmpb.CreateFileKeyRequest) (*kmpb.CreateFileKeyResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) GetFileFEK(ctx context.Context, req *kmpb.GetFileFEKRequest) (*kmpb.GetFileFEKResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) FetchCompanyKEK(ctx context.Context, req *kmpb.FetchCompanyKEKRequest) (*kmpb.FetchCompanyKEKResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) ProvisionCompanyKEK(ctx context.Context, req *kmpb.ProvisionCompanyKEKRequest) (*kmpb.ProvisionCompanyKEKResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) GetPermissionGeneration(ctx context.Context, req *kmpb.GetPermissionGenerationRequest) (*kmpb.GetPermissionGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) GetSTSCredentials(ctx context.Context, req *kmpb.GetSTSCredentialsRequest) (*kmpb.GetSTSCredentialsResponse, error) {
	s.lastSTSUser = req.UserId
	s.lastSTSPath = req.Path
	return s.stsResp, nil
}

func (s *stubKeyManager) GetNodeSTSCredentials(ctx context.Context, req *kmpb.GetNodeSTSCredentialsRequest) (*kmpb.GetSTSCredentialsResponse, error) {
	s.lastNodeCompany = req.CompanyId
	s.lastNodeID = req.NodeId
	return s.stsResp, nil
}

func (s *stubKeyManager) RotateFileFEK(ctx context.Context, req *kmpb.RotateFileFEKRequest) (*kmpb.RotateFileFEKResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *stubKeyManager) Close() error { return nil }

// bearerCapturingKeyManager is a bufconn KeyManager server that records the
// "authorization" metadata of GetNodeSTSCredentials (review P3: Bearer
// metadata must survive the real transport).
type bearerCapturingKeyManager struct {
	kmpb.UnimplementedDriveKeyManagerServiceServer
	resp    *kmpb.GetSTSCredentialsResponse
	gotAuth string
}

func (m *bearerCapturingKeyManager) GetNodeSTSCredentials(ctx context.Context, req *kmpb.GetNodeSTSCredentialsRequest) (*kmpb.GetSTSCredentialsResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			m.gotAuth = vals[0]
		}
	}
	return m.resp, nil
}

// bufconnKeyManager adapts the generated gRPC client to meta.KeyManagerClient
// over a bufconn listener (test-only); the forwarding methods mirror
// platformKeyManager because the generated client signatures carry variadic
// gRPC call options.
type bufconnKeyManager struct {
	client kmpb.DriveKeyManagerServiceClient
	conn   *grpc.ClientConn
}

func (b *bufconnKeyManager) CreateFileKey(ctx context.Context, req *kmpb.CreateFileKeyRequest) (*kmpb.CreateFileKeyResponse, error) {
	return b.client.CreateFileKey(ctx, req)
}

func (b *bufconnKeyManager) GetFileFEK(ctx context.Context, req *kmpb.GetFileFEKRequest) (*kmpb.GetFileFEKResponse, error) {
	return b.client.GetFileFEK(ctx, req)
}

func (b *bufconnKeyManager) FetchCompanyKEK(ctx context.Context, req *kmpb.FetchCompanyKEKRequest) (*kmpb.FetchCompanyKEKResponse, error) {
	return b.client.FetchCompanyKEK(ctx, req)
}

func (b *bufconnKeyManager) ProvisionCompanyKEK(ctx context.Context, req *kmpb.ProvisionCompanyKEKRequest) (*kmpb.ProvisionCompanyKEKResponse, error) {
	return b.client.ProvisionCompanyKEK(ctx, req)
}

func (b *bufconnKeyManager) GetPermissionGeneration(ctx context.Context, req *kmpb.GetPermissionGenerationRequest) (*kmpb.GetPermissionGenerationResponse, error) {
	return b.client.GetPermissionGeneration(ctx, req)
}

func (b *bufconnKeyManager) GetSTSCredentials(ctx context.Context, req *kmpb.GetSTSCredentialsRequest) (*kmpb.GetSTSCredentialsResponse, error) {
	return b.client.GetSTSCredentials(ctx, req)
}

func (b *bufconnKeyManager) GetNodeSTSCredentials(ctx context.Context, req *kmpb.GetNodeSTSCredentialsRequest) (*kmpb.GetSTSCredentialsResponse, error) {
	return b.client.GetNodeSTSCredentials(ctx, req)
}

func (b *bufconnKeyManager) RotateFileFEK(ctx context.Context, req *kmpb.RotateFileFEKRequest) (*kmpb.RotateFileFEKResponse, error) {
	return b.client.RotateFileFEK(ctx, req)
}

func (b *bufconnKeyManager) Close() error {
	return b.conn.Close()
}

// TestPlatformNodeSTSProviderBearerMetadata exercises platformNodeSTSProvider
// over a real gRPC transport (bufconn): the node IAM token must reach the
// server as "authorization: Bearer ..." metadata, which the in-memory
// stubKeyManager cannot observe.
func TestPlatformNodeSTSProviderBearerMetadata(t *testing.T) {
	srv := &bearerCapturingKeyManager{resp: &kmpb.GetSTSCredentialsResponse{
		AccessKeyId:     "AK-B",
		SecretAccessKey: "SK-B",
		SessionToken:    "TOK-B",
		ExpirationUnix:  time.Now().Add(time.Hour).Unix(),
	}}
	lis := bufconn.Listen(1024 * 1024)
	defer lis.Close()
	gs := grpc.NewServer()
	kmpb.RegisterDriveKeyManagerServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	dialer := func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	km := &bufconnKeyManager{client: kmpb.NewDriveKeyManagerServiceClient(conn), conn: conn}
	defer func() { require.NoError(t, km.Close()) }()

	p := &platformNodeSTSProvider{
		keyManager: km,
		token:      &staticTokenProvider{token: "IAM-TOKEN"},
		nodeID:     "render-node-1",
		companyID:  "comp-1",
	}
	cred, err := p.Credentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, "AK-B", cred.AccessKey)
	require.Equal(t, "SK-B", cred.SecretKey)
	require.Equal(t, "TOK-B", cred.SessionToken)
	require.True(t, cred.Expiry.After(time.Now()))
	require.Equal(t, "Bearer IAM-TOKEN", srv.gotAuth, "the IAM token must reach the server as Bearer gRPC metadata")
}

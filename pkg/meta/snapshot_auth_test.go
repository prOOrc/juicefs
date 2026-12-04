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

package meta

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kmpb "github.com/juicedata/juicefs/pkg/meta/keymanager_pb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// fakeGatewayRPC stands in for the generated DriveKeyManagerServiceClient:
// it answers ResolveS3GatewayCredentials from a canned response, counts the
// calls and refuses calls without the node credential (the keymanager guard
// under test).
type fakeGatewayRPC struct {
	resp  *kmpb.ResolveS3GatewayCredentialsResponse
	err   error
	calls int32
	mu    sync.Mutex
}

func (f *fakeGatewayRPC) ResolveS3GatewayCredentials(ctx context.Context, in *kmpb.ResolveS3GatewayCredentialsRequest, opts ...grpc.CallOption) (*kmpb.ResolveS3GatewayCredentialsResponse, error) {
	atomic.AddInt32(&f.calls, 1)
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok || len(md.Get(MetadataNodeCredential)) != 1 || md.Get(MetadataNodeCredential)[0] == "" {
		return nil, errors.New("x-node-credential metadata is missing")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resp, f.err
}

func (f *fakeGatewayRPC) callCount() int32 {
	return atomic.LoadInt32(&f.calls)
}

func activeGatewayResponse(secret string) *kmpb.ResolveS3GatewayCredentialsResponse {
	return &kmpb.ResolveS3GatewayCredentialsResponse{
		Secret:     secret,
		FacilityId: "facility-1",
		Status:     "active",
		OwnerType:  kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_FACILITY,
	}
}

func newTestGatewayResolver(rpc gatewayCredentialRPC) GatewayCredentialResolver {
	return &keymanagerGatewayResolver{
		rpc:            rpc,
		nodeCredential: "node-token",
		facilityID:     "facility-1",
		cache:          newGatewayCredentialCache(16, gatewayCredentialPositiveTTL, gatewayCredentialNegativeTTL),
	}
}

// TestGatewayCredentialResolverAcceptsActiveFacilityKey resolves an active
// facility-bound key and only exposes the secret digest.
func TestGatewayCredentialResolverAcceptsActiveFacilityKey(t *testing.T) {
	rpc := &fakeGatewayRPC{resp: activeGatewayResponse("s3cret")}
	resolver := newTestGatewayResolver(rpc)

	creds, err := resolver.ResolveGatewayCredentials(context.Background(), "AKIA1")
	require.NoError(t, err)
	assert.Equal(t, sha256.Sum256([]byte("s3cret")), creds.SecretDigest)
	assert.Equal(t, "facility-1", creds.FacilityID)
	assert.Equal(t, kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_FACILITY, creds.OwnerType)
	assert.Equal(t, int32(1), rpc.callCount())

	// Second resolution is served from the cache: no extra RPC.
	_, err = resolver.ResolveGatewayCredentials(context.Background(), "AKIA1")
	require.NoError(t, err)
	assert.Equal(t, int32(1), rpc.callCount())
}

// TestGatewayCredentialResolverUserKeyAccepted: per-user gateway keys of the
// same facility resolve as well.
func TestGatewayCredentialResolverUserKeyAccepted(t *testing.T) {
	resp := activeGatewayResponse("user-secret")
	resp.OwnerType = kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_USER
	rpc := &fakeGatewayRPC{resp: resp}
	resolver := newTestGatewayResolver(rpc)

	creds, err := resolver.ResolveGatewayCredentials(context.Background(), "AKIA2")
	require.NoError(t, err)
	assert.Equal(t, kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_USER, creds.OwnerType)
}

// TestGatewayCredentialResolverFailClosed walks every rejection path: any
// failure — keymanager error, non-active status, foreign facility, unknown
// owner type — rejects, and the negative result is cached.
func TestGatewayCredentialResolverFailClosed(t *testing.T) {
	cases := []struct {
		name string
		resp *kmpb.ResolveS3GatewayCredentialsResponse
		err  error
	}{
		{"keymanager error", nil, errors.New("unavailable")},
		{"revoked status", func() *kmpb.ResolveS3GatewayCredentialsResponse {
			r := activeGatewayResponse("s")
			r.Status = "revoked"
			return r
		}(), nil},
		{"foreign facility", func() *kmpb.ResolveS3GatewayCredentialsResponse {
			r := activeGatewayResponse("s")
			r.FacilityId = "facility-other"
			return r
		}(), nil},
		{"unknown owner type", func() *kmpb.ResolveS3GatewayCredentialsResponse {
			r := activeGatewayResponse("s")
			r.OwnerType = kmpb.S3GatewayKeyOwnerType(99)
			return r
		}(), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rpc := &fakeGatewayRPC{resp: c.resp, err: c.err}
			resolver := newTestGatewayResolver(rpc)

			_, err := resolver.ResolveGatewayCredentials(context.Background(), "AKIA3")
			require.Error(t, err)

			// The rejection is cached: no further RPC within the TTL.
			_, err = resolver.ResolveGatewayCredentials(context.Background(), "AKIA3")
			require.Error(t, err)
			assert.Equal(t, int32(1), rpc.callCount())
		})
	}
}

// TestGatewayCredentialCacheTTL expires positive and negative entries at
// their own TTLs.
func TestGatewayCredentialCacheTTL(t *testing.T) {
	cache := newGatewayCredentialCache(16, gatewayCredentialPositiveTTL, gatewayCredentialNegativeTTL)
	now := time.Now()
	cache.now = func() time.Time { return now }

	cache.putPositive("ak", &GatewayCredentials{SecretDigest: sha256.Sum256([]byte("s")), FacilityID: "f"})
	cache.putNegative("bad")

	_, ok := cache.get("ak")
	assert.True(t, ok, "positive entry is served within the TTL")
	_, ok = cache.get("bad")
	assert.True(t, ok, "negative entry is served within the TTL")

	now = now.Add(gatewayCredentialPositiveTTL + time.Second)
	_, ok = cache.get("ak")
	assert.False(t, ok, "positive entry expires after its TTL")
	_, ok = cache.get("bad")
	assert.False(t, ok, "negative entry expires after its TTL")
}

// TestGatewayCredentialCacheLRU evicts the least recently used entry when
// the capacity overflows.
func TestGatewayCredentialCacheLRU(t *testing.T) {
	cache := newGatewayCredentialCache(2, time.Minute, time.Minute)
	now := time.Now()
	cache.now = func() time.Time { return now }

	cache.putPositive("a", &GatewayCredentials{SecretDigest: [32]byte{1}})
	cache.putPositive("b", &GatewayCredentials{SecretDigest: [32]byte{2}})
	cache.get("a") // a becomes MRU
	cache.putPositive("c", &GatewayCredentials{SecretDigest: [32]byte{3}})

	_, ok := cache.get("a")
	assert.True(t, ok, "recently used entry survives")
	_, ok = cache.get("b")
	assert.False(t, ok, "least recently used entry was evicted")
	_, ok = cache.get("c")
	assert.True(t, ok)
}

// TestConstantTimeDigestEqual: only equal digests compare equal, the
// comparison does not leak timing through the digest path.
func TestConstantTimeDigestEqual(t *testing.T) {
	assert.True(t, constantTimeDigestEqual(sha256.Sum256([]byte("same")), sha256.Sum256([]byte("same"))))
	assert.False(t, constantTimeDigestEqual(sha256.Sum256([]byte("same")), sha256.Sum256([]byte("other"))))
	assert.False(t, constantTimeDigestEqual([32]byte{}, sha256.Sum256([]byte("other"))))
}

// TestStaticGatewayResolverAcceptsProvisionedPair (change
// add-snapshot-static-auth): the provisioned pair authenticates, the secret
// stays digest-only and the facility/owner fields stay zero (the snapshot
// server does not consume them in the static mode).
func TestStaticGatewayResolverAcceptsProvisionedPair(t *testing.T) {
	_, err := NewStaticGatewayResolver("", "static-secret")
	require.Error(t, err, "an empty access key is refused at construction")
	_, err = NewStaticGatewayResolver("AKIA-static", "")
	require.Error(t, err, "an empty secret is refused at construction")

	resolver, err := NewStaticGatewayResolver("AKIA-static", "static-secret")
	require.NoError(t, err)

	creds, err := resolver.ResolveGatewayCredentials(context.Background(), "AKIA-static")
	require.NoError(t, err)
	assert.Equal(t, sha256.Sum256([]byte("static-secret")), creds.SecretDigest)
	assert.Empty(t, creds.FacilityID)
	assert.Equal(t, kmpb.S3GatewayKeyOwnerType(0), creds.OwnerType)
}

// TestStaticGatewayResolverRejectsForeignAccessKey: any other access key —
// including the empty one — is rejected with the generic rejection error, the
// comparison itself constant-time.
func TestStaticGatewayResolverRejectsForeignAccessKey(t *testing.T) {
	resolver, err := NewStaticGatewayResolver("AKIA-static", "static-secret")
	require.NoError(t, err)

	_, err = resolver.ResolveGatewayCredentials(context.Background(), "AKIA-other")
	require.ErrorIs(t, err, errGatewayCredentialsRejected)

	_, err = resolver.ResolveGatewayCredentials(context.Background(), "")
	require.ErrorIs(t, err, errGatewayCredentialsRejected)
}

// TestStaticGatewayResolverRejectsWrongSecret: the resolver answers for the
// provisioned access key only; the presented secret is checked against the
// provisioned digest in constant time by the server — the digest path is
// exercised here (constant-time smoke).
func TestStaticGatewayResolverRejectsWrongSecret(t *testing.T) {
	resolver, err := NewStaticGatewayResolver("AKIA-static", "static-secret")
	require.NoError(t, err)

	creds, err := resolver.ResolveGatewayCredentials(context.Background(), "AKIA-static")
	require.NoError(t, err)
	assert.True(t, constantTimeDigestEqual(sha256.Sum256([]byte("static-secret")), creds.SecretDigest))
	assert.False(t, constantTimeDigestEqual(sha256.Sum256([]byte("wrong-secret")), creds.SecretDigest),
		"a wrong secret never matches the provisioned digest")
}

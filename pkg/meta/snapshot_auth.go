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
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"sync"
	"time"

	kmpb "github.com/juicedata/juicefs/pkg/meta/keymanager_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Metadata header names of the snapshot service auth (task 4F.4): the
// request carries the same static S3 gateway key pair the gateway itself
// presents, over TLS.
const (
	MetadataAccessKey    = "x-access-key"
	MetadataAccessSecret = "x-access-secret"
)

// Tunables of the gateway credential resolver — the minio gateway resolver
// pattern (D8 v2): LRU 4096, positive TTL 60s (the accepted revocation lag of
// the keymanager mode; the static mode rotates manually by redeploying the
// secret), negative TTL 10s, RPC timeout 10s, fail-closed.
const (
	gatewayCredentialCacheSize   = 4096
	gatewayCredentialPositiveTTL = 60 * time.Second
	gatewayCredentialNegativeTTL = 10 * time.Second
	gatewayCredentialRPCTimeout  = 10 * time.Second
	// gatewayKeyStatusActive is the only key status that resolves.
	gatewayKeyStatusActive = "active"
)

// GatewayCredentials is the resolved state of one S3 gateway access key.
// The plaintext secret never leaves the resolver: only its SHA-256 digest is
// kept, enough for the constant-time comparison against the presented one.
type GatewayCredentials struct {
	SecretDigest [32]byte
	FacilityID   string
	OwnerType    kmpb.S3GatewayKeyOwnerType
}

// GatewayCredentialResolver resolves an S3 gateway access key for the
// snapshot service. Two implementations back the same contract (change
// add-snapshot-static-auth): the keymanager resolver — the same mechanism the
// S3 gateway uses (the minio fork's platform identity resolution: LRU cache,
// fail-closed on every error) — and the static resolver over a single
// provisioned deploy-secret pair.
type GatewayCredentialResolver interface {
	ResolveGatewayCredentials(ctx context.Context, accessKey string) (*GatewayCredentials, error)
}

// gatewayCredentialRPC is the keymanager RPC the resolver needs; the
// generated DriveKeyManagerServiceClient satisfies it.
type gatewayCredentialRPC interface {
	ResolveS3GatewayCredentials(ctx context.Context, in *kmpb.ResolveS3GatewayCredentialsRequest, opts ...grpc.CallOption) (*kmpb.ResolveS3GatewayCredentialsResponse, error)
}

// Compile-time guard: the concrete platform client must satisfy the RPC
// surface the resolver asserts at runtime. The method set match is exact —
// missing variadic call options make NewGatewayCredentialResolver fail at
// startup (regression from 2026-12-04 stage rollout).
var _ gatewayCredentialRPC = (*platformKeyManager)(nil)

// keymanagerGatewayResolver resolves gateway keys against the platform
// keymanager. Every RPC carries the node credential in x-node-credential:
// ResolveS3GatewayCredentials is guarded for trusted nodes only (ADR-005).
// Fail-closed: any resolution failure (revocation, foreign facility, keymanager
// outage) rejects the request and is cached negatively for
// gatewayCredentialNegativeTTL, exactly like a revocation. This cache-window
// revocation lag is a keymanager-mode property only — the static resolver
// (StaticGatewayResolver) rotates manually by redeploying the secret.
type keymanagerGatewayResolver struct {
	rpc            gatewayCredentialRPC
	nodeCredential string
	facilityID     string
	cache          *gatewayCredentialCache
}

// NewGatewayCredentialResolver builds the snapshot auth resolver on top of a
// keymanager client. The concrete platform client exposes
// ResolveS3GatewayCredentials beyond the KeyManagerClient interface (that
// interface is deliberately not extended, so its existing implementations
// keep compiling).
func NewGatewayCredentialResolver(km KeyManagerClient, nodeCredential, facilityID string) (GatewayCredentialResolver, error) {
	if km == nil {
		return nil, errors.New("keymanager client is nil")
	}
	if nodeCredential == "" {
		return nil, errors.New("node credential is required: the keymanager answers ResolveS3GatewayCredentials to trusted nodes only")
	}
	if facilityID == "" {
		return nil, errors.New("facility id is required: gateway keys are bound to a facility")
	}
	rpc, ok := km.(gatewayCredentialRPC)
	if !ok {
		return nil, fmt.Errorf("keymanager client %T does not support ResolveS3GatewayCredentials", km)
	}
	return &keymanagerGatewayResolver{
		rpc:            rpc,
		nodeCredential: nodeCredential,
		facilityID:     facilityID,
		cache:          newGatewayCredentialCache(gatewayCredentialCacheSize, gatewayCredentialPositiveTTL, gatewayCredentialNegativeTTL),
	}, nil
}

func (r *keymanagerGatewayResolver) ResolveGatewayCredentials(ctx context.Context, accessKey string) (*GatewayCredentials, error) {
	if entry, ok := r.cache.get(accessKey); ok {
		if entry.rejected {
			return nil, errGatewayCredentialsRejected
		}
		return &GatewayCredentials{
			SecretDigest: entry.digest,
			FacilityID:   entry.facilityID,
			OwnerType:    entry.ownerType,
		}, nil
	}

	rpcCtx, cancel := context.WithTimeout(ctx, gatewayCredentialRPCTimeout)
	defer cancel()
	rpcCtx = metadata.AppendToOutgoingContext(rpcCtx, MetadataNodeCredential, r.nodeCredential)
	resp, err := r.rpc.ResolveS3GatewayCredentials(rpcCtx, &kmpb.ResolveS3GatewayCredentialsRequest{AccessKey: accessKey})
	if err != nil {
		r.cache.putNegative(accessKey)
		return nil, fmt.Errorf("keymanager resolve failed: %w", err)
	}
	if resp.GetStatus() != gatewayKeyStatusActive {
		r.cache.putNegative(accessKey)
		return nil, fmt.Errorf("gateway key status %q is not active", resp.GetStatus())
	}
	if resp.GetFacilityId() != r.facilityID {
		r.cache.putNegative(accessKey)
		return nil, fmt.Errorf("gateway key is bound to another facility (%q)", resp.GetFacilityId())
	}
	owner := resp.GetOwnerType()
	if owner != kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_USER && owner != kmpb.S3GatewayKeyOwnerType_S3_GATEWAY_KEY_OWNER_FACILITY {
		r.cache.putNegative(accessKey)
		return nil, fmt.Errorf("gateway key owner type %d is not supported", owner)
	}

	creds := &GatewayCredentials{
		SecretDigest: sha256.Sum256([]byte(resp.GetSecret())),
		FacilityID:   resp.GetFacilityId(),
		OwnerType:    owner,
	}
	r.cache.putPositive(accessKey, creds)
	return creds, nil
}

// StaticGatewayResolver validates incoming gateway credentials against a
// single provisioned pair (deploy secret). Digest-only in memory after
// construction: rotation is a manual redeploy with a new secret (no
// keymanager round-trip).
type StaticGatewayResolver struct {
	accessKey    string
	secretDigest [32]byte
}

// NewStaticGatewayResolver builds the static-mode resolver on the provisioned
// key pair: the secret is digested at construction and never stored in
// plaintext.
func NewStaticGatewayResolver(accessKey, secret string) (*StaticGatewayResolver, error) {
	if accessKey == "" || secret == "" {
		return nil, errors.New("static gateway credentials require both access key and secret")
	}
	return &StaticGatewayResolver{accessKey: accessKey, secretDigest: sha256.Sum256([]byte(secret))}, nil
}

func (r *StaticGatewayResolver) ResolveGatewayCredentials(ctx context.Context, accessKey string) (*GatewayCredentials, error) {
	if subtle.ConstantTimeCompare([]byte(accessKey), []byte(r.accessKey)) != 1 {
		return nil, errGatewayCredentialsRejected
	}
	return &GatewayCredentials{SecretDigest: r.secretDigest}, nil
}

// errGatewayCredentialsRejected is the one error every rejection maps to:
// the client gets a generic Unauthenticated, the concrete reason stays in
// the server log.
var errGatewayCredentialsRejected = errors.New("gateway credentials rejected")

// gatewayCredentialEntry is one LRU record: either the digest of a resolved
// secret (positive) or a rejection marker (negative, fail-closed). The key
// is kept for eviction from the list tail.
type gatewayCredentialEntry struct {
	key        string
	rejected   bool
	digest     [32]byte
	facilityID string
	ownerType  kmpb.S3GatewayKeyOwnerType
	expiresAt  time.Time
}

// gatewayCredentialCache is a small mutex-guarded LRU with per-entry TTLs.
type gatewayCredentialCache struct {
	mu          sync.Mutex
	capacity    int
	positiveTTL time.Duration
	negativeTTL time.Duration
	now         func() time.Time
	order       *list.List // front = most recently used
	items       map[string]*list.Element
}

func newGatewayCredentialCache(capacity int, positiveTTL, negativeTTL time.Duration) *gatewayCredentialCache {
	return &gatewayCredentialCache{
		capacity:    capacity,
		positiveTTL: positiveTTL,
		negativeTTL: negativeTTL,
		now:         time.Now,
		order:       list.New(),
		items:       make(map[string]*list.Element, capacity),
	}
}

func (c *gatewayCredentialCache) get(key string) (gatewayCredentialEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return gatewayCredentialEntry{}, false
	}
	entry := el.Value.(*gatewayCredentialEntry)
	if c.now().After(entry.expiresAt) {
		c.order.Remove(el)
		delete(c.items, key)
		return gatewayCredentialEntry{}, false
	}
	c.order.MoveToFront(el)
	return *entry, true
}

func (c *gatewayCredentialCache) putPositive(key string, creds *GatewayCredentials) {
	c.put(gatewayCredentialEntry{
		key:        key,
		digest:     creds.SecretDigest,
		facilityID: creds.FacilityID,
		ownerType:  creds.OwnerType,
		expiresAt:  c.now().Add(c.positiveTTL),
	})
}

func (c *gatewayCredentialCache) putNegative(key string) {
	c.put(gatewayCredentialEntry{
		key:       key,
		rejected:  true,
		expiresAt: c.now().Add(c.negativeTTL),
	})
}

func (c *gatewayCredentialCache) put(entry gatewayCredentialEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[entry.key]; ok {
		el.Value = &entry
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&entry)
	c.items[entry.key] = el
	if len(c.items) > c.capacity {
		oldest := c.order.Back()
		if oldest != nil {
			delete(c.items, oldest.Value.(*gatewayCredentialEntry).key)
			c.order.Remove(oldest)
		}
	}
}

// constantTimeDigestEqual compares the SHA-256 digest of the presented
// secret with the resolved one in constant time. The presented secret
// travels in metadata over TLS — the same exposure the gateway's SigV4
// headers have.
func constantTimeDigestEqual(presentedDigest, resolvedDigest [32]byte) bool {
	return subtle.ConstantTimeCompare(presentedDigest[:], resolvedDigest[:]) == 1
}

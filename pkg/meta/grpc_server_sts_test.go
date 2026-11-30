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
	"testing"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestProxySTS_ForwardsPathAndVolumeName (domain-meta-proxy, STS credential
// pass-through): the proxy must fill user_id in the KeyManager request from the
// authenticated OIDC session — the request message carries no identity field,
// so a client can never name one — forward the mount-root path unchanged, take
// volume_name from the server's configured volume name (never from the
// request), and map the platform response fields verbatim, including
// working_dir (self-provision: the client-side ensure has no other source for
// the path). The proxy resolves no companies: there is no company_id on the
// wire at all.
func TestProxySTS_ForwardsPathAndVolumeName(t *testing.T) {
	km := newFakeKeyManager()
	s := NewMetaProxyServer(nil, 0, nil)
	s.SetKeyManager(km)
	s.SetVolumeName("vol-under-test")

	sub := uuid.New().String()
	ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: sub})
	resp, err := s.GetSTSCredentials(ctx, &pb.StsCredentialsRequest{Path: "/companies/test-company"})
	require.NoError(t, err)
	require.Equal(t, sub, km.lastSTSUser, "user_id must be the session subject, nothing else")
	require.Equal(t, "/companies/test-company", km.lastSTSPath, "the mount-root path must be forwarded unchanged")
	require.Equal(t, "vol-under-test", km.lastSTSVolumeName, "volume_name must come from the server's configured volume name")
	require.Equal(t, "STS-FAKE", resp.GetAccessKeyId())
	require.Equal(t, "fake-secret", resp.GetSecretAccessKey())
	require.Equal(t, "fake-token", resp.GetSessionToken())
	require.NotZero(t, resp.GetExpirationUnix())
	require.Equal(t, "companies/test-company", resp.GetWorkingDir(), "working_dir must be passed through verbatim")
}

// TestProxySTS_Unauthenticated: without an authenticated OIDC session the proxy
// must fail closed — no subject, no credentials (FR-REV-3).
func TestProxySTS_Unauthenticated(t *testing.T) {
	s := NewMetaProxyServer(nil, 0, nil)
	s.SetKeyManager(newFakeKeyManager())

	t.Run("no oidc claims", func(t *testing.T) {
		_, err := s.GetSTSCredentials(context.Background(), &pb.StsCredentialsRequest{Path: "/companies/test-company"})
		require.Error(t, err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("non-uuid subject", func(t *testing.T) {
		ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: "not-a-uuid"})
		_, err := s.GetSTSCredentials(ctx, &pb.StsCredentialsRequest{Path: "/companies/test-company"})
		require.Error(t, err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})
}

// TestProxySTS_KeyManagerNotConfigured: the pass-through is served only when the
// proxy has a KeyManager configured (--keymanager-service).
func TestProxySTS_KeyManagerNotConfigured(t *testing.T) {
	s := NewMetaProxyServer(nil, 0, nil) // no SetKeyManager
	sub := uuid.New().String()
	ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: sub})
	_, err := s.GetSTSCredentials(ctx, &pb.StsCredentialsRequest{Path: "/companies/test-company"})
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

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
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/uuid"
	authzpb "github.com/juicedata/juicefs/pkg/meta/authz_pb"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logCapture is a logrus hook recording every entry it sees, so tests can
// assert on audit-log levels and message content (fix-meta-proxy-per-session-
// chroot, Stage 6).
type logCapture struct {
	mu      sync.Mutex
	entries []*logrus.Entry
}

func (c *logCapture) Levels() []logrus.Level {
	return logrus.AllLevels
}

func (c *logCapture) Fire(e *logrus.Entry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, e)
	return nil
}

func (c *logCapture) all() []*logrus.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*logrus.Entry(nil), c.entries...)
}

// messages returns the captured messages starting with prefix.
func (c *logCapture) messages(prefix string) []string {
	var out []string
	for _, e := range c.all() {
		if strings.HasPrefix(e.Message, prefix) {
			out = append(out, e.Message)
		}
	}
	return out
}

// captureLogger installs a logCapture hook on a LogHandle and returns it; the
// previous hooks and level are restored at cleanup.
func captureLogger(t *testing.T, l *utils.LogHandle) *logCapture {
	t.Helper()
	cap := &logCapture{}
	prevHooks, prevLevel := l.Hooks, l.Level
	l.AddHook(cap)
	t.Cleanup(func() {
		l.SetLevel(prevLevel)
		l.Hooks = prevHooks
	})
	return cap
}

// mockAuthzClient implements AuthzClient for testing.
type mockAuthzClient struct {
	mock.Mock
}

func (m *mockAuthzClient) CheckPermission(ctx context.Context, userID, path string, perm AuthzPermission, op authzpb.Operation) (bool, error) {
	args := m.Called(ctx, userID, path, perm, op)
	return args.Bool(0), args.Error(1)
}

func (m *mockAuthzClient) CheckBulkPermissions(ctx context.Context, userID string, paths []string, perm AuthzPermission) ([]bool, error) {
	args := m.Called(ctx, userID, paths, perm)
	return args.Get(0).([]bool), args.Error(1)
}

func (m *mockAuthzClient) CheckOrganizationAdmin(ctx context.Context, userID string) (bool, error) {
	args := m.Called(ctx, userID)
	return args.Bool(0), args.Error(1)
}

// newTestInterceptor creates an AuthzInterceptor with a fixed userID extractor for testing.
func newTestInterceptor(client AuthzClient, cache *InodePathCache, userID string) *AuthzInterceptor {
	ai := NewAuthzInterceptor(client, cache, nil)
	ai.userIDExtractor = func(ctx context.Context) (string, error) {
		return userID, nil
	}
	return ai
}

func TestRequiredPermission_Lifecycle(t *testing.T) {
	ai := &AuthzInterceptor{}

	assert.Equal(t, AuthzPermissionNone, ai.requiredPermission("/pb.MetaService/Init"))
	assert.Equal(t, AuthzPermissionNone, ai.requiredPermission("/pb.MetaService/NewSession"))
	assert.Equal(t, AuthzPermissionNone, ai.requiredPermission("/pb.MetaService/CloseSession"))
	// Chroot left the lifecycle branch: since fix-meta-proxy-per-session-chroot
	// it is path-checked View (see TestRequiredPermissionChroot).
}

// TestRequiredPermissionChroot (spec fix-meta-proxy-per-session-chroot, "Chroot
// target authorization"): Chroot requires path-checked View on
// "/" + <normalized subdir> via CheckPermission — not organization-admin. A
// denied View fails the RPC with PermissionDenied before the handler; the
// volume root ("/") stays always-allowed with no authz call.
func TestRequiredPermissionChroot(t *testing.T) {
	ai := &AuthzInterceptor{}
	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.MetaService/Chroot"))

	// Allowed View on the target: the handler is reached.
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/companies/acme", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(true, nil)

	ai = newTestInterceptor(mockClient, cache, "user-123")
	handlerCalled := false
	_, err := ai.UnaryInterceptor()(context.Background(), &pb.ChrootRequest{Subdir: "companies/acme"},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Chroot"},
		func(ctx context.Context, req interface{}) (interface{}, error) {
			handlerCalled = true
			return &pb.ChrootResponse{}, nil
		})
	assert.NoError(t, err)
	assert.True(t, handlerCalled, "allowed chroot reaches the handler")
	mockClient.AssertExpectations(t)

	// Denied View: PermissionDenied before the handler; the caller's session
	// root is untouched (the handler is never reached).
	deny := &mockAuthzClient{}
	deny.On("CheckPermission", mock.Anything, "user-123",
		"/companies/acme", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(false, nil)
	ai = newTestInterceptor(deny, cache, "user-123")
	handlerCalled = false
	_, err = ai.UnaryInterceptor()(context.Background(), &pb.ChrootRequest{Subdir: "companies/acme"},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Chroot"},
		func(ctx context.Context, req interface{}) (interface{}, error) {
			handlerCalled = true
			return &pb.ChrootResponse{}, nil
		})
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, handlerCalled, "denied chroot must not reach the handler")
	deny.AssertExpectations(t)

	// Normalization: "//companies//acme/" checks the same normalized path.
	norm := &mockAuthzClient{}
	norm.On("CheckPermission", mock.Anything, "user-123",
		"/companies/acme", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(true, nil)
	ai = newTestInterceptor(norm, cache, "user-123")
	_, err = ai.UnaryInterceptor()(context.Background(), &pb.ChrootRequest{Subdir: "/companies//acme/"},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Chroot"},
		func(ctx context.Context, req interface{}) (interface{}, error) {
			return &pb.ChrootResponse{}, nil
		})
	assert.NoError(t, err)
	norm.AssertExpectations(t)

	// Volume root: "/" with View is always allowed — no authz service call.
	root := &mockAuthzClient{}
	ai = newTestInterceptor(root, cache, "user-123")
	_, err = ai.UnaryInterceptor()(context.Background(), &pb.ChrootRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Chroot"},
		func(ctx context.Context, req interface{}) (interface{}, error) {
			return &pb.ChrootResponse{}, nil
		})
	assert.NoError(t, err)
	root.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestRequiredPermission_View(t *testing.T) {
	ai := &AuthzInterceptor{}

	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.MetaService/Lookup"))
	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.MetaService/GetAttr"))
	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.MetaService/ReadLink"))
}

func TestRequiredPermission_Readdir(t *testing.T) {
	ai := &AuthzInterceptor{}

	// Readdir is handled by post-filter in handler, not by interceptor
	assert.Equal(t, AuthzPermissionNone, ai.requiredPermission("/pb.MetaService/Readdir"))
}

func TestRequiredPermission_Read(t *testing.T) {
	ai := &AuthzInterceptor{}

	assert.Equal(t, AuthzPermissionRead, ai.requiredPermission("/pb.MetaService/Open"))
	assert.Equal(t, AuthzPermissionRead, ai.requiredPermission("/pb.MetaService/Read"))
}

func TestRequiredPermission_Write(t *testing.T) {
	ai := &AuthzInterceptor{}

	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/Create"))
	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/Write"))
	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/Unlink"))
	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/Mkdir"))
	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/Rename"))
	assert.Equal(t, AuthzPermissionWrite, ai.requiredPermission("/pb.MetaService/SetAttr"))
}

func TestRequiredPermission_Close(t *testing.T) {
	ai := &AuthzInterceptor{}

	// Close should be View (not Write) — read-only files should not require Write
	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.MetaService/Close"))
}

func TestRequiredPermission_Admin(t *testing.T) {
	ai := &AuthzInterceptor{}

	assert.Equal(t, AuthzPermissionAdmin, ai.requiredPermission("/pb.MetaService/GetFormat"))
	assert.Equal(t, AuthzPermissionAdmin, ai.requiredPermission("/pb.MetaService/Compact"))
	assert.Equal(t, AuthzPermissionAdmin, ai.requiredPermission("/pb.MetaService/HandleQuota"))
	assert.Equal(t, AuthzPermissionAdmin, ai.requiredPermission("/pb.MetaService/Remove"))
}

func TestRequiredPermission_Unknown(t *testing.T) {
	ai := &AuthzInterceptor{}

	// Unknown methods should be denied for everyone
	assert.Equal(t, AuthzPermissionDenied, ai.requiredPermission("/pb.MetaService/NonExistentMethod"))
}

func TestInterceptor_AllowsWithoutAuthz(t *testing.T) {
	// When authz is disabled (no client), all requests pass through
	ai := NewAuthzInterceptor(nil, NewInodePathCache(0), nil)
	assert.False(t, ai.enabled)

	interceptor := ai.UnaryInterceptor()
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		return &pb.GetAttrResponse{}, nil
	}

	resp, err := interceptor(context.Background(), &pb.GetAttrRequest{Inode: 1},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
}

func TestInterceptor_DeniesUnauthorizedAccess(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/company-abc/secret/file.exr")

	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/company-abc/secret/file.exr", AuthzPermissionRead, authzpb.Operation_OP_OTHER).Return(false, nil)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		return &pb.OpenResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.OpenRequest{Inode: 100},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Open"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
}

func TestInterceptor_AllowsAuthorizedAccess(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/company-abc/projects/file.exr")

	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/company-abc/projects/file.exr", AuthzPermissionRead, authzpb.Operation_OP_OTHER).Return(true, nil)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.OpenResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.OpenRequest{Inode: 100},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Open"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler should be called when authorized")
}

func TestInterceptor_DenyUnmappedInode(t *testing.T) {
	ai := newTestInterceptor(&mockAuthzClient{}, NewInodePathCache(0), "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.OpenResponse{}, nil
	}

	// Inode 999 is not in cache — should deny (deny-by-default)
	_, err := interceptor(context.Background(), &pb.OpenRequest{Inode: 999},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Open"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, called, "handler should NOT be called for unmapped inodes")
}

func TestInterceptor_DenyOnAuthzError(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/file")

	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/file", AuthzPermissionRead, authzpb.Operation_OP_OTHER).Return(false, assert.AnError)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.OpenResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.OpenRequest{Inode: 100},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Open"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, called, "handler should NOT be called when authz service errors")
}

func TestInterceptor_AllowsLookupChecksParent(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	// Root is always in cache; Lookup on root parent is short-circuited (always allowed)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.LookupResponse{Inode: 12345}, nil
	}

	_, err := interceptor(context.Background(), &pb.LookupRequest{Parent: 1, Name: "company-abc"},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Lookup"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler should be called for Lookup on root (always allowed)")
}

func TestInterceptor_SkipsLifecycleMethods(t *testing.T) {
	ai := newTestInterceptor(&mockAuthzClient{}, NewInodePathCache(0), "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.InitResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.InitRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Init"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "lifecycle methods should skip authz check")
}

func TestInterceptor_DeniesNonAdminOnAdminOps(t *testing.T) {
	mockClient := &mockAuthzClient{}
	mockClient.On("CheckOrganizationAdmin", mock.Anything, "user-123").Return(false, nil)

	ai := newTestInterceptor(mockClient, NewInodePathCache(0), "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.GetFormatResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.GetFormatRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetFormat"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, called, "handler should NOT be called for non-admin on admin ops")
}

func TestInterceptor_AllowsAdminOnAdminOps(t *testing.T) {
	mockClient := &mockAuthzClient{}
	mockClient.On("CheckOrganizationAdmin", mock.Anything, "admin-user").Return(true, nil)

	ai := newTestInterceptor(mockClient, NewInodePathCache(0), "admin-user")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.GetFormatResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.GetFormatRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetFormat"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler should be called for org admin on admin ops")
}

func TestInterceptor_SkipsReaddir(t *testing.T) {
	// Readdir is handled by post-filter in the handler, not by interceptor
	ai := newTestInterceptor(&mockAuthzClient{}, NewInodePathCache(0), "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.ReaddirResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.ReaddirRequest{Inode: 100},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Readdir"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "Readdir should skip interceptor (post-filter in handler)")
}

func TestInterceptor_DenyUnknownMethod(t *testing.T) {
	ai := newTestInterceptor(&mockAuthzClient{}, NewInodePathCache(0), "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return nil, nil
	}

	_, err := interceptor(context.Background(), &pb.GetAttrRequest{Inode: 1},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/NonExistentMethod"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, called, "handler should NOT be called for unknown methods")
}

func TestInterceptor_DenyEmptyUserID(t *testing.T) {
	ai := newTestInterceptor(&mockAuthzClient{}, NewInodePathCache(0), "")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.GetAttrResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.GetAttrRequest{Inode: 1},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, st.Code())
	assert.False(t, called, "handler should NOT be called without authenticated user")
}

func TestInterceptor_RenameRequiresBothParents(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	// Only source parent is in cache; destination parent is missing
	cache.Set(100, "/src-dir")

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.RenameResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.RenameRequest{
		ParentSrc: 100, NameSrc: "file",
		ParentDst: 999, NameDst: "file2", // 999 not in cache
	}, &grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Rename"}, handler)

	assert.Error(t, err)
	assert.False(t, called, "handler should NOT be called when dst parent is missing")
}

func TestInterceptor_LinkRequiresBothPaths(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	// Only destination parent is in cache; source inode is missing
	cache.Set(200, "/dst-dir")

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.LinkResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.LinkRequest{
		InodeSrc: 999, Parent: 200, Name: "link", // 999 not in cache
	}, &grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Link"}, handler)

	assert.Error(t, err)
	assert.False(t, called, "handler should NOT be called when src inode is missing")
}

func TestInterceptor_CopyFileRangeRequiresBothPaths(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/src-file")
	// destination inode not in cache

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.CopyFileRangeResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.CopyFileRangeRequest{
		Fin: 100, Fout: 999, // 999 not in cache
	}, &grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/CopyFileRange"}, handler)

	assert.Error(t, err)
	assert.False(t, called, "handler should NOT be called when dst inode is missing")
}

func TestInterceptor_NewSlice_Allowed(t *testing.T) {
	// NewSlice allocates a slice id on volume capacity and carries no inode;
	// it writes and leaks nothing. Data becomes user-visible only when the
	// slice is committed via Write, which is path-checked. Any authenticated
	// user must pass through without an authz service call ("/" + View is
	// always allowed).
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.NewSliceResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.NewSliceRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/NewSlice"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler should be called for NewSlice (nothing to path-check)")
	mockClient.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestInterceptor_OpenWriteFlagsRequiresWrite(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/file")

	// O_WRONLY=1 → requires Write permission
	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/file", AuthzPermissionWrite, authzpb.Operation_OP_OTHER).Return(true, nil)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.OpenResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.OpenRequest{Inode: 100, Flags: 1}, // O_WRONLY
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Open"}, handler)

	assert.NoError(t, err)
	assert.True(t, called)
	mockClient.AssertExpectations(t)
}

func TestInterceptor_AccessR_OKRequiresRead(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	cache.Set(100, "/file")

	// R_OK=4 → requires Read permission
	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/file", AuthzPermissionRead, authzpb.Operation_OP_OTHER).Return(true, nil)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.AccessResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.AccessRequest{Inode: 100, Modemask: 4}, // R_OK
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Access"}, handler)

	assert.NoError(t, err)
	assert.True(t, called)
	mockClient.AssertExpectations(t)
}

func TestPermissionFromFlags(t *testing.T) {
	// O_RDONLY=0 → Read
	assert.Equal(t, AuthzPermissionRead, permissionFromFlags(0))
	// O_WRONLY=1 → Write
	assert.Equal(t, AuthzPermissionWrite, permissionFromFlags(1))
	// O_RDWR=2 → Write
	assert.Equal(t, AuthzPermissionWrite, permissionFromFlags(2))
}

func TestPermissionFromAccessMask(t *testing.T) {
	// F_OK=0 → View
	assert.Equal(t, AuthzPermissionView, permissionFromAccessMask(0))
	// R_OK=4 → Read
	assert.Equal(t, AuthzPermissionRead, permissionFromAccessMask(4))
	// W_OK=2 → Write
	assert.Equal(t, AuthzPermissionWrite, permissionFromAccessMask(2))
	// X_OK=1 → View
	assert.Equal(t, AuthzPermissionView, permissionFromAccessMask(1))
}

func TestAuthzInterceptor_RootPathViewAlwaysAllowed(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	// Root inode (1) is pre-populated with "/"

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.GetAttrResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.GetAttrRequest{Inode: 1},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler should be called for root GetAttr (View always allowed)")
	// CheckPermission must NOT have been called
	mockClient.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestAuthzInterceptor_RootPathWriteStillChecked(t *testing.T) {
	mockClient := &mockAuthzClient{}
	cache := NewInodePathCache(0)
	// Root inode (1) is pre-populated with "/"

	// Write on root should still go through authz service (not always-allowed);
	// the Mkdir RPC is reported with the OP_MKDIR operation context and the
	// CHILD path ("/new-company/" — stripped to "new-company", not a known
	// company → denied)
	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/new-company/", AuthzPermissionWrite, authzpb.Operation_OP_MKDIR).Return(false, nil)

	ai := newTestInterceptor(mockClient, cache, "user-123")
	interceptor := ai.UnaryInterceptor()

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.MkdirResponse{}, nil
	}

	_, err := interceptor(context.Background(), &pb.MkdirRequest{Parent: 1, Name: "new-company"},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Mkdir"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.False(t, called, "handler should NOT be called for Write on root (not always-allowed)")
	mockClient.AssertExpectations(t)
}

func TestIsAlwaysAllowed(t *testing.T) {
	// Root + View → always allowed
	assert.True(t, isAlwaysAllowed("/", AuthzPermissionView))
	// Root + Write → NOT always allowed
	assert.False(t, isAlwaysAllowed("/", AuthzPermissionWrite))
	// Root + Read → NOT always allowed
	assert.False(t, isAlwaysAllowed("/", AuthzPermissionRead))
	// Non-root + View → NOT always allowed
	assert.False(t, isAlwaysAllowed("/company-abc", AuthzPermissionView))
	// Non-root + Write → NOT always allowed
	assert.False(t, isAlwaysAllowed("/company-abc/file.exr", AuthzPermissionWrite))
}

func TestExtractUserIDFromOIDC(t *testing.T) {
	t.Run("valid UUID sub is returned unchanged", func(t *testing.T) {
		sub := uuid.New().String()
		ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: sub})
		userID, err := extractUserIDFromOIDC(ctx)
		assert.NoError(t, err)
		assert.Equal(t, sub, userID)
	})

	t.Run("non-UUID sub is rejected", func(t *testing.T) {
		ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: "not-a-uuid"})
		_, err := extractUserIDFromOIDC(ctx)
		assert.Error(t, err)
	})

	t.Run("empty sub is rejected", func(t *testing.T) {
		ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: ""})
		_, err := extractUserIDFromOIDC(ctx)
		assert.Error(t, err)
	})

	t.Run("no claims in context is rejected", func(t *testing.T) {
		_, err := extractUserIDFromOIDC(context.Background())
		assert.Error(t, err)
	})
}

func TestInterceptor_NonUUIDSub_Unauthenticated(t *testing.T) {
	mockClient := new(mockAuthzClient)
	cache := NewInodePathCache(100)
	ai := NewAuthzInterceptor(mockClient, cache, nil)
	// default extractor (extractUserIDFromOIDC) with a non-UUID sub
	ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: "bad-subject"})

	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		t.Fatal("handler must not be called")
		return nil, nil
	}
	_, err := ai.UnaryInterceptor()(ctx, &pb.GetAttrRequest{Inode: 1},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, st.Code())
}

// TestInterceptor_StsProxyService (task 7.12, ADR-003): the STS pass-through is
// authz-gated on the platform (Read on the company), so the proxy interceptor
// only authenticates — an authenticated session reaches the handler without any
// authz service call; a session without identity is rejected.
func TestInterceptor_StsProxyService(t *testing.T) {
	ai := &AuthzInterceptor{}
	assert.Equal(t, AuthzPermissionView, ai.requiredPermission("/pb.StsProxyService/GetSTSCredentials"))

	t.Run("authenticated session passes without authz call", func(t *testing.T) {
		mockClient := &mockAuthzClient{}
		ai := NewAuthzInterceptor(mockClient, NewInodePathCache(0), nil)
		sub := uuid.New().String()
		ctx := oidc.WithIDToken(context.Background(), &oidc.IDToken{Subject: sub})

		called := false
		handler := func(ctx context.Context, req interface{}) (interface{}, error) {
			called = true
			return &pb.StsCredentialsResponse{}, nil
		}
		_, err := ai.UnaryInterceptor()(ctx, &pb.StsCredentialsRequest{Path: "/companies/comp-1"},
			&grpc.UnaryServerInfo{FullMethod: "/pb.StsProxyService/GetSTSCredentials"}, handler)

		assert.NoError(t, err)
		assert.True(t, called, "an authenticated session must reach the handler")
		mockClient.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("no identity is unauthenticated", func(t *testing.T) {
		mockClient := &mockAuthzClient{}
		ai := NewAuthzInterceptor(mockClient, NewInodePathCache(0), nil)

		handler := func(ctx context.Context, req interface{}) (interface{}, error) {
			t.Fatal("handler must not be called")
			return nil, nil
		}
		_, err := ai.UnaryInterceptor()(context.Background(), &pb.StsCredentialsRequest{Path: "/companies/comp-1"},
			&grpc.UnaryServerInfo{FullMethod: "/pb.StsProxyService/GetSTSCredentials"}, handler)

		assert.Error(t, err)
		st, ok := status.FromError(err)
		assert.True(t, ok)
		assert.Equal(t, codes.Unauthenticated, st.Code())
	})
}

// --- Inode path recovery at the interceptor (fix-meta-proxy-session-churn,
// delta spec "Authorization interceptor" scenarios) ---

// recoveryTestInterceptor builds an interceptor wired to server-side recovery
// over the fake tree engine, with a cold inode→path cache (fresh proxy).
func recoveryTestInterceptor(t *testing.T, engine *fakeTreeMeta, userID string) (*AuthzInterceptor, *mockAuthzClient, *InodePathCache) {
	t.Helper()
	cache := NewInodePathCache(0)
	client := &mockAuthzClient{}
	ai := newTestInterceptor(client, cache, userID)
	ai.SetPathResolver(newPathResolver(engine, cache))
	return ai, client, cache
}

// TestInterceptor_UnresolvedPathRecoveredByEngine: a request referencing an
// inode missing from the cache (fresh proxy) is authorized against the path
// reconstructed from the engine, exactly as if it had been cached, and the
// recovery warms the ancestor chain.
func TestInterceptor_UnresolvedPathRecoveredByEngine(t *testing.T) {
	engine := churnTree() // /a/b/c/f.exr = inode 13
	ai, client, cache := recoveryTestInterceptor(t, engine, "user-1")

	client.On("CheckPermission", mock.Anything, "user-1",
		"/a/b/c/f.exr", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(true, nil)

	called := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		called = true
		return &pb.GetAttrResponse{}, nil
	}
	_, err := ai.UnaryInterceptor()(context.Background(), &pb.GetAttrRequest{Inode: 13},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	assert.NoError(t, err)
	assert.True(t, called, "handler must run when the recovered path is authorized")
	client.AssertExpectations(t)
	assert.Equal(t, "/a/b/c/f.exr", cache.Get(context.Background(), 13), "recovery must repopulate the cache")
}

// TestInterceptor_RecoveryGoneReturnsENOENT: when the engine reports the
// referenced inode missing, the RPC fails with codes.NotFound (the client
// maps it to ENOENT) instead of a permission denial.
func TestInterceptor_RecoveryGoneReturnsENOENT(t *testing.T) {
	engine := churnTree()
	ai, client, _ := recoveryTestInterceptor(t, engine, "user-1")

	handlerCalled := false
	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		handlerCalled = true
		return &pb.GetAttrResponse{}, nil
	}
	_, err := ai.UnaryInterceptor()(context.Background(), &pb.GetAttrRequest{Inode: 999},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.NotFound, st.Code(), "a vanished inode must answer NotFound (ENOENT)")
	assert.False(t, handlerCalled)
	client.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// TestInterceptor_RecoveryFailureStillDenies: cycle / depth cap / engine
// error during reconstruction fail closed with the same deny as an
// unresolved path (I3) — no authz call, no handler.
func TestInterceptor_RecoveryFailureStillDenies(t *testing.T) {
	cases := []struct {
		name   string
		engine *fakeTreeMeta
	}{
		{"engine error", churnTree().failGetAttr(10, syscall.EIO)},
		{"cycle", func() *fakeTreeMeta {
			e := churnTree()
			e.attrs[10].Parent = 11 // corrupt the chain into a loop
			return e
		}()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ai, client, _ := recoveryTestInterceptor(t, c.engine, "user-1")

			handlerCalled := false
			handler := func(ctx context.Context, req interface{}) (interface{}, error) {
				handlerCalled = true
				return &pb.GetAttrResponse{}, nil
			}
			_, err := ai.UnaryInterceptor()(context.Background(), &pb.GetAttrRequest{Inode: 13},
				&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)

			st, ok := status.FromError(err)
			assert.True(t, ok)
			assert.Equal(t, codes.PermissionDenied, st.Code(), "recovery failure must preserve the deny")
			assert.False(t, handlerCalled)
			client.AssertNotCalled(t, "CheckPermission", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// TestAuthzDenyLoggedAtWarn (spec fix-meta-proxy-per-session-chroot, "Authz
// decision logging"): every authz denial is logged at Warn with the key=value
// fields user= method= path= perm= — the resolved volume path, or "-" when the
// path did not resolve; allows keep their Trace level and never appear as
// "authz denied".
func TestAuthzDenyLoggedAtWarn(t *testing.T) {
	cap := captureLogger(t, authzLogger)
	authzLogger.SetLevel(logrus.TraceLevel) // allows are Trace: capture them too

	handler := func(ctx context.Context, req interface{}) (interface{}, error) {
		return &pb.LookupResponse{}, nil
	}

	// 1. Denied by policy on a resolved path: Warn with the full field set.
	mockClient := &mockAuthzClient{}
	mockClient.On("CheckPermission", mock.Anything, "user-123",
		"/companies", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(false, nil).Once()
	cache := NewInodePathCache(0)
	cache.Set(10, "/companies")
	ai := newTestInterceptor(mockClient, cache, "user-123")

	_, err := ai.UnaryInterceptor()(context.Background(), &pb.LookupRequest{Parent: 10},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Lookup"}, handler)
	assert.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	denied := cap.messages("authz denied")
	assert.Len(t, denied, 1, "exactly one deny record for the denied call")
	if len(denied) == 1 {
		assert.Contains(t, denied[0], "user=user-123")
		assert.Contains(t, denied[0], "method=/pb.MetaService/Lookup")
		assert.Contains(t, denied[0], "path=/companies")
		assert.Contains(t, denied[0], "perm=1")
	}
	for _, e := range cap.all() {
		if strings.HasPrefix(e.Message, "authz denied") {
			assert.Equal(t, logrus.WarnLevel, e.Level, "denials are Warn, never Debug")
		}
	}

	// 2. Path did not resolve (fail-closed deny): Warn with path=-.
	_, err = ai.UnaryInterceptor()(context.Background(), &pb.GetAttrRequest{Inode: 99},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/GetAttr"}, handler)
	assert.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	unresolved := cap.messages("authz denied")
	assert.Len(t, unresolved, 2, "the unresolved-path deny adds one record")
	assert.Contains(t, unresolved[1], "method=/pb.MetaService/GetAttr")
	assert.Contains(t, unresolved[1], "path=-", "an unresolved path renders as -")
	assert.Contains(t, unresolved[1], "perm=1")

	// 3. Allowed: stays at Trace, no "authz denied" record.
	allowedClient := &mockAuthzClient{}
	allowedClient.On("CheckPermission", mock.Anything, "user-123",
		"/companies", AuthzPermissionView, authzpb.Operation_OP_OTHER).Return(true, nil).Once()
	aiAllowed := newTestInterceptor(allowedClient, cache, "user-123")
	_, err = aiAllowed.UnaryInterceptor()(context.Background(), &pb.LookupRequest{Parent: 10},
		&grpc.UnaryServerInfo{FullMethod: "/pb.MetaService/Lookup"}, handler)
	assert.NoError(t, err)
	assert.Len(t, cap.messages("authz denied"), 2, "an allow adds no deny record")

	traceChecks := 0
	for _, e := range cap.all() {
		if strings.HasPrefix(e.Message, "Authz check: ") {
			traceChecks++
			assert.Equal(t, logrus.TraceLevel, e.Level, "allow decisions stay at Trace")
			assert.Contains(t, e.Message, "method=/pb.MetaService/Lookup")
			assert.Contains(t, e.Message, "user=user-123")
			assert.Contains(t, e.Message, "path=/companies")
		}
	}
	assert.Equal(t, 2, traceChecks, "both allowed calls logged their decision at Trace")
}

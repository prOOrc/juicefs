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
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	snappb "github.com/juicedata/juicefs/pkg/meta/snapshot_pb"
)

// snapshotTestHarness wires a TreeSnapshotServer with its auth interceptor
// over a loopback gRPC connection, mirroring the cmd/snapshot.go assembly.
type snapshotTestHarness struct {
	srv    *TreeSnapshotServer
	client snappb.TreeSnapshotClient
	stop   func()
}

// fakeFullMeta lifts the narrow fake to the full Meta interface the exported
// constructor takes; only Lookup and Readdir are reachable from a walk, the
// rest stays on the nil embedded interface.
type fakeFullMeta struct {
	Meta
	m *fakeSnapshotMeta
}

func (f *fakeFullMeta) Lookup(ctx Context, parent Ino, name string, inode *Ino, attr *Attr, checkPerm bool) syscall.Errno {
	return f.m.Lookup(ctx, parent, name, inode, attr, checkPerm)
}

func (f *fakeFullMeta) Readdir(ctx Context, inode Ino, wantattr uint8, entries *[]*Entry) syscall.Errno {
	return f.m.Readdir(ctx, inode, wantattr, entries)
}

func newSnapshotTestServer(t *testing.T, m *fakeSnapshotMeta, opts SnapshotServerOptions, resolver GatewayCredentialResolver) *snapshotTestHarness {
	t.Helper()
	srv := NewTreeSnapshotServer(&fakeFullMeta{m: m}, opts)
	grpcSrv := grpc.NewServer(grpc.ChainStreamInterceptor(srv.AuthStreamInterceptor(resolver)))
	snappb.RegisterTreeSnapshotServer(grpcSrv, srv)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	h := &snapshotTestHarness{
		srv:    srv,
		client: snappb.NewTreeSnapshotClient(conn),
	}
	h.stop = func() {
		srv.Shutdown()
		_ = conn.Close()
		grpcSrv.Stop()
	}
	t.Cleanup(h.stop)
	return h
}

// fakeCredentialResolver answers from canned state.
type fakeCredentialResolver struct {
	creds *GatewayCredentials
	err   error
}

func (r *fakeCredentialResolver) ResolveGatewayCredentials(ctx context.Context, accessKey string) (*GatewayCredentials, error) {
	return r.creds, r.err
}

const snapshotTestSecret = "good-secret"

func snapshotTestResolver() GatewayCredentialResolver {
	return &fakeCredentialResolver{creds: &GatewayCredentials{
		SecretDigest: sha256.Sum256([]byte(snapshotTestSecret)),
		FacilityID:   "facility-1",
	}}
}

func gatewayAuthCtx(ctx context.Context, key, secret string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, MetadataAccessKey, key, MetadataAccessSecret, secret)
}

func snapshotTestTree() *fakeSnapshotMeta {
	fm := newFakeSnapshotMeta()
	fm.dirs[RootInode] = []*Entry{{Inode: 2, Name: []byte("companies"), Attr: &Attr{Typ: TypeDirectory}}}
	fm.addDir(2, "c1", 10, snapshotTestMtime)
	fm.addFile(10, "render.exr", 11, 12345, snapshotTestMtime)
	fm.addDir(10, "empty", 13, snapshotTestMtime)
	return fm
}

// TestSnapshotWalkFullStream covers the happy path end to end (task 4F.6):
// auth passes, entries stream in batches, the summary terminates the stream
// with self-validating counters, and the response carries the correlation
// headers.
func TestSnapshotWalkFullStream(t *testing.T) {
	h := newSnapshotTestServer(t, snapshotTestTree(), SnapshotServerOptions{
		WalkConcurrency: 4,
		MaxWalks:        8,
		MetaReady:       true,
	}, snapshotTestResolver())

	stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}, FacilityId: "facility-1"})
	require.NoError(t, err)

	hdr, err := stream.Header()
	require.NoError(t, err)
	assert.NotEmpty(t, hdr.Get("walk-id"), "the stream carries a walk-id for correlation")
	assert.NotEmpty(t, hdr.Get("server-version"))

	var entries []string
	var dirs, files uint64
	var summary *snappb.WalkSummary
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		switch e := ev.Event.(type) {
		case *snappb.WalkEvent_Batch:
			for _, entry := range e.Batch.Entries {
				entries = append(entries, entry.Path)
				if entry.IsDir {
					dirs++
				} else {
					files++
				}
			}
		case *snappb.WalkEvent_Summary:
			summary = e.Summary
		}
	}
	require.NotNil(t, summary, "a successful walk ends with the summary")
	assert.ElementsMatch(t, []string{"companies/c1", "companies/c1/render.exr", "companies/c1/empty"}, entries)
	assert.EqualValues(t, 3, summary.EntryCount)
	assert.EqualValues(t, 2, summary.DirectoryCount)
	assert.EqualValues(t, 1, summary.FileCount)
	assert.EqualValues(t, dirs, summary.DirectoryCount)
	assert.EqualValues(t, files, summary.FileCount)
	// WalkDurationMs is informational; a fast walk legitimately reports 0.

	entry, err := stream.Recv()
	assert.ErrorIs(t, err, io.EOF, "the stream ends right after the summary")
	assert.Nil(t, entry)

	assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.walkTotal.WithLabelValues("ok")))
	assert.EqualValues(t, 0, testutil.ToFloat64(h.srv.metrics.walksActive))
	// The per-kind entry counters mirror the fixture (2 dirs, 1 file) and
	// endWalk — which observes the duration histogram — runs before the
	// final EOF, so both are stable here.
	assert.EqualValues(t, 2, testutil.ToFloat64(h.srv.metrics.entriesSent.WithLabelValues("dir")))
	assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.entriesSent.WithLabelValues("file")))
	var m dto.Metric
	require.NoError(t, h.srv.metrics.walkDuration.Write(&m))
	assert.Positive(t, m.GetHistogram().GetSampleCount(), "the duration histogram observed the walk")
}

// TestSnapshotWalkEntryShape checks the wire shape of one entry: mtime in
// Unix microseconds rounded down, size in bytes, no trailing slash.
func TestSnapshotWalkEntryShape(t *testing.T) {
	h := newSnapshotTestServer(t, snapshotTestTree(), SnapshotServerOptions{
		WalkConcurrency: 1,
		MetaReady:       true,
	}, snapshotTestResolver())

	stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"/companies/"}, FacilityId: "facility-1"})
	require.NoError(t, err)

	seen := make(map[string]*snappb.Entry)
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if batch, ok := ev.Event.(*snappb.WalkEvent_Batch); ok {
			for _, entry := range batch.Batch.Entries {
				seen[entry.Path] = entry
			}
		}
	}
	e := seen["companies/c1/render.exr"]
	require.NotNil(t, e)
	assert.False(t, e.IsDir)
	assert.EqualValues(t, 12345, e.Size)
	assert.EqualValues(t, 1700000000*1_000_000+500_000, e.MtimeUnixMicro)
	assert.False(t, len(e.Path) > 0 && e.Path[len(e.Path)-1] == '/')
}

// TestSnapshotWalkRejected covers the pre-stream rejections: empty roots,
// unknown root path, engine not ready. Stream RPCs report the rejection on
// the first Recv, not on stream creation.
func TestSnapshotWalkRejected(t *testing.T) {
	fm := snapshotTestTree()
	h := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: true}, snapshotTestResolver())

	stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret), &snappb.WalkRequest{})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "empty roots are invalid")

	stream, err = h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies/nope"}})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "an unknown root is invalid")
	assert.EqualValues(t, 2, testutil.ToFloat64(h.srv.metrics.walkRejected.WithLabelValues("invalid")))

	notReady := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: false}, snapshotTestResolver())
	stream, err = notReady.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err), "walks are refused while the engine is not ready")
	assert.EqualValues(t, 1, testutil.ToFloat64(notReady.srv.metrics.walkRejected.WithLabelValues("meta")))
}

// TestSnapshotWalkAuthRejected walks the fail-closed auth matrix (task 4F.6):
// missing/malformed metadata, an unknown key (resolver error), a wrong
// secret — all Unauthenticated, none reach the walk.
func TestSnapshotWalkAuthRejected(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		secret   string
		resolver GatewayCredentialResolver
	}{
		{"unknown key fails closed", "AKIA-unknown", snapshotTestSecret, &fakeCredentialResolver{err: errGatewayCredentialsRejected}},
		{"keymanager outage fails closed", "AKIA1", snapshotTestSecret, &fakeCredentialResolver{err: errors.New("keymanager unavailable")}},
		{"wrong secret", "AKIA1", "not-the-secret", snapshotTestResolver()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newSnapshotTestServer(t, snapshotTestTree(), SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: true}, c.resolver)
			stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), c.key, c.secret), &snappb.WalkRequest{Roots: []string{"companies"}})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Error(t, err)
			assert.Equal(t, codes.Unauthenticated, status.Code(err))
			assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.walkRejected.WithLabelValues("auth")))
		})
	}

	t.Run("missing metadata", func(t *testing.T) {
		h := newSnapshotTestServer(t, snapshotTestTree(), SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: true}, snapshotTestResolver())
		stream, err := h.client.Walk(context.Background(), &snappb.WalkRequest{Roots: []string{"companies"}})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})
}

// TestSnapshotWalkBusyResourceExhausted: a blocked walk holds the single
// slot, a concurrent walk is rejected with ResourceExhausted, and the slot
// frees after the walk ends.
func TestSnapshotWalkBusyResourceExhausted(t *testing.T) {
	fm := snapshotTestTree()
	release := make(chan struct{})
	fm.readdirHook = func(ino Ino, ctx Context) {
		if ino == 2 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	h := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 1, MetaReady: true}, snapshotTestResolver())

	first, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)

	// Wait until the first walk holds the slot.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(h.srv.metrics.walksActive) == 1
	}, 2*time.Second, 10*time.Millisecond)

	second, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)
	_, err = second.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.walkRejected.WithLabelValues("busy")))

	close(release)
	// The first walk finishes successfully and frees the slot.
	var summary *snappb.WalkSummary
	for {
		ev, err := first.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if s, ok := ev.Event.(*snappb.WalkEvent_Summary); ok {
			summary = s.Summary
		}
	}
	require.NotNil(t, summary)
	assert.Eventually(t, func() bool {
		next, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
			&snappb.WalkRequest{Roots: []string{"companies"}})
		if err != nil {
			return false
		}
		_, err = next.Recv()
		return err == nil || err == io.EOF
	}, 5*time.Second, 20*time.Millisecond, "a new walk is served after the slot frees")
}

// TestSnapshotWalkReaddirFailureInternal: a meta failure after the walk
// started fails the stream with Internal and never sends a summary.
func TestSnapshotWalkReaddirFailureInternal(t *testing.T) {
	fm := snapshotTestTree()
	fm.readdirErr[13] = syscall.EIO // the empty dir inode
	h := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: true}, snapshotTestResolver())

	stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)

	sawSummary := false
	var lastErr error
	for {
		ev, err := stream.Recv()
		if err != nil {
			lastErr = err
			break
		}
		if _, ok := ev.Event.(*snappb.WalkEvent_Summary); ok {
			sawSummary = true
		}
	}
	require.Error(t, lastErr)
	assert.Equal(t, codes.Internal, status.Code(lastErr))
	assert.False(t, sawSummary, "a failed walk never reports a summary")
	assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.walkTotal.WithLabelValues("failed")))
}

// TestSnapshotWalkClientCancel: a departing client cancels the walk on the
// server; the active gauge returns to zero and the outcome is counted as
// cancelled. A blocked subdirectory Readdir keeps the walk alive after the
// first batch, so the cancellation cannot race a fast walk finishing first.
func TestSnapshotWalkClientCancel(t *testing.T) {
	fm := newFakeSnapshotMeta()
	fm.dirs[RootInode] = nil
	for i := 0; i < 2000; i++ {
		fm.addFile(RootInode, fmt.Sprintf("f%04d", i), Ino(100+i), 1, snapshotTestMtime)
	}
	fm.addDir(RootInode, "sub", 9, snapshotTestMtime)
	release := make(chan struct{})
	defer close(release)
	fm.readdirHook = func(ino Ino, ctx Context) {
		if ino == 9 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	h := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 4, MaxWalks: 8, MetaReady: true}, snapshotTestResolver())

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := h.client.Walk(gatewayAuthCtx(ctx, "AKIA1", snapshotTestSecret), &snappb.WalkRequest{Roots: []string{""}})
	require.NoError(t, err)

	// Read one message, then leave while the walk is still blocked on the
	// subdirectory.
	_, err = stream.Recv()
	require.NoError(t, err)
	cancel()
	_, err = stream.Recv()
	require.Error(t, err)

	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(h.srv.metrics.walksActive) == 0
	}, 5*time.Second, 10*time.Millisecond, "the walk pipeline is torn down after the client leaves")
	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(h.srv.metrics.walkTotal.WithLabelValues("cancelled")) == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// TestSnapshotServerShutdownDrains: Shutdown cancels the in-flight walk
// (drain-by-cancel) with Unavailable, and the walk gate refuses new walks.
func TestSnapshotServerShutdownDrains(t *testing.T) {
	fm := snapshotTestTree()
	release := make(chan struct{})
	defer close(release)
	fm.readdirHook = func(ino Ino, ctx Context) {
		if ino == 2 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	h := newSnapshotTestServer(t, fm, SnapshotServerOptions{WalkConcurrency: 2, MaxWalks: 8, MetaReady: true}, snapshotTestResolver())

	stream, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(h.srv.metrics.walksActive) == 1
	}, 2*time.Second, 10*time.Millisecond)

	h.srv.Shutdown()
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err), "in-flight walks end Unavailable on shutdown")
	assert.EqualValues(t, 1, testutil.ToFloat64(h.srv.metrics.walkTotal.WithLabelValues("drained")))

	draining, err := h.client.Walk(gatewayAuthCtx(context.Background(), "AKIA1", snapshotTestSecret),
		&snappb.WalkRequest{Roots: []string{"companies"}})
	require.NoError(t, err)
	_, err = draining.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err), "new walks are refused while draining")
}

// TestSnapshotServerMetricsUnregistered: a server without a registerer keeps
// its collectors working but out of any registry.
func TestSnapshotServerMetricsUnregistered(t *testing.T) {
	srv := NewTreeSnapshotServer(&fakeFullMeta{m: newFakeSnapshotMeta()}, SnapshotServerOptions{WalkConcurrency: 1, MaxWalks: 1})
	assert.NotNil(t, srv.metrics.walksActive)
	srv.endWalk(walkOutcomeOK, time.Now(), nil)
	assert.EqualValues(t, 1, testutil.ToFloat64(srv.metrics.walkTotal.WithLabelValues("ok")))
}

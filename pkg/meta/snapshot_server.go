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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/juicedata/juicefs/pkg/meta/snapshot_pb"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/version"
)

var loggerSnapshot = utils.GetLogger("juicefs-snapshot")

// Streaming layout of a walk (change add-consolidation-scan-sources, D8 v2
// constants; changing them is a fork release): entries flow through a
// bounded channel — a slow consumer throttles the traversal instead of
// growing memory — and leave in batches over the stream.
const (
	// snapshotEntryBuffer bounds the in-flight entries between the walk
	// workers and the stream sender.
	snapshotEntryBuffer = 4096
	// snapshotBatchSize is the maximum number of entries per batch message.
	snapshotBatchSize = 1024
)

// Walk outcomes of the snapshot_walk_total metric (D10).
const (
	walkOutcomeOK       = "ok"
	walkOutcomeFailed   = "failed"
	walkOutcomeCanceled = "cancelled"
	walkOutcomeDrained  = "drained"
)

// snapshotMeta is the subset of the Meta interface the snapshot walk needs:
// a plain metadata read-only descent, no mount, no fs handle.
type snapshotMeta interface {
	Lookup(ctx Context, parent Ino, name string, inode *Ino, attr *Attr, checkPerm bool) syscall.Errno
	Readdir(ctx Context, inode Ino, wantattr uint8, entries *[]*Entry) syscall.Errno
}

// snapshotMetrics collects the prometheus families of the snapshot service
// (task 4F.5). Family names deliberately carry no juicefs_ prefix (D10):
// they are registered through a labels-only wrapper over the command's
// registry, not through wrapRegister's prefixed one.
type snapshotMetrics struct {
	walksActive  prometheus.Gauge
	walkTotal    *prometheus.CounterVec
	walkDuration prometheus.Histogram
	entriesSent  *prometheus.CounterVec
	walkRejected *prometheus.CounterVec
}

func newSnapshotMetrics(r prometheus.Registerer) *snapshotMetrics {
	m := &snapshotMetrics{
		walksActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "snapshot_walks_active",
			Help: "Number of metadata tree walks currently being served.",
		}),
		walkTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "snapshot_walk_total",
			Help: "Finished tree walks by outcome (ok, cancelled, failed, drained).",
		}, []string{"outcome"}),
		walkDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "snapshot_walk_duration_seconds",
			Help: "Server-side duration of finished tree walks.",
			// Walks of a facility-sized tree take minutes to tens of
			// minutes; the sub-minute range stays for tests and small
			// scopes.
			Buckets: []float64{0.1, 0.5, 1, 10, 60, 300, 900, 1800, 3600},
		}),
		entriesSent: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "snapshot_entries_sent_total",
			Help: "Entries streamed to the worker by kind (dir, file).",
		}, []string{"kind"}),
		walkRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "snapshot_walk_rejected_total",
			Help: "Walk requests rejected before streaming by reason (auth, busy, invalid, meta).",
		}, []string{"reason"}),
	}
	if r != nil {
		r.MustRegister(m.walksActive, m.walkTotal, m.walkDuration, m.entriesSent, m.walkRejected)
	}
	return m
}

// TreeSnapshotServer serves the agio.drive.metasnapshot.v1.TreeSnapshot
// contract (task 4F.3): per request one read-only metadata tree walk of the
// engine passed at construction, streamed to the platform's consolidation
// worker. Walks are either complete and terminated by a self-validating
// summary, or failed — partial results are never reported as success.
type TreeSnapshotServer struct {
	snapshot_pb.UnimplementedTreeSnapshotServer

	m         snapshotMeta
	metaReady bool

	maxWalks        int
	walkSlots       chan struct{}
	walkConcurrency int

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	shutdownOnce   sync.Once

	metrics *snapshotMetrics
}

// SnapshotServerOptions configures NewTreeSnapshotServer.
type SnapshotServerOptions struct {
	// WalkConcurrency is the number of Readdir workers per walk (M4).
	WalkConcurrency int
	// MaxWalks bounds the concurrently served walks.
	MaxWalks int
	// MetaReady tells whether the engine loaded its format at startup;
	// while false every walk is answered Unavailable.
	MetaReady bool
	// Registerer receives the metric families; nil keeps them unregistered
	// (useful for tests that construct several servers).
	Registerer prometheus.Registerer
}

// NewTreeSnapshotServer builds the snapshot service on top of a metadata
// engine (the command passes its meta.Meta; only the read-only subset is
// used).
func NewTreeSnapshotServer(m Meta, opts SnapshotServerOptions) *TreeSnapshotServer {
	concurrency := opts.WalkConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	maxWalks := opts.MaxWalks
	if maxWalks <= 0 {
		maxWalks = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &TreeSnapshotServer{
		m:               m,
		metaReady:       opts.MetaReady,
		maxWalks:        maxWalks,
		walkSlots:       make(chan struct{}, maxWalks),
		walkConcurrency: concurrency,
		shutdownCtx:     ctx,
		shutdownCancel:  cancel,
		metrics:         newSnapshotMetrics(opts.Registerer),
	}
}

// Shutdown begins the drain: in-flight walks are cancelled and the walk gate
// starts answering Unavailable (task 4F.2 shutdown flow).
func (s *TreeSnapshotServer) Shutdown() {
	s.shutdownOnce.Do(func() {
		s.shutdownCancel()
	})
}

// AuthStreamInterceptor returns the stream interceptor validating the
// gateway key pair in the x-access-key/x-access-secret metadata (task 4F.4)
// before the handler runs. Rejection is fail-closed and never quotes the
// reason: revocations, foreign-facility keys and keymanager outages all look
// the same to the client.
func (s *TreeSnapshotServer) AuthStreamInterceptor(resolver GatewayCredentialResolver) grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := s.authenticate(ss.Context(), resolver); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

// authenticate resolves the presented access key and compares the presented
// secret with the resolved one in constant time.
func (s *TreeSnapshotServer) authenticate(ctx context.Context, resolver GatewayCredentialResolver) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return s.rejectAuth("missing gateway credentials")
	}
	keys := md.Get(MetadataAccessKey)
	secrets := md.Get(MetadataAccessSecret)
	if len(keys) != 1 || len(secrets) != 1 || keys[0] == "" || secrets[0] == "" {
		return s.rejectAuth("malformed gateway credentials")
	}
	creds, err := resolver.ResolveGatewayCredentials(ctx, keys[0])
	if err != nil {
		// Fail-closed: every resolver failure rejects like a revocation.
		// The concrete reason is server-side only; the log line carries the
		// rejection without any credential material.
		loggerSnapshot.Warnf("gateway credential rejected: %v", err)
		return s.rejectAuth("gateway credentials rejected")
	}
	if !constantTimeDigestEqual(sha256.Sum256([]byte(secrets[0])), creds.SecretDigest) {
		return s.rejectAuth("gateway credentials rejected")
	}
	return nil
}

func (s *TreeSnapshotServer) rejectAuth(reason string) error {
	s.metrics.walkRejected.WithLabelValues("auth").Inc()
	return status.Error(codes.Unauthenticated, reason)
}

// snapshotWalkRoot is one resolved root of a walk request.
type snapshotWalkRoot struct {
	path string
	ino  Ino
}

// resolveRoots resolves the facility-level root paths by Lookup from the
// root inode; the empty path is the root inode itself. Failures before the
// stream starts are reported as InvalidArgument (a root the tree does not
// have) or Unavailable (the engine is not reachable).
func (s *TreeSnapshotServer) resolveRoots(ctx Context, roots []string) ([]snapshotWalkRoot, error) {
	resolved := make([]snapshotWalkRoot, 0, len(roots))
	for _, root := range roots {
		path := strings.Trim(root, "/")
		if path == "" {
			resolved = append(resolved, snapshotWalkRoot{path: "", ino: RootInode})
			continue
		}
		ino := RootInode
		for _, name := range strings.Split(path, "/") {
			if name == "" {
				continue
			}
			var child Ino
			var attr Attr
			if errno := s.m.Lookup(ctx, ino, name, &child, &attr, false); errno != 0 {
				if errors.Is(errno, syscall.ENOENT) {
					return nil, status.Errorf(codes.InvalidArgument, "root %q: lookup %q: no such entry", root, name)
				}
				return nil, status.Errorf(codes.Unavailable, "root %q: lookup %q: %s", root, name, errno.Error())
			}
			ino = child
		}
		resolved = append(resolved, snapshotWalkRoot{path: path, ino: ino})
	}
	return resolved, nil
}

// walkCounters counts the entries actually sent to the client; the summary
// is built from them (self-validating summary, M3).
type walkCounters struct {
	entries uint64
	dirs    uint64
	files   uint64
}

// Walk streams one metadata tree walk per request (contract D8 v2).
func (s *TreeSnapshotServer) Walk(req *snapshot_pb.WalkRequest, stream snapshot_pb.TreeSnapshot_WalkServer) error {
	ctx := stream.Context()
	walkID := uuid.NewString()
	// Response headers for log correlation on both sides (D8).
	_ = stream.SetHeader(metadata.Pairs(
		"walk-id", walkID,
		"server-version", version.Version(),
	))
	loggerSnapshot.Infof("walk %s accepted (facility %s, roots %d)", walkID, req.GetFacilityId(), len(req.GetRoots()))

	if len(req.GetRoots()) == 0 {
		s.metrics.walkRejected.WithLabelValues("invalid").Inc()
		return status.Error(codes.InvalidArgument, "roots must not be empty")
	}
	if s.shutdownCtx.Err() != nil {
		// Draining: new walks are turned away without a rejection counter
		// (a transient state lasting at most the shutdown timeout).
		return status.Error(codes.Unavailable, "snapshot server is shutting down")
	}
	select {
	case s.walkSlots <- struct{}{}:
	default:
		s.metrics.walkRejected.WithLabelValues("busy").Inc()
		return status.Errorf(codes.ResourceExhausted, "walk limit reached (%d)", s.maxWalks)
	}
	defer func() { <-s.walkSlots }()

	if !s.metaReady {
		s.metrics.walkRejected.WithLabelValues("meta").Inc()
		return status.Error(codes.Unavailable, "metadata engine is not available")
	}

	s.metrics.walksActive.Inc()
	defer s.metrics.walksActive.Dec()

	start := time.Now()
	walkCtx, cancelWalk := context.WithCancel(ctx)
	defer cancelWalk()
	// Shutdown cancels in-flight walks even though GracefulStop keeps the
	// stream contexts alive until the handlers return (drain-by-cancel).
	go func() {
		select {
		case <-s.shutdownCtx.Done():
			cancelWalk()
		case <-walkCtx.Done():
		}
	}()

	roots, err := s.resolveRoots(WrapWithCancelSkipPermCheck(walkCtx, 0, 0, []uint32{0}), req.GetRoots())
	if err != nil {
		// Pre-stream rejections: an unresolvable root is the caller's
		// mistake, an unreachable engine the deployment's.
		if status.Code(err) == codes.InvalidArgument {
			s.metrics.walkRejected.WithLabelValues("invalid").Inc()
		} else {
			s.metrics.walkRejected.WithLabelValues("meta").Inc()
		}
		return s.endWalk(walkOutcomeFailed, start, err)
	}

	walker := &snapshotWalker{m: s.m, concurrency: s.walkConcurrency}
	entries := make(chan walkEntry, snapshotEntryBuffer)
	walkErr := make(chan error, 1)
	go func() {
		defer close(entries)
		if err := walker.walk(walkCtx, roots, entries); err != nil {
			walkErr <- err
		}
	}()

	counters, cause := s.streamEntries(stream, walkCtx, entries, walkErr)
	if cause != nil {
		return s.endWalk(s.classifyEnd(ctx, cause), start, cause)
	}

	summary := &snapshot_pb.WalkSummary{
		EntryCount:     counters.entries,
		DirectoryCount: counters.dirs,
		FileCount:      counters.files,
		WalkDurationMs: uint64(time.Since(start).Milliseconds()),
	}
	if err := stream.Send(&snapshot_pb.WalkEvent{Event: &snapshot_pb.WalkEvent_Summary{Summary: summary}}); err != nil {
		return s.endWalk(s.classifyEnd(ctx, err), start, err)
	}
	return s.endWalk(walkOutcomeOK, start, nil)
}

// streamEntries is the only goroutine touching the stream: it batches
// entries and counts the actually sent ones. It stops on the first send
// failure or when the walk ends; the returned cause (nil on a clean finish)
// is classified by the caller.
func (s *TreeSnapshotServer) streamEntries(stream snapshot_pb.TreeSnapshot_WalkServer, walkCtx context.Context, entries <-chan walkEntry, walkErr <-chan error) (walkCounters, error) {
	var counters walkCounters
	var batch []*snapshot_pb.Entry
	sendBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		ev := &snapshot_pb.WalkEvent{Event: &snapshot_pb.WalkEvent_Batch{Batch: &snapshot_pb.EntryBatch{Entries: batch}}}
		if err := stream.Send(ev); err != nil {
			return err
		}
		for _, e := range batch {
			counters.entries++
			if e.IsDir {
				counters.dirs++
				s.metrics.entriesSent.WithLabelValues("dir").Inc()
			} else {
				counters.files++
				s.metrics.entriesSent.WithLabelValues("file").Inc()
			}
		}
		batch = batch[:0]
		return nil
	}

	batch = make([]*snapshot_pb.Entry, 0, snapshotBatchSize)
	for e := range entries {
		// Nothing buffered after the walk was cancelled is ever sent.
		if walkCtx.Err() != nil {
			return counters, errWalkCanceled
		}
		batch = append(batch, &snapshot_pb.Entry{
			Path:           e.path,
			IsDir:          e.isDir,
			Size:           e.size,
			MtimeUnixMicro: e.mtimeMicro,
		})
		if len(batch) == snapshotBatchSize {
			if err := sendBatch(); err != nil {
				return counters, err
			}
		}
	}
	// The pipeline is done; if the walk context was cancelled meanwhile,
	// nothing buffered counts as success — the outcome (client cancellation
	// or shutdown drain) is classified by the caller.
	if walkCtx.Err() != nil {
		return counters, errWalkCanceled
	}
	// A meta failure fails the walk without a summary, otherwise the
	// remainder is flushed.
	select {
	case err := <-walkErr:
		return counters, err
	default:
	}
	if err := sendBatch(); err != nil {
		return counters, err
	}
	return counters, nil
}

// errWalkCanceled marks the walk pipeline ending because of cancellation;
// the actual status is decided by classifyEnd.
var errWalkCanceled = errors.New("walk cancelled")

// classifyEnd maps a failed walk end to the outcome: a shutdown is a drain
// (it cancels walks through the same walk context, so it wins over the
// cancellation check), a departing client is a cancellation, anything else
// is a failed walk.
func (s *TreeSnapshotServer) classifyEnd(ctx context.Context, cause error) string {
	select {
	case <-s.shutdownCtx.Done():
		return walkOutcomeDrained
	default:
	}
	if errors.Is(cause, errWalkCanceled) || ctx.Err() != nil {
		return walkOutcomeCanceled
	}
	return walkOutcomeFailed
}

// endWalk records the outcome and duration and returns the status error to
// end the stream with.
func (s *TreeSnapshotServer) endWalk(outcome string, start time.Time, cause error) error {
	s.metrics.walkTotal.WithLabelValues(outcome).Inc()
	if !start.IsZero() {
		s.metrics.walkDuration.Observe(time.Since(start).Seconds())
	}
	switch outcome {
	case walkOutcomeOK:
		return nil
	case walkOutcomeCanceled:
		return status.Error(codes.Canceled, "walk cancelled by client")
	case walkOutcomeDrained:
		return status.Error(codes.Unavailable, "snapshot server is shutting down")
	default:
		if cause == nil {
			cause = errors.New("walk failed")
		}
		// A pre-classified failure (root resolution) keeps its status code;
		// unclassified meta failures report Internal.
		if _, ok := status.FromError(cause); ok && status.Code(cause) != codes.Unknown {
			return cause
		}
		return status.Errorf(codes.Internal, "walk failed: %v", cause)
	}
}

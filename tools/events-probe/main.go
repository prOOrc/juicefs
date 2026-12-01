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

// Package main implements events-probe, a standalone test gRPC client for the
// meta-proxy events bridge (WatchEvents). It connects to the proxy the same
// way the engine grpcMeta does (TLS + authorization/x-session-id metadata),
// optionally performs the NewSession/Chroot handshake (-new-session, -chroot),
// subscribes to WatchEvents and prints every frame as a single JSON line on
// stdout. Diagnostics go to stderr, so the frame stream can be piped or
// captured directly.
//
// This tool is for development and verification only (OpenSpec change
// add-meta-events-bridge, task 5.1); it is not shipped to users.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// defaultProtocolVersion mirrors meta.WatchEventsProtocolVersion (design of
// add-meta-events-bridge): the only version the current server accepts. The
// constant lives in pkg/meta, which the probe does not import on purpose —
// it stays a thin, pb-only client.
const defaultProtocolVersion = 1

type options struct {
	addr            string
	protocolVersion uint
	cursorFile      string
	maxFrames       int
	timeout         time.Duration
	tlsEnabled      bool
	tlsCAFile       string
	token           string
	newSession      bool
	chroot          string
}

func main() {
	fs := flag.NewFlagSet("events-probe", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	opts := &options{}
	fs.StringVar(&opts.addr, "addr", "", "meta-proxy address host:port (required)")
	fs.UintVar(&opts.protocolVersion, "protocol-version", defaultProtocolVersion,
		"protocol_version sent in WatchEventsRequest (server accepts 1)")
	fs.StringVar(&opts.cursorFile, "cursor-file", "",
		"file to restore the resume cursor from and save each new cursor to (raw bytes)")
	fs.IntVar(&opts.maxFrames, "max-frames", 0, "stop after N received frames (0 = unlimited)")
	fs.DurationVar(&opts.timeout, "timeout", 0, "stop after this duration (0 = until interrupted)")
	fs.BoolVar(&opts.tlsEnabled, "tls", false, "dial the proxy with TLS (engine's tls=1)")
	fs.StringVar(&opts.tlsCAFile, "tls-ca", "", "PEM file with the trusted root CA (engine's tls-ca; requires -tls)")
	fs.StringVar(&opts.token, "token", "", "OIDC token for the authorization header (empty: no header, for a local proxy without authz)")
	fs.BoolVar(&opts.newSession, "new-session", false,
		"call NewSession first and send x-session-id on WatchEvents (engine's session handshake)")
	fs.StringVar(&opts.chroot, "chroot", "",
		"chroot the session to this subdirectory before WatchEvents — a proxy session gets its root only via Chroot; empty: no Chroot call")
	fs.Usage = func() { printUsage(fs) }

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		os.Exit(2)
	}
	if opts.addr == "" {
		fmt.Fprintln(os.Stderr, "Error: -addr is required")
		printUsage(fs)
		os.Exit(1)
	}
	if opts.tlsCAFile != "" && !opts.tlsEnabled {
		fmt.Fprintln(os.Stderr, "Error: -tls-ca requires -tls")
		os.Exit(1)
	}

	if err := run(opts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(opts *options) error {
	creds, err := transportCredentials(opts)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(opts.addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return fmt.Errorf("grpc dial %s: %w", opts.addr, err)
	}
	defer conn.Close()
	client := pb.NewMetaServiceClient(conn)

	baseCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		baseCtx, cancel = context.WithTimeout(baseCtx, opts.timeout)
		defer cancel()
	}

	// Outgoing metadata mirrors grpcMeta.withAuth (grpc_client.go:525-570):
	// authorization as a bearer token on EVERY RPC (NewSession and Chroot
	// included — a proxy behind OIDC rejects an unauthenticated handshake;
	// caught live against the stage proxy 01.12), x-session-id once a session
	// is known. The header is omitted entirely when no token is given, so a
	// local proxy without authz works out of the box.
	md := make(metadata.MD, 2)
	if opts.token != "" {
		md["authorization"] = []string{bearerToken(opts.token)}
	}
	authCtx := baseCtx
	if len(md) > 0 {
		authCtx = metadata.NewOutgoingContext(authCtx, md)
	}

	sid, err := maybeNewSession(authCtx, client, opts)
	if err != nil {
		return err
	}
	if err := maybeChroot(authCtx, client, opts, sid); err != nil {
		return err
	}

	cursor, err := loadCursor(opts.cursorFile)
	if err != nil {
		return err
	}
	if len(cursor) > 0 {
		logf("resuming with cursor from %s", opts.cursorFile)
	}

	// The WatchEvents layer gets a copy: md is already attached to authCtx and
	// metadata.MD must not be mutated after NewOutgoingContext (grpc-go
	// contract); mutating the copy keeps future RPCs on authCtx safe.
	watchMd := md
	if sid != 0 {
		watchMd = md.Copy()
		watchMd["x-session-id"] = []string{fmt.Sprintf("%d", sid)}
	}
	ctx := authCtx
	if len(watchMd) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, watchMd)
	}

	stream, err := client.WatchEvents(ctx, &pb.WatchEventsRequest{
		ProtocolVersion: uint32(opts.protocolVersion),
		Cursor:          cursor,
	})
	if err != nil {
		return fmt.Errorf("watch events: %w", err)
	}

	logf("subscribed addr=%s protocol_version=%d max_frames=%d timeout=%s",
		opts.addr, opts.protocolVersion, opts.maxFrames, opts.timeout)

	frames := 0
	for {
		resp, err := stream.Recv()
		if err != nil {
			if ctxErr := context.Cause(baseCtx); ctxErr != nil {
				// We stopped ourselves (signal, timeout): a clean exit, the
				// cancellation error is not a stream failure.
				logf("stopped (%v) after %d frame(s)", ctxErr, frames)
				return nil
			}
			return fmt.Errorf("stream closed: %s", describeStatus(err))
		}

		line, err := protojson.Marshal(resp)
		if err != nil {
			return fmt.Errorf("marshal frame %d: %w", frames+1, err)
		}
		fmt.Println(string(line))

		if cur := frameCursor(resp); len(cur) > 0 {
			if err := saveCursor(opts.cursorFile, cur); err != nil {
				return err
			}
		}

		frames++
		if opts.maxFrames > 0 && frames >= opts.maxFrames {
			logf("reached max-frames=%d, stopping", opts.maxFrames)
			return nil
		}
	}
}

// transportCredentials replicates the engine's TLS handling: buildClientTLSConfig
// (grpc_client.go:177-197) — plaintext unless enabled, CA pool loaded from the
// given file (fail-fast, the error names it), system pool otherwise, TLS 1.2 minimum.
func transportCredentials(opts *options) (credentials.TransportCredentials, error) {
	if !opts.tlsEnabled {
		return insecure.NewCredentials(), nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.tlsCAFile != "" {
		pem, err := os.ReadFile(opts.tlsCAFile)
		if err != nil {
			return nil, fmt.Errorf("read tls-ca %q: %w", opts.tlsCAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("tls-ca %q contains no valid certificates", opts.tlsCAFile)
		}
		cfg.RootCAs = pool
	}
	return credentials.NewTLS(cfg), nil
}

// maybeNewSession mirrors the engine's NewSession handshake
// (grpc_client_lifecycle.go:69-71): the proxy binds the session to the
// connection in TagConn, so the returned sid only feeds the x-session-id
// metadata on later RPCs.
func maybeNewSession(ctx context.Context, client pb.MetaServiceClient, opts *options) (uint64, error) {
	if !opts.newSession {
		return 0, nil
	}
	resp, err := client.NewSession(ctx, &pb.NewSessionRequest{Record: false})
	if err != nil {
		return 0, fmt.Errorf("new session: %w", err)
	}
	if resp.GetErrno() != 0 {
		return 0, fmt.Errorf("new session: server errno %d", resp.GetErrno())
	}
	logf("new session sid=%d", resp.GetSid())
	return resp.GetSid(), nil
}

// maybeChroot mirrors the engine's per-session Chroot (grpc_client.go: the
// engine calls Chroot right after the handshake and sends x-session-id): on
// the proxy the session root is set exactly by Chroot (finishChroot,
// grpc_server_admin.go), so verification of per-session roots must chroot
// before WatchEvents. An empty -chroot skips the call. A connection gets a
// session even without -new-session (the proxy binds it in TagConn), so the
// sid only feeds the x-session-id metadata, same as in maybeNewSession.
func maybeChroot(ctx context.Context, client pb.MetaServiceClient, opts *options, sid uint64) error {
	if opts.chroot == "" {
		return nil
	}
	if sid != 0 {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-session-id", fmt.Sprintf("%d", sid))
	}
	resp, err := client.Chroot(ctx, &pb.ChrootRequest{Subdir: opts.chroot})
	if err != nil {
		return fmt.Errorf("chroot %q: %s", opts.chroot, describeStatus(err))
	}
	if resp.GetErrno() != 0 {
		return fmt.Errorf("chroot %q: server errno %d", opts.chroot, resp.GetErrno())
	}
	logf("chrooted to %q", opts.chroot)
	return nil
}

// bearerToken formats the -token value the way the server's
// ExtractBearerToken expects ("Bearer <token>"); a value that already carries
// the prefix is passed through unchanged.
func bearerToken(token string) string {
	const prefix = "Bearer "
	if strings.HasPrefix(token, prefix) {
		return token
	}
	return prefix + token
}

// frameCursor extracts the resume cursor carried by the frame, if any. Per the
// wire contract it comes from WatchStarted, WatchEventBatch and WatchHeartbeat.
func frameCursor(resp *pb.WatchEventsResponse) []byte {
	switch frame := resp.GetFrame().(type) {
	case *pb.WatchEventsResponse_Started:
		return frame.Started.GetCursor()
	case *pb.WatchEventsResponse_Events:
		return frame.Events.GetCursor()
	case *pb.WatchEventsResponse_Heartbeat:
		return frame.Heartbeat.GetCursor()
	default:
		return nil
	}
}

// loadCursor restores the opaque cursor bytes previously saved by saveCursor.
// A missing file is not an error: without a cursor the server starts at the tail.
func loadCursor(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	cursor, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		logf("no cursor file %s yet: starting at the tail", path)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cursor file %q: %w", path, err)
	}
	return cursor, nil
}

// saveCursor persists the cursor via a write-and-rename so an interrupted probe
// never leaves a truncated cursor behind.
func saveCursor(path string, cursor []byte) error {
	if path == "" || len(cursor) == 0 {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, cursor, 0o600); err != nil {
		return fmt.Errorf("write cursor file %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename cursor file %q: %w", tmp, err)
	}
	return nil
}

// describeStatus renders a stream error as "<code>: <message>" per the tool
// contract (report the grpc status when the server closes the stream).
func describeStatus(err error) string {
	if st, ok := status.FromError(err); ok {
		return fmt.Sprintf("%s: %s", st.Code(), st.Message())
	}
	return err.Error()
}

func logf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "events-probe: "+format+"\n", args...)
}

func printUsage(fs *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, `Usage: events-probe [options] -addr HOST:PORT

Test gRPC client for the meta-proxy events bridge: connects like the engine's
grpcMeta (TLS + authorization/x-session-id metadata), calls WatchEvents and
prints every frame as one JSON line on stdout. Diagnostics go to stderr.

Frames (proto JSON): started (cursor, heartbeat interval), events (batch with
cursor), cursor_rejected (reason), heartbeat (cursor). When the server closes
the stream, the grpc status code and message are reported on stderr.

Options:
%s

Examples:
  events-probe -addr 127.0.0.1:19561 -max-frames 5
  events-probe -addr 127.0.0.1:19561 -new-session -chroot /u/1 -max-frames 1
  events-probe -addr proxy.example.com:443 -tls -tls-ca ca.pem -token "$OIDC" \
      -new-session -chroot /u/2 -cursor-file /tmp/probe.cursor -timeout 2m
`, flagDefaults(fs))
}

// flagDefaults renders the registered flags as an aligned defaults list, so the
// usage text never drifts from the actual flag definitions.
func flagDefaults(fs *flag.FlagSet) string {
	var b strings.Builder
	fs.VisitAll(func(f *flag.Flag) {
		name := f.Name
		if f.DefValue == "false" || f.DefValue == "0" || f.DefValue == "0s" || f.DefValue == "" {
			fmt.Fprintf(&b, "  -%s\n      %s\n", name, f.Usage)
			return
		}
		fmt.Fprintf(&b, "  -%s (default %q)\n      %s\n", name, f.DefValue, f.Usage)
	})
	return b.String()
}

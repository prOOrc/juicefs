/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	gRPC "google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/urfave/cli/v2"
)

var loggerProxy = utils.GetLogger("juicefs-proxy")

// serverTLSConfig builds the listener TLS config for the --tls-cert/--tls-key
// pair (implement-grpc-tls, NFR-SEC-8). A nil config (both flags empty) means
// plaintext listening — the default, unchanged behavior. Exactly one flag is
// refused at startup with an error naming the missing one.
func serverTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" {
		return nil, fmt.Errorf("--tls-cert is missing: TLS requires both --tls-cert and --tls-key")
	}
	if keyFile == "" {
		return nil, fmt.Errorf("--tls-key is missing: TLS requires both --tls-cert and --tls-key")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load TLS certificate pair (%s, %s): %w", certFile, keyFile, err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// outboxConfFromContext maps the meta-proxy outbox flags onto the meta engine
// config, mirroring the mount/gateway wiring (cmd/mount.go): the stream name
// applies only when explicitly set, everything else stays at the engine
// defaults (add-meta-proxy-outbox).
func outboxConfFromContext(c *cli.Context) *meta.Config {
	conf := meta.DefaultConf()
	conf.Outbox.Enabled = c.Bool("outbox-enabled")
	if c.IsSet("outbox-stream") {
		conf.Outbox.StreamName = c.String("outbox-stream")
	}
	return conf
}

// validateEventsMaxSubscriptions is the pure check behind the meta-proxy
// --events-max-subscriptions guard (add-meta-events-bridge, task 1.2): the
// limit counts concurrent WatchEvents subscriptions, so values below 1 make
// the bridge unusable and are rejected before any connection is served.
func validateEventsMaxSubscriptions(maxSubscriptions int) error {
	if maxSubscriptions < 1 {
		return fmt.Errorf("Invalid --events-max-subscriptions %d: must be >= 1", maxSubscriptions)
	}
	return nil
}

// chunkMaintenanceWarning is the single startup line announcing that the
// proxy server mode performs no chunk maintenance: this process registers no
// handlers for the object-store messages 1001 (CompactChunk) and 1000
// (DeleteSlice), so chunk reads are served from the stored slice list, chunk
// compaction is skipped and slice deletion is deferred
// (fix-meta-proxy-fragmented-chunk-read, T014; the senders skip the dispatch
// in pkg/meta/base.go).
func chunkMaintenanceWarning() string {
	return "Chunk compaction is not performed in meta proxy server mode: messages 1001 (CompactChunk) and 1000 (DeleteSlice) are not used here, slice deletion is deferred; fragmented chunk reads stay fragmented"
}

func cmdMetaProxy() *cli.Command {
	return &cli.Command{
		Name:  "meta-proxy",
		Usage: "Start a gRPC proxy for JuiceFS metadata backend",
		// Outbox flags come from the shared mount/gateway registrar
		// (outboxFlags, add-meta-proxy-outbox) — a single source for the
		// names/defaults so the operator surface cannot drift apart. The
		// WatchEvents bridge flags (eventsFlags, add-meta-events-bridge) are
		// registered only on this command: the bridge is meta-proxy-only.
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:  "meta-backend",
				Usage: "Metadata backend URL (e.g., redis://localhost:6379/0, postgresql://...)",
				Value: "redis://localhost:6379/0",
			},
			&cli.StringFlag{
				Name:  "addr",
				Usage: "gRPC server address to listen on",
				Value: ":9561",
			},
			&cli.IntFlag{
				Name:  "grpc-max-send-msg-size",
				Usage: "Maximum gRPC send message size in MB",
				Value: 256,
			},
			&cli.IntFlag{
				Name:  "grpc-max-recv-msg-size",
				Usage: "Maximum gRPC receive message size in MB",
				Value: 256,
			},
			&cli.DurationFlag{
				Name:  "grpc-keepalive-time",
				Usage: "gRPC keepalive time",
				Value: time.Hour,
			},
			&cli.DurationFlag{
				Name:  "grpc-keepalive-timeout",
				Usage: "gRPC keepalive timeout",
				Value: time.Second * 20,
			},
			// OIDC flags
			&cli.StringFlag{
				Name:   "oidc-issuer",
				Usage:  "OIDC issuer URL (enables OIDC authentication when set, e.g., https://platform.agio.services/.ory/hydra/public)",
				Hidden: false,
			},
			&cli.StringFlag{
				Name:   "oidc-client-id",
				Usage:  "Expected client_id (aud claim) in OIDC token. If set, only tokens issued to this client are accepted. If omitted, any valid token is accepted.",
				Hidden: false,
			},
			&cli.StringFlag{
				Name:   "oidc-audience",
				Usage:  "Expected audience claim in OIDC token (optional)",
				Hidden: false,
			},
			// Authorization flags
			&cli.StringFlag{
				Name:   "authz-service",
				Usage:  "Authorization gRPC service address (e.g., localhost:9090). Enables file-level authorization when set.",
				Hidden: false,
			},
			&cli.StringFlag{
				Name:   "authz-volume-name",
				Usage:  "JuiceFS volume name for facility mapping in authz service (optional)",
				Hidden: false,
			},
			&cli.StringFlag{
				Name:   "authz-tls-cert",
				Usage:  "TLS client certificate for authz service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "authz-tls-key",
				Usage:  "TLS client private key for authz service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "authz-tls-ca",
				Usage:  "TLS CA certificate for authz service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "authz-server-name",
				Usage:  "Server name for TLS certificate validation (default: service hostname)",
				Hidden: true,
			},
			&cli.IntFlag{
				Name:   "authz-path-cache-size",
				Usage:  "Maximum number of inode→path mappings in cache (0 = unlimited, default 100000)",
				Value:  100000,
				Hidden: false,
			},
			&cli.DurationFlag{
				Name:   "authz-cache-ttl",
				Usage:  "TTL for cached authorization decisions (default 30s). Reduces repeated calls to the authz service.",
				Value:  30 * time.Second,
				Hidden: false,
			},
			// TLS listener flags (implement-grpc-tls)
			&cli.StringFlag{
				Name:  "tls-cert",
				Usage: "TLS server certificate PEM file (enables TLS when set together with --tls-key)",
			},
			&cli.StringFlag{
				Name:  "tls-key",
				Usage: "TLS server private key PEM file (enables TLS when set together with --tls-cert)",
			},
			// KeyManager flags (per-file FEK encryption)
			&cli.StringFlag{
				Name:   "keymanager-service",
				Usage:  "KeyManager gRPC service address (e.g., localhost:9091). Enables per-file FEK encryption when set.",
				Hidden: false,
			},
			&cli.StringFlag{
				Name:   "keymanager-tls-cert",
				Usage:  "TLS client certificate for KeyManager service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "keymanager-tls-key",
				Usage:  "TLS client private key for KeyManager service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "keymanager-tls-ca",
				Usage:  "TLS CA certificate for KeyManager service connection (production use)",
				Hidden: true,
			},
			&cli.StringFlag{
				Name:   "keymanager-server-name",
				Usage:  "Server name for TLS certificate validation (default: service hostname)",
				Hidden: true,
			},
			// Service identity flags (add-meta-proxy-service-identity).
			// Secret values are never logged — only names/paths.
			&cli.StringFlag{
				Name:  "service-credential-hash",
				Usage: "SHA-256 hex digest of the service credential headless clients present via the x-service-credential header (enables service identity mode; the value is never logged)",
			},
			&cli.StringFlag{
				Name:  "node-credential",
				Usage: "Node credential source for service-originated keymanager calls: env:VAR_NAME or a path to a file holding the raw token; without it service connections are rejected (fail-closed). The value is never logged",
			},
			// Per-session chroot (fix-meta-proxy-per-session-chroot): one proxy
			// session per gRPC connection; engines are pooled per chroot subdir.
			&cli.IntFlag{
				Name:  "max-sessions",
				Usage: "Maximum concurrent proxy sessions (gRPC connections); 0 = unlimited",
				Value: 256,
			},
			// Redis pool metrics (add-redis-pool-metrics): scrape-time export
			// of go-redis PoolStats of every live engine; an empty value
			// disables the endpoint.
			&cli.StringFlag{
				Name:     "metrics",
				Usage:    "address to export metrics, empty disables the metrics endpoint",
				Value:    "127.0.0.1:9567",
				Category: "METRICS",
			},
		}, append(outboxFlags(), eventsFlags()...)...),
		Action: func(c *cli.Context) error {
			setup(c, 0)

			metaBackendUrl := c.String("meta-backend")
			addr := c.String("addr")
			maxSendMsgSize := c.Int("grpc-max-send-msg-size") * 1024 * 1024
			maxRecvMsgSize := c.Int("grpc-max-recv-msg-size") * 1024 * 1024
			keepaliveTime := c.Duration("grpc-keepalive-time")
			keepaliveTimeout := c.Duration("grpc-keepalive-timeout")

			// Events bridge configuration check (add-meta-events-bridge,
			// task 1.2): reject a nonsensical subscription limit before any
			// connection is served.
			if err := validateEventsMaxSubscriptions(c.Int("events-max-subscriptions")); err != nil {
				loggerProxy.Fatalf("%v", err)
			}

			loggerProxy.Info("Starting JuiceFS metadata proxy server")
			loggerProxy.Infof("Metadata backend URL: %s", utils.RemovePassword(metaBackendUrl))
			loggerProxy.Infof("gRPC address: %s", addr)
			// Exactly one line at startup (fix-meta-proxy-fragmented-chunk-read,
			// T014): server mode performs no chunk maintenance.
			loggerProxy.Warnf("%s", chunkMaintenanceWarning())

			m := meta.NewClient(metaBackendUrl, outboxConfFromContext(c))

			// Load the volume format so GetFormat (encryption checks) works from
			// the first request. A not-yet-formatted volume is not fatal: the
			// format is picked up by the first Init/Load RPC.
			var volFormat *meta.Format
			if format, err := m.Load(true); err != nil {
				loggerProxy.Warnf("Failed to load volume format (is the volume formatted?): %v", err)
			} else {
				volFormat = format
				loggerProxy.Infof("Volume %q loaded (per-file encryption enabled: %v)", format.Name, format.EncryptionEnabled)
			}

			cacheMaxSize := c.Int("authz-path-cache-size")
			// Engine factory for the per-session pool (fix-meta-proxy-per-session-chroot):
			// same construction as the base engine, plus a loaded format —
			// Chroot requires the format, no session yet (the pool opens exactly
			// one engine session per engine, at creation time). Pool engines use
			// the same outbox config as the base engine (add-meta-proxy-outbox):
			// pooled engines serve every RPC, so outbox events must flow from
			// them, not only from the base engine.
			newEngine := func() (meta.Meta, error) {
				eng := meta.NewClient(metaBackendUrl, outboxConfFromContext(c))
				if _, err := eng.Load(true); err != nil {
					_ = eng.Shutdown()
					return nil, err
				}
				return eng, nil
			}
			maxSessions := c.Int("max-sessions")
			server := meta.NewMetaProxyServer(m, cacheMaxSize, newEngine)
			server.SetMaxSessions(maxSessions)
			loggerProxy.Infof("Proxy session limit: %d (0 = unlimited)", maxSessions)

			// Redis pool metrics endpoint (add-redis-pool-metrics). The
			// registry holds only the pool collector — general meta metrics of
			// the engines stay out (non-goal), and the engines are NOT
			// registered via InitMetrics here: their descriptors would collide
			// with the multi-collector's.
			var eventsRegisterer prometheus.Registerer
			if metricsAddr := c.String("metrics"); metricsAddr != "" {
				registerer, registry := wrapRegister(c, "meta-proxy", c.String("authz-volume-name"))
				if err := registerer.Register(meta.NewRedisPoolCollector(server.RedisPoolSamples)); err != nil {
					loggerProxy.Warnf("Register Redis connection pool metrics: %s", err)
				}
				// Events bridge metrics (fix-events-bridge-reader-live-tail,
				// D1): the bridge families keep their juicefs_events_ prefix
				// (D-21), so they go through a labels-only wrapper over the
				// same registry as the pool collector (add-redis-pool-metrics)
				// — a prefixed wrapper would double the prefix
				// (juicefs_juicefs_events_*), and the default registry would
				// keep the families invisible to this endpoint.
				eventsRegisterer = prometheus.WrapRegistererWith(metricsCommonLabels(c, "meta-proxy", c.String("authz-volume-name")), registry)
				exposeMetrics(c, registerer, registry)
				loggerProxy.Infof("Metrics endpoint: %s", metricsAddr)
			}

			// WatchEvents bridge (add-meta-events-bridge, task 4.3). Off by
			// default: without --events-enabled the server keeps WatchEvents on
			// the embedded stub and the bridge owns no goroutines or
			// connections (execution flow E). The stream and its retention come
			// from the producer's outbox configuration — one source for the
			// producer and the consumer; the volume name filters the shared
			// stream to this proxy's volume (D-23, empty when the format is not
			// loaded yet). The Redis pool is dedicated to the bridge (D-02): a
			// blocked XREAD must not share connections with TxPipelined.
			var eventsBridge *meta.EventsBridge
			var eventsRdb io.Closer // redis.UniversalClient; closed after the bridge stops
			if c.Bool("events-enabled") {
				outboxConf := outboxConfFromContext(c)
				bridgeRdb, err := meta.NewEventsRedisClient(metaBackendUrl)
				if err != nil {
					loggerProxy.Fatalf("Failed to create the events bridge Redis client: %v", err)
				}
				eventsRdb = bridgeRdb
				var volume string
				if volFormat != nil {
					volume = volFormat.Name
				}
				eventsBridge, err = meta.NewEventsBridge(bridgeRdb, meta.EventsBridgeOptions{
					Stream:           outboxConf.Outbox.StreamName,
					TrimMaxLen:       outboxConf.Outbox.TrimMaxLen,
					Volume:           volume,
					MaxSubscriptions: c.Int("events-max-subscriptions"),
					Registerer:       eventsRegisterer,
				})
				if err != nil {
					loggerProxy.Fatalf("Failed to create the events bridge: %v", err)
				}
				server.SetEventsBridge(eventsBridge)
				loggerProxy.Info("Events bridge enabled (WatchEvents served from the outbox stream)")
			}

			opts := []gRPC.ServerOption{
				gRPC.MaxRecvMsgSize(maxRecvMsgSize),
				gRPC.MaxSendMsgSize(maxSendMsgSize),
				gRPC.KeepaliveParams(keepalive.ServerParameters{
					Time:    keepaliveTime,
					Timeout: keepaliveTimeout,
				}),
				gRPC.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
					MinTime:             time.Second * 5,
					PermitWithoutStream: false,
				}),
				// Session lifecycle is driven by connection events: one proxy
				// session per gRPC connection (TagConn opens, ConnEnd closes).
				gRPC.StatsHandler(server.SessionStatsHandler()),
			}

			// TLS listener (optional; without --tls-cert/--tls-key the server
			// stays plaintext — behavior unchanged)
			tlsCfg, err := serverTLSConfig(c.String("tls-cert"), c.String("tls-key"))
			if err != nil {
				loggerProxy.Fatalf("Invalid TLS configuration: %v", err)
			}
			if tlsCfg != nil {
				opts = append(opts, gRPC.Creds(credentials.NewTLS(tlsCfg)))
				loggerProxy.Infof("TLS enabled for the gRPC listener (minimum version 1.2)")
			}

			// Build interceptor chain: Session (connection binding) → Service
			// identity (authentication) → OIDC (authentication) → Authz
			// (authorization). The session interceptor is prepended just before
			// the chain is applied below (fix-meta-proxy-per-session-chroot);
			// the service interceptor fully decides any request carrying
			// x-service-credential (there is no fallback to the OIDC path in
			// either direction, add-meta-proxy-service-identity).
			var unaryInterceptors []gRPC.UnaryServerInterceptor
			var streamInterceptors []gRPC.StreamServerInterceptor

			serviceCfg, err := meta.NewServiceIdentityConfig(
				c.String("service-credential-hash"),
				c.String("node-credential"),
			)
			if err != nil {
				loggerProxy.Fatalf("Invalid service identity configuration: %v", err)
			}
			if serviceCfg != nil {
				if serviceCfg.NodeCredential() == "" {
					loggerProxy.Warn("Service identity mode enabled without a node credential — service connections will be rejected (fail-closed)")
				} else {
					loggerProxy.Info("Service identity mode enabled (node credential routing active)")
				}
				serviceIdentity := meta.NewServiceIdentityInterceptor(serviceCfg)
				unaryInterceptors = append(unaryInterceptors, serviceIdentity.UnaryInterceptor())
				streamInterceptors = append(streamInterceptors, serviceIdentity.StreamInterceptor())
			}

			// OIDC authentication (strict — requires valid token when enabled)
			oidcIssuer := c.String("oidc-issuer")
			oidcClientID := c.String("oidc-client-id")
			if oidcIssuer != "" {
				if oidcClientID != "" {
					loggerProxy.Infof("OIDC authentication enabled (issuer: %s, client_id: %s, strict mode)", oidcIssuer, oidcClientID)
				} else {
					loggerProxy.Infof("OIDC authentication enabled (issuer: %s, any client accepted, strict mode)", oidcIssuer)
				}
				validator, err := oidc.NewValidator(context.Background(), oidcIssuer, oidcClientID)
				if err != nil {
					loggerProxy.Fatalf("Failed to create OIDC validator: %v", err)
				}
				unaryInterceptors = append(unaryInterceptors, oidc.StrictUnaryInterceptorWithValidator(validator))
				streamInterceptors = append(streamInterceptors, oidc.StrictStreamInterceptorWithValidator(validator))
			}

			// Authorization interceptor (optional, after OIDC)
			authzAddr := c.String("authz-service")
			if authzAddr != "" {
				volumeName := c.String("authz-volume-name")
				tlsCert := c.String("authz-tls-cert")
				tlsKey := c.String("authz-tls-key")
				tlsCA := c.String("authz-tls-ca")
				serverName := c.String("authz-server-name")

				loggerProxy.Infof("File authorization enabled (authz service: %s, volume: %s)", authzAddr, volumeName)

				authzClient, err := meta.NewPlatformAuthzClient(authzAddr, volumeName, tlsCert, tlsKey, tlsCA, serverName)
				if err != nil {
					loggerProxy.Fatalf("Failed to connect to authz service: %v", err)
				}

				cacheTTL := c.Duration("authz-cache-ttl")
				if cacheTTL > 0 {
					authzClient = meta.NewCachingAuthzClient(authzClient, cacheTTL, 0)
					loggerProxy.Infof("Authz decision cache enabled (TTL: %s)", cacheTTL)
				} else {
					loggerProxy.Infof("Authz decision cache disabled")
				}

				interceptor := meta.NewAuthzInterceptor(authzClient, server.InodePathCache(), server)
				server.SetAuthzInterceptor(interceptor)
				server.SetAuthzMode(true)
				loggerProxy.Info("authz mode: engine-level POSIX access checks disabled (authz interceptor is the only access gate)")
				unaryInterceptors = append(unaryInterceptors, interceptor.UnaryInterceptor())

				loggerProxy.Warnf("Streaming DumpMeta/LoadMeta disabled (not covered by authz)")
			}

			// KeyManager (per-file FEK encryption, optional)
			server.SetVolumeName(c.String("authz-volume-name"))
			keymanagerAddr := c.String("keymanager-service")
			if keymanagerAddr != "" {
				tlsCert := c.String("keymanager-tls-cert")
				tlsKey := c.String("keymanager-tls-key")
				tlsCA := c.String("keymanager-tls-ca")
				serverName := c.String("keymanager-server-name")

				loggerProxy.Infof("Per-file FEK encryption enabled (keymanager service: %s)", keymanagerAddr)

				keyManager, err := meta.NewKeyManagerClient(keymanagerAddr, tlsCert, tlsKey, tlsCA, serverName)
				if err != nil {
					loggerProxy.Fatalf("Failed to connect to keymanager service: %v", err)
				}
				// Service-originated FEK calls carry the node credential
				// (x-node-credential); oidc-user calls stay byte-identical.
				server.SetKeyManager(meta.WithNodeCredentialRouting(keyManager, serviceCfg.NodeCredential()))
			} else if volFormat != nil && volFormat.EncryptionEnabled {
				loggerProxy.Warnf("Volume has encryption enabled but --keymanager-service is not set — encrypted files cannot be created or opened")
			} else {
				loggerProxy.Infof("KeyManager not configured — per-file encryption disabled for all volumes")
			}

			// Apply interceptor chain. The session interceptor is the first link
			// of both chains (I1): a connection without a live proxy session
			// fails closed before any authentication/authorization runs.
			unaryInterceptors = append([]gRPC.UnaryServerInterceptor{server.SessionUnaryInterceptor()}, unaryInterceptors...)
			streamInterceptors = append([]gRPC.StreamServerInterceptor{server.SessionStreamInterceptor()}, streamInterceptors...)
			opts = append(opts, gRPC.ChainUnaryInterceptor(unaryInterceptors...))
			opts = append(opts, gRPC.ChainStreamInterceptor(streamInterceptors...))

			grpcServer := gRPC.NewServer(opts...)
			pb.RegisterMetaServiceServer(grpcServer, server)
			// STS pass-through (task 7.12, ADR-003): same server, same OIDC/authz
			// interceptor chain; needs --keymanager-service to forward to the platform.
			pb.RegisterStsProxyServiceServer(grpcServer, server)

			lis, err := net.Listen("tcp", addr)
			if err != nil {
				loggerProxy.Fatalf("Failed to listen on %s: %v", addr, err)
			}
			loggerProxy.Infof("gRPC server listening on %s", lis.Addr())

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

			go func() {
				<-sigCh
				loggerProxy.Info("Received shutdown signal, gracefully stopping server")
				cancel()
			}()

			go func() {
				<-ctx.Done()
				loggerProxy.Info("Stopping gRPC server...")
				// Use GracefulStop with timeout
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer stopCancel()
				done := make(chan struct{})
				go func() {
					grpcServer.GracefulStop()
					close(done)
				}()
				select {
				case <-done:
					loggerProxy.Info("gRPC server stopped gracefully")
				case <-stopCtx.Done():
					loggerProxy.Warn("GracefulStop timeout, forcing stop")
					grpcServer.Stop()
				}
				// Close every live proxy session and tear the engine pool down
				// (execution flow step 7) before the base engine goes away.
				loggerProxy.Info("Closing proxy sessions...")
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
				server.CloseSessions(closeCtx)
				closeCancel()
				if eventsBridge != nil {
					// GracefulStop already closed the streams (each handler
					// unsubscribed); Close stops a reader that may still be
					// draining, before the pool under it goes away.
					loggerProxy.Info("Stopping events bridge...")
					if err := eventsBridge.Close(); err != nil {
						loggerProxy.Errorf("Error stopping the events bridge: %v", err)
					}
				}
				if eventsRdb != nil {
					if err := eventsRdb.Close(); err != nil {
						loggerProxy.Errorf("Error closing the events bridge Redis client: %v", err)
					}
				}
				loggerProxy.Info("Shutting down metadata client...")
				if err := m.Shutdown(); err != nil {
					loggerProxy.Errorf("Error shutting down metadata client: %v", err)
				}
				loggerProxy.Info("Metadata client shutdown complete")
			}()

			if err := grpcServer.Serve(lis); err != nil {
				loggerProxy.Fatalf("Failed to serve: %v", err)
			}

			loggerProxy.Info("Meta proxy shutdown complete")
			return nil
		},
	}
}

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
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"

	"github.com/juicedata/juicefs/pkg/meta"
	snappb "github.com/juicedata/juicefs/pkg/meta/snapshot_pb"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/urfave/cli/v2"
)

var loggerSnapshot = utils.GetLogger("juicefs-snapshot")

// Snapshot service limits (change add-consolidation-scan-sources, D8 v2):
// the flags tune the walk budget, the wire layout constants live in
// pkg/meta/snapshot_server.go.
const (
	snapshotDefaultWalkConcurrency = 16
	snapshotMaxWalkConcurrency     = 64
	snapshotDefaultMaxWalks        = 8
	snapshotDefaultShutdownTimeout = 15 * time.Second
	// gRPC message size limits: walk batches are small (1024 entries of a
	// few hundred bytes each), so 4 MiB receive / 16 MiB send leave a wide
	// margin without the meta proxy's 256 MiB file transfer sizes.
	snapshotMaxRecvMsgSize = 4 << 20
	snapshotMaxSendMsgSize = 16 << 20
	// Server-side keepalive (D8): clients ping every 30s, the server
	// expects pings no closer than 10s, also without active streams.
	snapshotKeepaliveTime    = 30 * time.Second
	snapshotKeepaliveTimeout = 10 * time.Second
	snapshotKeepaliveMinTime = 10 * time.Second
)

// Environment contract of the snapshot service (task 4F.4) — the gateway
// credentials come from either the static deploy pair (change
// add-snapshot-static-auth) or the keymanager trio, the same AGIO_* keys the
// gateway platform mode consumes (cmd/gateway_platform.go); the deployment
// provides them, values are never logged. The AGIO_KEYMANAGER_TLS_* set is
// optional (consumed by newKeyManagerClient the same way the gateway's minio
// fork consumes it).
const (
	// Static mode: the single provisioned key pair (deploy secret); rotation
	// is a manual redeploy with a new pair + restart. Secret.
	snapshotEnvAccessKey    = "AGIO_SNAPSHOT_ACCESS_KEY"
	snapshotEnvAccessSecret = "AGIO_SNAPSHOT_ACCESS_SECRET"

	// Keymanager mode: the trio resolving access keys through the platform
	// keymanager. The node credential is Secret.
	snapshotEnvKeymanagerAddr           = "AGIO_KEYMANAGER_ADDR"
	snapshotEnvKeymanagerNodeCredential = "AGIO_KEYMANAGER_NODE_CREDENTIAL"
	snapshotEnvFacilityID               = "AGIO_FACILITY_ID"

	snapshotEnvKeymanagerTLSCA         = "AGIO_KEYMANAGER_TLS_CA"
	snapshotEnvKeymanagerTLSCert       = "AGIO_KEYMANAGER_TLS_CERT"
	snapshotEnvKeymanagerTLSKey        = "AGIO_KEYMANAGER_TLS_KEY"
	snapshotEnvKeymanagerTLSServerName = "AGIO_KEYMANAGER_TLS_SERVER_NAME"
)

// snapshotAuthMode is the gateway credential source selected by
// validateSnapshotEnv from the deployment environment.
type snapshotAuthMode int

const (
	// snapshotAuthModeUnset is the zero value: validateSnapshotEnv failed,
	// the mode is undefined.
	snapshotAuthModeUnset snapshotAuthMode = iota
	// snapshotAuthModeStatic validates the presented pair against the
	// provisioned AGIO_SNAPSHOT_ACCESS_KEY/SECRET pair (deploy secret).
	snapshotAuthModeStatic
	// snapshotAuthModeKeymanager resolves access keys through the platform
	// keymanager (revocation propagates within the resolver cache TTL).
	snapshotAuthModeKeymanager
)

// snapshotTLSConfig builds the listener TLS config; TLS is mandatory for the
// snapshot service (D8 v2: the gateway credentials travel in gRPC metadata,
// so plaintext is not supported).
func snapshotTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("TLS is mandatory for the snapshot service: set both --tls-cert and --tls-key")
	}
	cfg, err := serverTLSConfig(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("TLS is mandatory for the snapshot service: set both --tls-cert and --tls-key")
	}
	return cfg, nil
}

// clampWalkConcurrency bounds --walk-concurrency (M4): values below 1 fall
// back to the default, values above the cap to the cap itself — thousands of
// Readdir/s must not overload the meta engine.
func clampWalkConcurrency(v int) int {
	if v <= 0 {
		return snapshotDefaultWalkConcurrency
	}
	if v > snapshotMaxWalkConcurrency {
		return snapshotMaxWalkConcurrency
	}
	return v
}

// validateSnapshotEnv enforces the environment contract of the selected auth
// mode and returns the resolved mode, reporting the offending key names only
// (values are secrets). getenv is injected so tests can run without touching
// the process environment.
//
// Mode selection (change add-snapshot-static-auth): a fully configured static
// pair selects the static mode — the keymanager env is then ignored, except
// AGIO_KEYMANAGER_NODE_CREDENTIAL, whose presence marks the keymanager intent
// and is reported as a configuration conflict (deploy templates always carry
// AGIO_KEYMANAGER_ADDR, so it alone cannot be the conflict signal). A partial
// static pair is an error naming the missing key. Without a static pair the
// keymanager trio is mandatory, as before.
func validateSnapshotEnv(getenv func(string) string) (snapshotAuthMode, error) {
	accessKey := getenv(snapshotEnvAccessKey)
	accessSecret := getenv(snapshotEnvAccessSecret)
	switch {
	case accessKey != "" && accessSecret != "":
		if getenv(snapshotEnvKeymanagerNodeCredential) != "" {
			return snapshotAuthModeUnset, fmt.Errorf("both static and keymanager credentials are configured (%s/%s and %s); unset one of them",
				snapshotEnvAccessKey, snapshotEnvAccessSecret, snapshotEnvKeymanagerNodeCredential)
		}
		return snapshotAuthModeStatic, nil
	case accessKey != "" || accessSecret != "":
		// A half-provisioned pair is a deployment error: name the missing
		// key, never the values.
		if accessKey == "" {
			return snapshotAuthModeUnset, fmt.Errorf("mandatory environment variable %s is empty or unset: the static pair is partial", snapshotEnvAccessKey)
		}
		return snapshotAuthModeUnset, fmt.Errorf("mandatory environment variable %s is empty or unset: the static pair is partial", snapshotEnvAccessSecret)
	default:
		for _, key := range []string{
			snapshotEnvKeymanagerAddr,
			snapshotEnvKeymanagerNodeCredential,
			snapshotEnvFacilityID,
		} {
			if getenv(key) == "" {
				return snapshotAuthModeUnset, fmt.Errorf("mandatory environment variable %s is empty or unset", key)
			}
		}
		return snapshotAuthModeKeymanager, nil
	}
}

func cmdSnapshot() *cli.Command {
	return &cli.Command{
		Name:      "snapshot",
		Usage:     "Serve metadata tree snapshots to the agio platform over gRPC",
		ArgsUsage: "META-URL ADDRESS",
		Category:  "SERVICE",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "tls-cert",
				Usage:    "TLS server certificate PEM file (mandatory; plaintext is not supported)",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "tls-key",
				Usage:    "TLS server private key PEM file (mandatory; plaintext is not supported)",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "metrics",
				Usage: "address to export metrics, empty disables the metrics endpoint",
				Value: "",
			},
			&cli.IntFlag{
				Name:  "walk-concurrency",
				Usage: "number of concurrent Readdir workers per walk (capped at 64)",
				Value: snapshotDefaultWalkConcurrency,
			},
			&cli.IntFlag{
				Name:  "max-walks",
				Usage: "maximum number of concurrently served walks",
				Value: snapshotDefaultMaxWalks,
			},
			&cli.DurationFlag{
				Name:  "shutdown-timeout",
				Usage: "graceful shutdown timeout before the server is force-stopped",
				Value: snapshotDefaultShutdownTimeout,
			},
		},
		Action: func(c *cli.Context) error {
			setup(c, 0)
			if c.NArg() != 2 {
				return fmt.Errorf("usage: juicefs snapshot META-URL ADDRESS")
			}
			metaUrl := c.Args().Get(0)
			addr := c.Args().Get(1)

			mode, err := validateSnapshotEnv(os.Getenv)
			if err != nil {
				loggerSnapshot.Fatalf("%v", err)
			}
			// In the static mode the facility id is optional (logs only).
			facilityID := os.Getenv(snapshotEnvFacilityID)

			tlsCfg, err := snapshotTLSConfig(c.String("tls-cert"), c.String("tls-key"))
			if err != nil {
				loggerSnapshot.Fatalf("Invalid TLS configuration: %v", err)
			}

			loggerSnapshot.Info("Starting JuiceFS metadata snapshot server")
			loggerSnapshot.Infof("Metadata backend URL: %s", utils.RemovePassword(metaUrl))
			loggerSnapshot.Infof("gRPC address: %s", addr)
			loggerSnapshot.Infof("Walk concurrency: %d, walk limit: %d", clampWalkConcurrency(c.Int("walk-concurrency")), c.Int("max-walks"))

			// No fs handle, no mount: the walk goes through the plain meta
			// engine (Lookup/Readdir), exactly like the meta proxy does.
			m := meta.NewClient(metaUrl, meta.DefaultConf())
			metaReady := true
			if format, err := m.Load(true); err != nil {
				// Same tolerance as the meta proxy: a not-yet-reachable
				// engine is not fatal at startup; the walk gate keeps
				// answering Unavailable until a restart sees it loaded.
				metaReady = false
				loggerSnapshot.Warnf("Failed to load volume format (walks are rejected until the engine is reachable): %v", err)
			} else {
				loggerSnapshot.Infof("Metadata engine ready (volume %q, facility %s)", format.Name, facilityID)
			}

			// The resolver speaks for this deployment: the static mode
			// validates the provisioned deploy pair (no keymanager client is
			// built at all), the keymanager mode resolves gateway keys
			// against the platform keymanager with the node credential and
			// pins them to this facility.
			var km meta.KeyManagerClient
			var resolver meta.GatewayCredentialResolver
			switch mode {
			case snapshotAuthModeStatic:
				resolver, err = meta.NewStaticGatewayResolver(os.Getenv(snapshotEnvAccessKey), os.Getenv(snapshotEnvAccessSecret))
				if err != nil {
					loggerSnapshot.Fatalf("%v", err)
				}
			case snapshotAuthModeKeymanager:
				km, err = meta.NewKeyManagerClient(os.Getenv(snapshotEnvKeymanagerAddr),
					os.Getenv(snapshotEnvKeymanagerTLSCert),
					os.Getenv(snapshotEnvKeymanagerTLSKey),
					os.Getenv(snapshotEnvKeymanagerTLSCA),
					os.Getenv(snapshotEnvKeymanagerTLSServerName))
				if err != nil {
					loggerSnapshot.Fatalf("Failed to create the keymanager client: %v", err)
				}
				resolver, err = meta.NewGatewayCredentialResolver(km, os.Getenv(snapshotEnvKeymanagerNodeCredential), facilityID)
				if err != nil {
					loggerSnapshot.Fatalf("%v", err)
				}
			case snapshotAuthModeUnset:
				// Unreachable: validateSnapshotEnv already failed above.
				loggerSnapshot.Fatalf("No gateway credential mode is configured")
			}

			opts := meta.SnapshotServerOptions{
				WalkConcurrency: clampWalkConcurrency(c.Int("walk-concurrency")),
				MaxWalks:        c.Int("max-walks"),
				MetaReady:       metaReady,
			}
			// Metrics endpoint (task 4F.5): the same scrape surface as the
			// other commands, but WITHOUT the juicefs_ prefix (D10) — the
			// snapshot families are registered through a labels-only wrapper
			// over a fresh registry.
			if metricsAddr := c.String("metrics"); metricsAddr != "" {
				registry := prometheus.NewRegistry()
				registerer := prometheus.WrapRegistererWith(metricsCommonLabels(c, "snapshot", ""), registry)
				registerer.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
				registerer.MustRegister(collectors.NewGoCollector())
				opts.Registerer = registerer
				exposeMetrics(c, registerer, registry)
				loggerSnapshot.Infof("Metrics endpoint: %s", metricsAddr)
			}
			server := meta.NewTreeSnapshotServer(m, opts)

			grpcServer := grpc.NewServer(
				grpc.MaxRecvMsgSize(snapshotMaxRecvMsgSize),
				grpc.MaxSendMsgSize(snapshotMaxSendMsgSize),
				grpc.KeepaliveParams(keepalive.ServerParameters{
					Time:    snapshotKeepaliveTime,
					Timeout: snapshotKeepaliveTimeout,
				}),
				grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
					MinTime:             snapshotKeepaliveMinTime,
					PermitWithoutStream: true,
				}),
				grpc.ChainStreamInterceptor(server.AuthStreamInterceptor(resolver)),
				grpc.Creds(credentials.NewTLS(tlsCfg)),
			)
			snappb.RegisterTreeSnapshotServer(grpcServer, server)
			// Standard health probe (no fork precedent): serving until the
			// drain starts, then NOT_SERVING while the streams finish.
			healthServer := health.NewServer()
			healthpb.RegisterHealthServer(grpcServer, healthServer)
			healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)

			lis, err := net.Listen("tcp", addr)
			if err != nil {
				loggerSnapshot.Fatalf("Failed to listen on %s: %v", addr, err)
			}
			loggerSnapshot.Infof("gRPC server listening on %s (TLS enforced)", lis.Addr())

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

			go func() {
				<-sigCh
				loggerSnapshot.Info("Received shutdown signal, draining walks")
				cancel()
			}()

			shutdownDone := make(chan struct{})
			go func() {
				<-ctx.Done()
				// Stop accepting new walks and cancel the in-flight ones
				// before the gRPC graceful stop waits on the streams.
				server.Shutdown()
				healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
				loggerSnapshot.Info("Stopping gRPC server...")
				stopCtx, stopCancel := context.WithTimeout(context.Background(), c.Duration("shutdown-timeout"))
				defer stopCancel()
				done := make(chan struct{})
				go func() {
					grpcServer.GracefulStop()
					close(done)
				}()
				select {
				case <-done:
					loggerSnapshot.Info("gRPC server stopped gracefully")
				case <-stopCtx.Done():
					loggerSnapshot.Warn("GracefulStop timeout, forcing stop")
					grpcServer.Stop()
				}
				loggerSnapshot.Info("Shutting down metadata client...")
				if err := m.Shutdown(); err != nil {
					loggerSnapshot.Errorf("Error shutting down metadata client: %v", err)
				}
				if km != nil {
					loggerSnapshot.Info("Closing keymanager client...")
					if err := km.Close(); err != nil {
						loggerSnapshot.Errorf("Error closing keymanager client: %v", err)
					}
				}
				loggerSnapshot.Info("Snapshot server shutdown complete")
				close(shutdownDone)
			}()

			if err := grpcServer.Serve(lis); err != nil {
				loggerSnapshot.Fatalf("Failed to serve: %v", err)
			}
			// Serve returns once the graceful stop finishes; wait for the
			// shutdown goroutine so the metadata sessions and the keymanager
			// connection are closed before the process exits.
			<-shutdownDone
			return nil
		},
	}
}

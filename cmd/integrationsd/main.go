// Command integrationsd serves the registered integrations over mutual TLS.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	"github.com/getsphericon/integrations/executor"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/otelconf"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

// drainTimeout is what the calls at hand get to finish when the daemon stops. It is longer than any
// operation of an executor but three, which the caller makes again: the replacement of an ad audience, which
// changes nothing at the platform when it breaks off before the list has been read, and the load and the swap
// of a table of a Warehouse feed, which can be sent twice.
const drainTimeout = 35 * time.Second

// connectionGrace is what a call gets to finish on a connection that has reached its age.
const connectionGrace = integrations.MaxCallDuration + time.Minute

// clientPingInterval is how often a client may ping its connection to find a copy of the daemon that
// vanished without closing it: gRPC clients ping every 10 seconds at most, and may come early.
const clientPingInterval = 5 * time.Second

func main() {
	address := flag.String("listen", ":8443", "gRPC listen address")
	certFile := flag.String("tls-cert", "", "PEM-encoded server certificate chain")
	keyFile := flag.String("tls-key", "", "PEM-encoded server private key")
	caFile := flag.String("client-ca", "", "PEM-encoded CA bundle for client certificates")
	providerOptions := flag.String("provider-options", "", "JSON deployment options keyed by Provider ID")
	maxConnectionAge := flag.Duration("max-connection-age", time.Minute,
		"age at which a client connection is closed, so that the client resolves the executor's name again")
	flag.Parse()

	if err := run(*address, *certFile, *keyFile, *caFile, *providerOptions, *maxConnectionAge); err != nil {
		log.Fatal(err)
	}
}

func run(address, certFile, keyFile, caFile, providerOptions string, maxConnectionAge time.Duration) (err error) {
	if os.Getenv("OTEL_CONFIG_FILE") != "" {
		sdk, setupErr := otelconf.NewSDK()
		if setupErr != nil {
			return fmt.Errorf("initialize OpenTelemetry SDK: %w", setupErr)
		}
		otel.SetTracerProvider(sdk.TracerProvider())
		otel.SetMeterProvider(sdk.MeterProvider())
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = errors.Join(err, sdk.Shutdown(ctx))
		}()
	}
	return serve(address, certFile, keyFile, caFile, providerOptions, maxConnectionAge)
}

func serve(address, certFile, keyFile, caFile, providerOptions string, maxConnectionAge time.Duration) error {
	registry, err := catalog.New(catalog.Options{ProviderOptions: providerOptions})
	if err != nil {
		return fmt.Errorf("-provider-options: %w", err)
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return errors.New("-tls-cert, -tls-key and -client-ca are required")
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("load server certificate and key: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return fmt.Errorf("read client CA bundle: %w", err)
	}
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(caPEM) {
		return errors.New("client CA bundle contains no valid certificates")
	}
	server := grpc.NewServer(
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionAge: maxConnectionAge, MaxConnectionAgeGrace: connectionGrace}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: clientPingInterval, PermitWithoutStream: true}),
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithPropagators(propagation.TraceContext{}))),
		grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{certificate},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clientCAs,
			MinVersion:   tls.VersionTLS12,
		})))
	executor.RegisterServer(server, registry)
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(server, healthServer)

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() {
		// Serve closes the listener on shutdown; a second Close has nothing left to report.
		_ = listener.Close()
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopOnSignal := context.AfterFunc(ctx, func() {
		healthServer.Shutdown()
		// Finish the calls at hand. Clients left when the health status changed and the
		// server said it was going away.
		timer := time.AfterFunc(drainTimeout, server.Stop)
		defer timer.Stop()
		server.GracefulStop()
	})
	defer stopOnSignal()

	fmt.Printf("listening on %s\n", listener.Addr())
	return server.Serve(listener)
}

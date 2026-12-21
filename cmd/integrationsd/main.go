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
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/otelconf"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func main() {
	address := flag.String("listen", ":8443", "gRPC listen address")
	certFile := flag.String("tls-cert", "", "PEM-encoded server certificate chain")
	keyFile := flag.String("tls-key", "", "PEM-encoded server private key")
	caFile := flag.String("client-ca", "", "PEM-encoded CA bundle for client certificates")
	providerOptions := flag.String("provider-options", "", "JSON deployment options keyed by Provider ID")
	flag.Parse()

	if err := run(*address, *certFile, *keyFile, *caFile, *providerOptions); err != nil {
		log.Fatal(err)
	}
}

func run(address, certFile, keyFile, caFile, providerOptions string) (err error) {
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
	return serve(address, certFile, keyFile, caFile, providerOptions)
}

func serve(address, certFile, keyFile, caFile, providerOptions string) error {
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
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithPropagators(propagation.TraceContext{}))),
		grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{certificate},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clientCAs,
			MinVersion:   tls.VersionTLS12,
		})))
	integrations.RegisterServer(server, registry)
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
		// Drain bounded sends before the container runtime stops the process.
		timer := time.AfterFunc(20*time.Second, server.Stop)
		defer timer.Stop()
		server.GracefulStop()
	})
	defer stopOnSignal()

	fmt.Printf("listening on %s\n", listener.Addr())
	return server.Serve(listener)
}

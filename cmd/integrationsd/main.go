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
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/getsphericon/integrations/providers/workflows"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/otelconf"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func main() {
	address := flag.String("listen", ":8443", "gRPC listen address")
	certFile := flag.String("tls-cert", "", "PEM-encoded server certificate chain")
	keyFile := flag.String("tls-key", "", "PEM-encoded server private key")
	caFile := flag.String("client-ca", "", "PEM-encoded CA bundle for client certificates")
	endpoint := flag.String("vonage-endpoint", "", "Vonage Messages API URL override for controlled fixtures")
	telegramAPI := flag.String("telegram-api", "", "Telegram Bot API URL override for controlled fixtures")
	flag.Parse()

	if err := run(*address, *certFile, *keyFile, *caFile, *endpoint, *telegramAPI); err != nil {
		log.Fatal(err)
	}
}

func run(address, certFile, keyFile, caFile, endpoint, telegramAPI string) (err error) {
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
	return serve(address, certFile, keyFile, caFile, endpoint, telegramAPI)
}

func serve(address, certFile, keyFile, caFile, endpoint, telegramAPI string) error {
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
	registry := integrations.NewRegistry()
	if err := registry.Register(vonage.New(nil, endpoint)); err != nil {
		return err
	}
	if err := registry.Register(twilio.New(nil, "")); err != nil {
		log.Fatal(err)
	}
	if err := registry.Register(plivo.New(nil, "")); err != nil {
		return err
	}
	if err := registry.Register(telegram.New(nil, telegramAPI)); err != nil {
		return err
	}
	if err := registry.Register(meta.New(nil, "")); err != nil {
		return err
	}
	if err := registry.Register(ses.New(nil)); err != nil {
		return err
	}
	for _, provider := range []*smtp.Adapter{
		smtp.New(smtp.Connection{}, false),
		smtp.NewMailgun(smtp.Connection{}, false),
		smtp.NewPostmark(smtp.Connection{}, false),
	} {
		if err := registry.Register(provider); err != nil {
			return err
		}
	}
	if err := registry.Register(shopify.New(nil)); err != nil {
		return err
	}
	if err := registry.Register(segment.New()); err != nil {
		return err
	}
	if err := registry.Register(rudderstack.New()); err != nil {
		return err
	}
	for _, guide := range workflows.Providers() {
		if err := registry.Register(guide); err != nil {
			return err
		}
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

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() {
		// Serve closes the listener on shutdown; a second Close has nothing left to report.
		_ = listener.Close()
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-signals:
			// Drain bounded sends before the container runtime stops the process.
			timer := time.AfterFunc(20*time.Second, server.Stop)
			defer timer.Stop()
			server.GracefulStop()
		case <-done:
		}
	}()

	fmt.Printf("listening on %s\n", listener.Addr())
	return server.Serve(listener)
}

package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"
)

func TestDaemonRejectsInvalidProviderOptions(t *testing.T) {
	err := run("127.0.0.1:0", "", "", "", `{"telegram":{"apiURL":"https://user:private-value@example.com"}}`, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "telegram.apiURL") || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("expected a redacted error naming the invalid option, got %v", err)
	}
}

func TestDaemonServesCatalogAndSendsSMS(t *testing.T) {
	accountID := "AC" + strings.Repeat("01234567", 4)
	messageID := "SM" + strings.Repeat("01234567", 4)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, secret, ok := r.BasicAuth()
		if r.Method != http.MethodPost || !ok || key != accountID || secret != "fixture-token" ||
			r.URL.Path != "/2010-04-01/Accounts/"+accountID+"/Messages.json" {
			t.Error("unexpected provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, jsontest.Of(map[string]string{"sid": messageID})); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer provider.Close()

	dir := t.TempDir()
	ca, caKey, _ := issueCertificate(t, dir, "ca", x509.ExtKeyUsageAny, nil, nil)
	_, _, client := issueCertificate(t, dir, "client", x509.ExtKeyUsageClientAuth, ca, caKey)
	issueCertificate(t, dir, "server", x509.ExtKeyUsageServerAuth, ca, caKey)
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	binary := os.Getenv("INTEGRATIONSD_SMOKE_COMMAND")
	if binary == "" {
		binary = filepath.Join(dir, "integrationsd")
		if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
			t.Fatalf("build integrationsd: %v\n%s", err, output)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	options, err := json.Marshal(map[string]map[string]string{"twilio": {"endpoint": provider.URL}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "-listen", "127.0.0.1:0",
		"-tls-cert", filepath.Join(dir, "server.pem"), "-tls-key", filepath.Join(dir, "server.key"),
		"-client-ca", filepath.Join(dir, "ca.pem"), "-provider-options", string(options))
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	var address string
	if _, err := fmt.Fscanf(bufio.NewReader(stdout), "listening on %s\n", &address); err != nil {
		t.Fatalf("read listener address: %v", err)
	}

	connect := func(certs ...tls.Certificate) integrations.Executor {
		t.Helper()
		conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: roots, Certificates: certs, MinVersion: tls.VersionTLS12,
		})))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return executor.NewRemote(conn)
	}

	if _, err := connect().ListProviders(ctx); err == nil {
		t.Fatal("catalog accepted a client without a certificate")
	}
	remote := connect(client)
	providers, err := remote.ListProviders(ctx)
	if err != nil || !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "twilio"
	}) {
		t.Fatalf("expected Twilio from catalog: %v, %v", providers, err)
	}
	if !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "plivo" && provider.GetSettingsVersion() == 1 &&
			slices.Contains(provider.GetCapabilities(), integrationv1.Capability_CAPABILITY_SMS_SEND)
	}) {
		t.Fatalf("expected Plivo SMS from catalog: %v", providers)
	}
	if !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "n8n" && len(provider.GetSetupSections()) > 0 &&
			provider.GetDataSource() != nil
	}) {
		t.Fatal("expected n8n guide from catalog")
	}
	healthConn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: roots, Certificates: []tls.Certificate{client}, MinVersion: tls.VersionTLS12,
	})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = healthConn.Close() })
	if health, err := healthpb.NewHealthClient(healthConn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil ||
		health.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health check: %v, %v", health, err)
	}
	embedded, err := catalog.New(catalog.Options{HTTPClient: provider.Client(), ProviderOptions: string(options)})
	if err != nil {
		t.Fatal(err)
	}
	request := &integrationv1.SendSMSRequest{
		Account:  &integrationv1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"accountSid": accountID, "authToken": "fixture-token"})},
		Settings: map[string]string{"senderKind": "alphanumeric", "from": "Example"},
		To:       "+447700900000", Body: "Fixture message",
	}
	response, err := remote.SendSMS(ctx, request)
	if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != messageID {
		t.Fatalf("expected fixture acceptance: %v, %v", response, err)
	}
	localResponse, err := embedded.SendSMS(ctx, request)
	if err != nil || !proto.Equal(localResponse, response) {
		t.Fatalf("embedded fixture response differs from daemon: %v, %v", localResponse, err)
	}
}

// dialDaemon runs the daemon with the flags and answers a connection to it that a call has opened.
func dialDaemon(t *testing.T, flags []string, options ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	dir := t.TempDir()
	ca, caKey, _ := issueCertificate(t, dir, "ca", x509.ExtKeyUsageAny, nil, nil)
	_, _, client := issueCertificate(t, dir, "client", x509.ExtKeyUsageClientAuth, ca, caKey)
	issueCertificate(t, dir, "server", x509.ExtKeyUsageServerAuth, ca, caKey)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	binary := filepath.Join(dir, "integrationsd")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build integrationsd: %v\n%s", err, output)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	cmd := exec.CommandContext(ctx, binary, append(flags, "-listen", "127.0.0.1:0",
		"-tls-cert", filepath.Join(dir, "server.pem"), "-tls-key", filepath.Join(dir, "server.key"),
		"-client-ca", filepath.Join(dir, "ca.pem"))...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	var address string
	if _, err := fmt.Fscanf(bufio.NewReader(stdout), "listening on %s\n", &address); err != nil {
		t.Fatalf("read listener address: %v", err)
	}
	conn, err := grpc.NewClient(address, append(options, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: roots, Certificates: []tls.Certificate{client}, MinVersion: tls.VersionTLS12,
	})))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	callCtx, cancelCall := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelCall()
	if _, err := healthpb.NewHealthClient(conn).Check(callCtx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if state := conn.GetState(); state != connectivity.Ready {
		t.Fatalf("connection is %v after a call", state)
	}
	return conn
}

// A client resolves the name of an executor again only when a connection closes, so the daemon
// closes each by age to have copies added later found.
func TestDaemonClosesConnectionsByAge(t *testing.T) {
	t.Parallel()
	conn := dialDaemon(t, []string{"-max-connection-age", "1s"})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if !conn.WaitForStateChange(ctx, connectivity.Ready) {
		t.Fatal("the daemon kept the connection past its age")
	}
}

// A client finds a copy that vanished by pinging it. gRPC lets it ping every 10 seconds at most, and
// a server that allows less closes the connection at the third ping too many.
func TestDaemonAllowsTheClientsPings(t *testing.T) {
	t.Parallel()
	conn := dialDaemon(t, []string{"-max-connection-age", "10m"},
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, PermitWithoutStream: true}))
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if conn.WaitForStateChange(ctx, connectivity.Ready) {
		t.Fatalf("the daemon closed the connection of a client that pings: %v", conn.GetState())
	}
}

func issueCertificate(t *testing.T, dir, name string, usage x509.ExtKeyUsage, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	if parent == nil {
		template.IsCA = true
		template.BasicConstraintsValid = true
		template.KeyUsage |= x509.KeyUsageCertSign
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for path, block := range map[string]*pem.Block{
		name + ".pem": {Type: "CERTIFICATE", Bytes: der},
		name + ".key": {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(dir, path), pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return cert, key, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

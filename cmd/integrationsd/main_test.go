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
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

func TestDaemonServesCatalogAndSendsSMS(t *testing.T) {
	const messageID = "aaaaaaaa-bbbb-4ccc-8ddd-0123456789ab"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, secret, ok := r.BasicAuth()
		if r.Method != http.MethodPost || !ok || key != "fixture-key" || secret != "fixture-secret" {
			t.Error("unexpected provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		if _, err := fmt.Fprintf(w, `{"message_uuid":%q}`, messageID); err != nil {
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
	cmd := exec.CommandContext(ctx, binary, "-listen", "127.0.0.1:0",
		"-tls-cert", filepath.Join(dir, "server.pem"), "-tls-key", filepath.Join(dir, "server.key"),
		"-client-ca", filepath.Join(dir, "ca.pem"), "-vonage-endpoint", provider.URL)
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
		return integrations.NewRemote(conn)
	}

	if _, err := connect().ListProviders(ctx); err == nil {
		t.Fatal("catalog accepted a client without a certificate")
	}
	remote := connect(client)
	providers, err := remote.ListProviders(ctx)
	if err != nil || !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "vonage"
	}) {
		t.Fatalf("expected Vonage from catalog: %v, %v", providers, err)
	}
	if !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "plivo" && provider.GetSettingsVersion() == 1 &&
			slices.Contains(provider.GetCapabilities(), integrationv1.Capability_CAPABILITY_SMS_SEND)
	}) {
		t.Fatalf("expected Plivo SMS from catalog: %v", providers)
	}
	if !slices.ContainsFunc(providers, func(provider *integrationv1.ProviderManifest) bool {
		return provider.GetProviderId() == "n8n" && len(provider.GetSetupSections()) > 0 &&
			slices.Contains(provider.GetCapabilities(), integrationv1.Capability_CAPABILITY_HTTP_API_GUIDE)
	}) {
		t.Fatal("expected n8n guide from catalog")
	}
	embedded, err := catalog.New(catalog.Options{HTTPClient: provider.Client(), VonageEndpoint: provider.URL})
	if err != nil {
		t.Fatal(err)
	}
	request := &integrationv1.SendSMSRequest{
		ProviderId: "vonage", ApiKey: "fixture-key", ApiSecret: "fixture-secret",
		From: "Example", To: "+447700900000", Body: "Fixture message",
	}
	response, err := remote.SendSMS(ctx, request)
	if err != nil || response.GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != messageID {
		t.Fatalf("expected fixture acceptance: %v, %v", response, err)
	}
	localResponse, err := embedded.SendSMS(ctx, request)
	if err != nil || !proto.Equal(localResponse, response) {
		t.Fatalf("embedded fixture response differs from daemon: %v, %v", localResponse, err)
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

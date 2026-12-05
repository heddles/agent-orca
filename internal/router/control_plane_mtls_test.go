/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/compute"
)

func generateTestMTLSBundle(t *testing.T, dir string) (caPath, srvCertPath, srvKeyPath, cliCertPath, cliKeyPath string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agent-orca-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPath = filepath.Join(dir, "ca.crt")
	writePEM(t, caPath, "CERTIFICATE", caDER)

	issue := func(name string, serial int64, isServer bool) (string, string) {
		k, genErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if genErr != nil {
			t.Fatalf("generate %s key: %v", name, genErr)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, certErr := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if certErr != nil {
			t.Fatalf("create %s cert: %v", name, certErr)
		}
		kDER, _ := x509.MarshalECPrivateKey(k)
		cp := filepath.Join(dir, name+".crt")
		kp := filepath.Join(dir, name+".key")
		writePEM(t, cp, "CERTIFICATE", der)
		writePEM(t, kp, "EC PRIVATE KEY", kDER)
		return cp, kp
	}

	srvCertPath, srvKeyPath = issue("server", 2, true)
	cliCertPath, cliKeyPath = issue("client", 3, false)
	return caPath, srvCertPath, srvKeyPath, cliCertPath, cliKeyPath
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestControlPlaneServer_MTLSHandshakeAndBind(t *testing.T) {
	dir := t.TempDir()
	caPath, srvCert, srvKey, cliCert, cliKey := generateTestMTLSBundle(t, dir)

	srvTLS, err := NewControlPlaneTLSConfig(srvCert, srvKey, caPath)
	if err != nil {
		t.Fatalf("NewControlPlaneTLSConfig: %v", err)
	}

	var bound compute.SidecarBinding
	cp := NewControlPlaneServer(func(b compute.SidecarBinding) error {
		bound = b
		return nil
	})
	ts := httptest.NewUnstartedServer(cp.Handler())
	ts.TLS = srvTLS
	ts.StartTLS()
	defer ts.Close()

	// 1. Valid mTLS client succeeds via compute.HTTPBinder.
	mtlsClient, err := compute.NewControlPlaneHTTPClient(cliCert, cliKey, caPath)
	if err != nil {
		t.Fatalf("NewControlPlaneHTTPClient: %v", err)
	}
	binder := compute.HTTPBinder(mtlsClient)
	const wantRun = "mtls-run-1"
	if err := binder(context.Background(), ts.URL, compute.SidecarBinding{
		RunID:     wantRun,
		SessionID: "mtls-sess-1",
		TenantID:  "tnt_01960000-0000-7000-8000-000000000001",
		Namespace: "ns-a",
		AgentName: "bot",
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("mTLS bind failed: %v", err)
	}
	if bound.RunID != wantRun {
		t.Fatalf("bound.RunID = %q, want %q", bound.RunID, wantRun)
	}

	// 2. Client without a client certificate is rejected at TLS handshake.
	noCertClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	if err := compute.HTTPBinder(noCertClient)(context.Background(), ts.URL, compute.SidecarBinding{
		RunID:     "unauth-run",
		Namespace: "ns-a",
		AgentName: "bot",
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	}); err == nil {
		t.Fatalf("expected unauthenticated TLS client to be rejected, got nil error")
	}
}

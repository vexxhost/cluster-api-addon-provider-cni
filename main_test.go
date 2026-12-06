/*
Copyright 2026 VEXXHOST, Inc.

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

package main

import (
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
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"sigs.k8s.io/cluster-api/util/flags"

	"github.com/vexxhost/cluster-api-addon-provider-cni/catalog"
)

func TestHookServerEnforcesTLSOptions(t *testing.T) {
	g := NewWithT(t)

	certDir := t.TempDir()
	writeSelfSignedCert(t, certDir)

	ln, err := net.Listen("tcp", ":0")
	g.Expect(err).ToNot(HaveOccurred())
	port := ln.Addr().(*net.TCPAddr).Port
	g.Expect(ln.Close()).To(Succeed())

	tlsOpts, _, err := flags.GetManagerOptions(flags.ManagerOptions{
		TLSMinVersion:       "VersionTLS13",
		TLSCurvePreferences: []int32{int32(tls.X25519MLKEM768)},
		DiagnosticsAddress:  "0",
	})
	g.Expect(err).ToNot(HaveOccurred())

	catalogs, err := catalog.Builtin()
	g.Expect(err).ToNot(HaveOccurred())

	srv, err := newHookServer(catalogs, nil, port, certDir, tlsOpts)
	g.Expect(err).ToNot(HaveOccurred())

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	defer func() {
		cancel()
		g.Eventually(errCh, 5*time.Second).Should(Receive(BeNil()))
	}()

	g.Eventually(func() error {
		select {
		case startErr := <-errCh:
			t.Fatalf("hook server exited early: %v", startErr)
		default:
		}
		return srv.StartedChecker()(nil)
	}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

	addr := fmt.Sprintf("127.0.0.1:%d", port)

	// A TLS 1.3 client supporting X25519MLKEM768 connects and negotiates PQC.
	conn, err := tls.Dial("tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		CurvePreferences:   []tls.CurveID{tls.X25519MLKEM768},
	})
	g.Expect(err).ToNot(HaveOccurred())
	state := conn.ConnectionState()
	g.Expect(conn.Close()).To(Succeed())
	g.Expect(state.Version).To(Equal(uint16(tls.VersionTLS13)))
	g.Expect(state.CurveID).To(Equal(tls.X25519MLKEM768))

	// TLS 1.2 is rejected when --tls-min-version=VersionTLS13 is set.
	if badConn, err := tls.Dial("tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
		MaxVersion:         tls.VersionTLS12,
	}); err == nil {
		_ = badConn.Close()
		t.Fatal("TLS 1.2 must be rejected")
	}

	// A TLS 1.3 client offering only classical X25519 is rejected when only
	// X25519MLKEM768 is allowed.
	if badConn, err := tls.Dial("tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		CurvePreferences:   []tls.CurveID{tls.X25519},
	}); err == nil {
		_ = badConn.Close()
		t.Fatal("classical-only curve must be rejected")
	}
}

func writeSelfSignedCert(t *testing.T, dir string) {
	t.Helper()
	g := NewWithT(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).ToNot(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).ToNot(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).ToNot(HaveOccurred())

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	g.Expect(os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0o600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600)).To(Succeed())
}

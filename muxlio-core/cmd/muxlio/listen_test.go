package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testCertificateName = "muxlio-test"

func writeTestCertKey(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: testCertificateName},
		DNSNames:     []string{testCertificateName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "test.crt")
	keyPath = filepath.Join(dir, "test.key")
	certOut, err := os.Create(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		certOut.Close()
		t.Fatal(err)
	}
	certOut.Close()
	keyOut, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := pem.Encode(keyOut, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}); err != nil {
		keyOut.Close()
		t.Fatal(err)
	}
	keyOut.Close()
	return certPath, keyPath
}

// probeIPv4Candidate returns true when host accepts a TCP connection and can
// exchange at least one byte. The check uses a temporary listener on the host
// so no external connectivity is required. Each probe is fully torn down before
// the function returns.
func probeIPv4Candidate(host string) (bool, string) {
	ip := net.ParseIP(host).To4()
	if ip == nil || ip.IsUnspecified() {
		return false, "expected a specific IPv4 address"
	}
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		return false, fmt.Sprintf("listen: %v", err)
	}
	defer ln.Close()

	deadline := time.Now().Add(2 * time.Second)
	if err := ln.SetDeadline(deadline); err != nil {
		return false, fmt.Sprintf("listener deadline: %v", err)
	}
	// TCP queues the connection until Accept, so the exchange can run
	// synchronously and close all three sockets before trying another address.
	dialer := net.Dialer{Deadline: deadline}
	client, err := dialer.Dial("tcp4", ln.Addr().String())
	if err != nil {
		return false, fmt.Sprintf("dial: %v", err)
	}
	defer client.Close()
	peer, err := ln.AcceptTCP()
	if err != nil {
		return false, fmt.Sprintf("accept: %v", err)
	}
	defer peer.Close()
	if peer.RemoteAddr().String() != client.LocalAddr().String() {
		return false, fmt.Sprintf("accepted unexpected peer %s", peer.RemoteAddr())
	}

	if err := client.SetWriteDeadline(deadline); err != nil {
		return false, fmt.Sprintf("client deadline: %v", err)
	}
	if err := peer.SetReadDeadline(deadline); err != nil {
		return false, fmt.Sprintf("peer deadline: %v", err)
	}
	const marker = 0x5a
	if _, err := client.Write([]byte{marker}); err != nil {
		return false, fmt.Sprintf("write: %v", err)
	}
	var buf [1]byte
	if _, err := io.ReadFull(peer, buf[:]); err != nil {
		return false, fmt.Sprintf("server read: %v", err)
	}
	if buf[0] != marker {
		return false, fmt.Sprintf("server read: unexpected byte %#x", buf[0])
	}
	return true, ""
}

// pickNonLoopbackIPv4 returns the first non-loopback IPv4 address that can
// complete a local TCP write-and-read exchange. It skips the test with
// diagnostics when no candidate supports the exchange.
func pickNonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var candidates []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil || ipnet.IP.IsLoopback() || ipnet.IP.IsUnspecified() {
				continue
			}
			candidates = append(candidates, ipnet.IP.String())
		}
	}
	if len(candidates) == 0 {
		t.Skip("no non-loopback IPv4 address available for TLS listen test")
	}
	host, failures := pickFromCandidates(candidates, probeIPv4Candidate)
	if host == "" {
		t.Skipf("no usable non-loopback IPv4 address found (tried %d candidate(s)):\n%s",
			len(candidates), strings.Join(failures, "\n"))
	}
	return host
}

func TestValidateListenConfigRejectsNonLoopbackWithoutTLS(t *testing.T) {
	if err := validateListenConfig("192.0.2.1:7600", "", ""); err == nil {
		t.Fatal("expected error for non-loopback without TLS")
	}
	if err := validateListenConfig("0.0.0.0:7600", "a.crt", "a.key"); err == nil {
		t.Fatal("expected error for wildcard addr with TLS files")
	}
	if err := validateListenConfig("0.0.0.0:7600", "", ""); err != nil {
		t.Fatalf("wildcard plain HTTP: %v", err)
	}
	if err := validateListenConfig("127.0.0.1:7600", "a.crt", "a.key"); err == nil {
		t.Fatal("expected error for loopback with TLS files")
	}
	if err := validateListenConfig("127.0.0.1:7600", "", ""); err != nil {
		t.Fatalf("loopback without TLS: %v", err)
	}
}

func TestCoordinatorTLSListenHandshakeAndPlainHTTPRejected(t *testing.T) {
	host := pickNonLoopbackIPv4(t)

	dir := t.TempDir()
	certPath, keyPath := writeTestCertKey(t, dir)
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("could not load test certificate")
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// Use port 0 so the OS assigns free ports for both the TLS and loopback
	// listeners, eliminating the race between grabbing a port and binding it.
	servers, err := startCoordinatorServers(handler, net.JoinHostPort(host, "0"), certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		servers.shutdown(ctx)
	})
	servers.start()

	tlsAddr := servers.tlsAddr()
	tlsConn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", tlsAddr, &tls.Config{
		RootCAs: roots, ServerName: testCertificateName, MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("TLS handshake with %s: %v", tlsAddr, err)
	}
	tlsConn.Close()

	plain, err := net.DialTimeout("tcp", tlsAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if err := plain.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Write([]byte("GET /healthz HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	rejection, err := http.ReadResponse(bufio.NewReader(plain), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("reading plain HTTP rejection from TLS listener: %v", err)
	}
	defer rejection.Body.Close()
	if rejection.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain HTTP on TLS listener returned %s, want 400 Bad Request", rejection.Status)
	}

	loopback := "http://" + servers.loopbackAddr() + "/healthz"
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(loopback)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback http status = %d", resp.StatusCode)
	}
}

func TestProbeIPv4CandidateUsable(t *testing.T) {
	ok, reason := probeIPv4Candidate("127.0.0.1")
	if !ok {
		t.Fatalf("expected 127.0.0.1 to be usable, got: %s", reason)
	}
}

func TestProbeIPv4CandidateRejectsUnspecifiedAddress(t *testing.T) {
	if ok, reason := probeIPv4Candidate("0.0.0.0"); ok || reason == "" {
		t.Fatalf("expected wildcard to be rejected with a reason, got (%t, %q)", ok, reason)
	}
}

// pickFromCandidates is the pure selection logic extracted from
// pickNonLoopbackIPv4 for unit testing. It iterates candidates in order,
// probes each with probe, and returns the first that passes. It returns
// ("", failures) when none pass.
func pickFromCandidates(candidates []string, probe func(string) (bool, string)) (string, []string) {
	var failures []string
	for _, ip := range candidates {
		ok, reason := probe(ip)
		if ok {
			return ip, nil
		}
		failures = append(failures, fmt.Sprintf("%s: %s", ip, reason))
	}
	return "", failures
}

func TestPickFromCandidatesSkipsUnusableFirst(t *testing.T) {
	candidates := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	var calls []string
	probe := func(ip string) (bool, string) {
		calls = append(calls, ip)
		if ip == candidates[0] {
			return false, "server read: EOF"
		}
		return true, ""
	}
	got, failures := pickFromCandidates(candidates, probe)
	if got != candidates[1] {
		t.Fatalf("expected %s, got %q", candidates[1], got)
	}
	if len(failures) != 0 {
		t.Fatalf("expected no failures slice when a candidate is chosen, got %v", failures)
	}
	if !slices.Equal(calls, candidates[:2]) {
		t.Fatalf("expected probes %v, got %v", candidates[:2], calls)
	}
}

func TestPickFromCandidatesAllUnusable(t *testing.T) {
	probe := func(ip string) (bool, string) {
		return false, "server read: deadline exceeded"
	}
	got, failures := pickFromCandidates([]string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, probe)
	if got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
	wantFailures := []string{
		"10.0.0.1: server read: deadline exceeded",
		"10.0.0.2: server read: deadline exceeded",
		"10.0.0.3: server read: deadline exceeded",
	}
	if !slices.Equal(failures, wantFailures) {
		t.Fatalf("expected failures %q, got %q", wantFailures, failures)
	}
}

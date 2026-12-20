package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestHTTPServerReapsIdleAndSlowHeaderConnections(t *testing.T) {
	srv := newHTTPServer(http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadHeaderTimeout > 30*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want a bounded value", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout <= 0 || srv.IdleTimeout > 5*time.Minute {
		t.Fatalf("IdleTimeout = %v, want a bounded value", srv.IdleTimeout)
	}
}

func TestHTTPServerNegotiatesHTTP2OverTLSListener(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	defer func() { _ = tlsLn.Close() }()

	srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "h2-ok")
	}))
	go func() { _ = srv.Serve(tlsLn) }()
	defer func() { _ = srv.Close() }()

	var protocols http.Protocols
	protocols.SetHTTP2(true)
	client := &http.Client{
		Transport: &http.Transport{
			Protocols:       &protocols,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: 5 * time.Second,
	}
	resp, err := client.Get("https://" + rawLn.Addr().String() + "/ping")
	if err != nil {
		t.Fatalf("HTTP/2 GET failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ProtoMajor != 2 {
		t.Fatalf("ProtoMajor = %d, want 2 (proto=%s)", resp.ProtoMajor, resp.Proto)
	}
}

func TestResolveTsnetLocalListenAddr(t *testing.T) {
	if addr, explicit, err := resolveTsnetLocalListenAddr("", "127.0.0.1:8787"); err != nil || explicit || addr != "127.0.0.1:8787" {
		t.Fatalf("default loopback cfg: got (%q, %v, %v)", addr, explicit, err)
	}
	if addr, explicit, err := resolveTsnetLocalListenAddr("", "[::1]:8787"); err != nil || explicit || addr != "[::1]:8787" {
		t.Fatalf("ipv6 loopback cfg: got (%q, %v, %v)", addr, explicit, err)
	}
	if addr, explicit, err := resolveTsnetLocalListenAddr("", "0.0.0.0:8787"); err != nil || explicit || addr != "" {
		t.Fatalf("non-loopback cfg should be ignored silently: got (%q, %v, %v)", addr, explicit, err)
	}
	if addr, explicit, err := resolveTsnetLocalListenAddr("127.0.0.1:9001", "127.0.0.1:8787"); err != nil || !explicit || addr != "127.0.0.1:9001" {
		t.Fatalf("explicit loopback flag: got (%q, %v, %v)", addr, explicit, err)
	}
	if _, _, err := resolveTsnetLocalListenAddr("0.0.0.0:8787", ""); err == nil {
		t.Fatal("explicit non-loopback --listen alongside --tsnet must fail")
	}
	if _, _, err := resolveTsnetLocalListenAddr("localhost:8787", ""); err == nil {
		t.Fatal("hostname --listen alongside --tsnet must fail (IP literal required)")
	}
}

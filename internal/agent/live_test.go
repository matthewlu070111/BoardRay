package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveStatsAndFallback(t *testing.T) {
	binary := os.Getenv("BOARDRAY_TEST_XRAY")
	if binary == "" {
		t.Skip("set BOARDRAY_TEST_XRAY for runtime checks")
	}
	listen := func() *net.TCPListener {
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	one, two, api, proxy := listen(), listen(), listen(), listen()
	dir := t.TempDir()
	cert, key := writeTestCertificate(t, dir, "tls.example.com")
	pool := x509.NewCertPool()
	pem, err := os.ReadFile(cert)
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		t.Fatal("certificate")
	}
	cfg := RuntimeConfig{XrayBinary: binary, StatsAddress: api.Addr().String()}
	data, err := renderXray([]InboundSpec{{Source: "boardless", ID: "live", Listen: "127.0.0.1", Port: proxy.Addr().(*net.TCPAddr).Port, Security: "tls", ServerName: "tls.example.com", Certificate: cert, PrivateKey: key, Clients: []ClientSpec{{UUID: testUUID, Email: boardLessStatsID("test")}}}}, cfg.StatsAddress, one.Addr().String(), two.Addr().String(), true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := atomicWrite(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	api.Close()
	proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "run", "-config", path)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	if err := newXrayManager(cfg).probeSpecs(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := collectStats(ctx, cfg, runCommand); err != nil {
		t.Fatal(err)
	}
	for proto, listener := range map[string]*net.TCPListener{"http/1.1": one, "h2": two} {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", proxy.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "tls.example.com", NextProtos: []string{proto}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if c.ConnectionState().NegotiatedProtocol != proto {
			t.Fatalf("ALPN %s", proto)
		}
		payload := "GET / HTTP/1.1\r\nHost: tls.example.com\r\n\r\n"
		if proto == "h2" {
			payload = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
		}
		if _, err := c.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		listener.SetDeadline(time.Now().Add(3 * time.Second))
		up, err := listener.Accept()
		if err != nil {
			t.Fatalf("%s: %v", proto, err)
		}
		defer up.Close()
		up.SetReadDeadline(time.Now().Add(2 * time.Second))
		r := bufio.NewReader(up)
		header, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(header, "PROXY TCP4 127.0.0.1 ") {
			t.Fatalf("header %q %v", header, err)
		}
		line, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(payload, line) {
			t.Fatalf("%s payload", proto)
		}
	}
}

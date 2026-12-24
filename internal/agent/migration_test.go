package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestIdentifiedSocketAndTokenReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/ws" || r.Header.Get("Authorization") != "Bearer retained" {
			t.Error("unexpected request")
			w.WriteHeader(403)
			return
		}
		for key, want := range map[string]string{"Implementation": implementation, "Version": Version, "API": "1", "Capabilities": capabilities} {
			if r.Header.Get("X-VPS-Panel-Agent-"+key) != want {
				t.Errorf("wrong %s", key)
			}
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		for _, s := range []string{`{"type":"future"}`, `{"type":"config_changed","version":2}`, `{}`} {
			if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
				return
			}
		}
		<-ctx.Done()
	}))
	defer server.Close()
	defer cancel()
	v := &vpsPanelClient{version: Version, client: server.Client(), config: &VPSPanelConfig{PanelURL: server.URL, AgentToken: "retained", AgentID: 1, ServerID: 2, AnnouncedVersion: "legacy"}}
	if err := v.register(ctx); err != nil {
		t.Fatal(err)
	}
	changed := make(chan struct{}, 1)
	err := connectVPSWebSocket(ctx, v, changed)
	if err == nil || !strings.Contains(err.Error(), "invalid vps-panel") || len(changed) != 1 {
		t.Fatalf("socket: %v, notifications %d", err, len(changed))
	}
}

func TestDesiredSafety(t *testing.T) {
	var state persistentState
	if !state.acceptVersion(12) || state.acceptVersion(11) || !state.acceptVersion(12) {
		t.Fatal("version regression")
	}
	for _, raw := range []string{`{}`, `{"xray":{"enabled":true}}`, `{"decommission":true,"xray":{"enabled":false}}`, `{"xray":{"enabled":true,"purge":true,"proxies":[]}}`} {
		var d VPSDesiredState
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		if _, err := vpsInbounds(&d); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	var d VPSDesiredState
	if err := json.Unmarshal([]byte(`{"component_results":true,"block_china_inbound":true,"realm":{"purge":true},"xray":{"enabled":false,"purge":true}}`), &d); err != nil {
		t.Fatal(err)
	}
	specs, err := vpsInbounds(&d)
	merged, err := mergeInbounds(&InboundSpec{Source: "boardless", Port: 443}, specs, err)
	if err != nil || len(merged) != 1 || merged[0].Source != "boardless" || d.unsupported() == nil {
		t.Fatal("unsafe purge")
	}
	for _, key := range []string{"xray", "realm", "china_firewall", "firewall_environment"} {
		if d.results(nil)[key] != "unsupported" {
			t.Error(key)
		}
	}
	p := VPSDesiredProxy{ID: 1, Protocol: "vless", Listen: "::", Port: 443, Security: "tls", TLS: &VPSDesiredTLS{Mode: "acme"}, ServerName: "example.org", Transport: "tcp", ServerFlow: "xtls-rprx-vision"}
	in, err := vpsInbound(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := mergeInbounds(&merged[0], []InboundSpec{in}, nil); err == nil || len(got) != 1 {
		t.Fatal("wildcard collision")
	}
}

func TestAccountingMigrationAndLostResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	key := "vp-client-3"
	snap := &BoardLessSnapshot{}
	snap.Node.ID = "node"
	s := persistentState{Counters: map[string]Counter{key: {Uplink: 10}}, VPSDesired: &VPSDesiredState{}}
	s.VPSDesired.Xray.Proxies = []VPSDesiredProxy{{Clients: []VPSDesiredClient{{ID: 3, StatsID: key}}}}
	for _, generation := range []string{"old", "new", "new", "rollback"} {
		s.record(generation, map[string]Counter{key: {Uplink: 15}, boardLessStatsID("u"): {Uplink: 4}}, snap, time.Now())
	}
	if len(s.Pending) != 3 || s.Totals[key].Uplink != 35 || len(s.Totals) != 1 {
		t.Fatal("generation accounting")
	}
	var sent []int64
	a := runtimeAgent{state: s, config: Config{Runtime: RuntimeConfig{StatePath: path}}, vps: &vpsPanelClient{config: &VPSPanelConfig{PanelURL: "https://example.org"}, client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var b struct {
			Clients []struct {
				Up int64 `json:"uplink_bytes"`
			}
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || len(b.Clients) != 1 {
			t.Fatal("bad batch")
		}
		sent = append(sent, b.Clients[0].Up)
		if len(sent) == 2 {
			return nil, errors.New("lost response")
		}
		return response(204, ""), nil
	})}}}
	if a.uploadVPS(context.Background()) == nil {
		t.Fatal("expected lost response")
	}
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	a.state = loaded
	if err := a.uploadVPS(context.Background()); err != nil || !reflect.DeepEqual(sent, []int64{0, 35, 35}) || loaded.Pending[0].ReportID != s.Pending[0].ReportID {
		t.Fatalf("%v %v", err, sent)
	}
}

func TestInterruptedRuntimeRecoveryAndIdempotence(t *testing.T) {
	cfg := RuntimeConfig{XrayConfig: filepath.Join(t.TempDir(), "config.json"), StatsAddress: "127.0.0.1:10085"}
	m := newXrayManager(cfg)
	restarts, samples := 0, 0
	m.beforeRestart = func(context.Context) error { samples++; return nil }
	m.probe = func(context.Context, string) error { return nil }
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && args[0] == "restart" {
			restarts++
		}
		return []byte(`{"stat":[]}`), nil
	}
	old, err := renderXray(nil, cfg.StatsAddress, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(cfg.XrayConfig+".rollback", old, 0600); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(cfg.XrayConfig, []byte("interrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := m.apply(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(cfg.XrayConfig + ".rollback"); !os.IsNotExist(err) || restarts != 1 || samples != 1 {
		t.Fatal("repeated activation")
	}
}

func TestProtobufZeroCounter(t *testing.T) {
	got, err := parseStats([]byte(`{"stat":[{"name":"user>>>vp-client-1>>>traffic>>>uplink","value":79},{"name":"user>>>vp-client-1>>>traffic>>>downlink"}]}`))
	if err != nil || got["vp-client-1"] != (Counter{Uplink: 79}) {
		t.Fatalf("%v %v", got, err)
	}
}

func TestHandshakeRejectionRetainsCredentials(t *testing.T) {
	for _, status := range []int{400, 401, 403, 409} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "private-response", status)
		}))
		cfg := &VPSPanelConfig{PanelURL: server.URL, AgentToken: "retain-secret", ServerID: 2, AgentID: 3}
		client := &vpsPanelClient{version: Version, config: cfg, client: server.Client()}
		err := connectVPSWebSocket(context.Background(), client, make(chan struct{}, 1))
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "rejected") || strings.Contains(err.Error(), "private-response") || strings.Contains(err.Error(), cfg.AgentToken) || cfg.AgentToken != "retain-secret" || cfg.AgentID != 3 || cfg.ServerID != 2 {
			t.Errorf("unsafe rejection for %d", status)
		}
	}
}

func TestReleaseMetadata(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var m struct {
		BackendID     string
		Version       string
		SchemaVersion int
		Install       struct{ Script, UninstallScript, SHA256 string }
	}
	if err := json.Unmarshal([]byte(read("boardless-backend.json")), &m); err != nil {
		t.Fatal(err)
	}
	if m.Version != Version || m.SchemaVersion != 1 || m.BackendID != implementation || m.Install.Script != "scripts/install.sh" || m.Install.UninstallScript != "scripts/uninstall.sh" {
		t.Fatal("recognition contract")
	}
	script, doc := read(m.Install.Script), read("README.md")
	if !strings.Contains(script, `DEFAULT_AGENT_VERSION="`+Version+`"`) || !strings.Contains(doc, m.Install.SHA256+"  /tmp/boardray-install.sh") || !strings.Contains(doc, PanelRelease) {
		t.Fatal("release metadata mismatch")
	}
	for _, path := range []string{m.Install.Script, m.Install.UninstallScript} {
		if !strings.Contains(doc, "/BoardRay/"+Version+"/"+path) {
			t.Errorf("missing versioned link %s", path)
		}
	}
}

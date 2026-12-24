package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

type vpsPanelClient struct {
	version string
	config  *VPSPanelConfig
	client  *http.Client
}

func (v *vpsPanelClient) register(ctx context.Context) error {
	if v.config.AgentToken != "" {
		return nil
	}
	var response struct {
		AgentID    int64  `json:"agent_id"`
		ServerID   int64  `json:"server_id"`
		AgentToken string `json:"agent_token"`
	}
	err := jsonRequest(ctx, v.client, http.MethodPost, strings.TrimRight(v.config.PanelURL, "/")+"/api/agent/register", "",
		map[string]any{"enrollment_token": v.config.EnrollmentToken, "agent_version": v.version, "agent_implementation": implementation, "agent_api_version": apiVersion, "agent_capabilities": strings.Split(capabilities, ","), "existing_config": false},
		&response, http.StatusCreated)
	if err != nil {
		return err
	}
	if response.AgentID <= 0 || response.ServerID <= 0 || response.AgentToken == "" {
		return errors.New("vps-panel returned invalid registration data")
	}
	v.config.AgentID, v.config.ServerID, v.config.AgentToken = response.AgentID, response.ServerID, response.AgentToken
	v.config.EnrollmentToken = ""
	return nil
}

func (v *vpsPanelClient) fetch(ctx context.Context) (VPSDesiredState, error) {
	var value VPSDesiredState
	err := jsonRequest(ctx, v.client, http.MethodGet, strings.TrimRight(v.config.PanelURL, "/")+"/api/agent/config", v.config.AgentToken, nil, &value, http.StatusOK)
	if err == nil && value.Version <= 0 {
		err = errors.New("vps-panel returned invalid desired state version")
	}
	return value, err
}

func (v *vpsPanelClient) reportConfig(ctx context.Context, state *VPSDesiredState, applyErr error) error {
	body := map[string]any{"version": state.Version}
	if state.Components {
		body["components"] = state.results(applyErr)
	}
	localErr := applyErr
	applyErr = errors.Join(applyErr, state.unsupported())
	status, message := "success", ""
	if applyErr != nil {
		status, message = "failed", "unsupported desired state or local activation failure"
		if localErr == nil && state.Realm.Purge && !state.Realm.Enabled {
			message = "managed Realm purge unsupported; see component results"
		}
	}
	body["status"], body["message"] = status, message
	return jsonRequest(ctx, v.client, http.MethodPost, strings.TrimRight(v.config.PanelURL, "/")+"/api/agent/config/result", v.config.AgentToken, body, nil, http.StatusNoContent)
}

func (v *vpsPanelClient) reportUpgradeUnsupported(ctx context.Context, version string) error {
	return jsonRequest(ctx, v.client, http.MethodPost, strings.TrimRight(v.config.PanelURL, "/")+"/api/agent/upgrade/result", v.config.AgentToken,
		map[string]any{"version": version, "status": "failed", "message": "automatic upgrade is not supported by BoardRay"}, nil, http.StatusNoContent)
}

func (v *vpsPanelClient) reportTraffic(ctx context.Context, counters map[string]Counter) error {
	clients := make([]map[string]any, 0)
	for id, value := range counters {
		if !strings.HasPrefix(id, "vp-client-") {
			continue
		}
		clientID, err := strconv.ParseInt(strings.TrimPrefix(id, "vp-client-"), 10, 64)
		if err != nil || clientID <= 0 {
			continue
		}
		clients = append(clients, map[string]any{"client_id": clientID, "uplink_bytes": value.Uplink, "downlink_bytes": value.Downlink})
	}
	if len(clients) == 0 {
		return nil
	}
	return v.uploadCounters(ctx, clients)
}

func (v *vpsPanelClient) uploadCounters(ctx context.Context, clients []map[string]any) error {
	err := jsonRequest(ctx, v.client, http.MethodPost, strings.TrimRight(v.config.PanelURL, "/")+"/api/agent/traffic", v.config.AgentToken,
		map[string]any{"clients": clients}, nil, http.StatusNoContent)
	// Panel rejects an entire batch containing a deleted client.
	var status *statusError
	if len(clients) > 1 && errors.As(err, &status) && status.Status == 400 && ctx.Err() == nil {
		mid := len(clients) / 2
		return errors.Join(v.uploadCounters(ctx, clients[:mid]), v.uploadCounters(ctx, clients[mid:]))
	}
	return err
}

func vpsInbounds(state *VPSDesiredState) ([]InboundSpec, error) {
	if state == nil {
		return nil, nil
	}
	var validationErrors []error
	if state.Decommission || state.Xray.Enabled == nil || state.Xray.Purge && *state.Xray.Enabled || *state.Xray.Enabled && state.Xray.Proxies == nil {
		return nil, errors.New("incomplete or unsafe Xray desired state")
	}
	if !*state.Xray.Enabled && len(state.Xray.Proxies) != 0 {
		validationErrors = append(validationErrors, errors.New("disabled Xray contains proxies"))
	}
	if !*state.Xray.Enabled {
		return nil, errors.Join(validationErrors...)
	}
	values := make([]InboundSpec, 0, len(state.Xray.Proxies))
	ids := map[int64]bool{}
	clients := map[string]bool{}
	for _, proxy := range state.Xray.Proxies {
		if ids[proxy.ID] {
			return nil, errors.New("duplicate proxy ID")
		}
		ids[proxy.ID] = true
		for _, client := range proxy.Clients {
			if clients[client.StatsID] {
				return nil, errors.New("duplicate traffic identity")
			}
			clients[client.StatsID] = true
		}
		value, err := vpsInbound(proxy)
		if err != nil {
			validationErrors = append(validationErrors, fmt.Errorf("proxy %d: %w", proxy.ID, err))
			continue
		}
		values = append(values, value)
	}
	return values, errors.Join(validationErrors...)
}

func vpsInbound(proxy VPSDesiredProxy) (InboundSpec, error) {
	if proxy.ID <= 0 || proxy.Protocol != "vless" || (proxy.Transport != "tcp" && proxy.Transport != "raw") || proxy.ServerFlow != "xtls-rprx-vision" || proxy.Port < 1 || proxy.Port > 65535 || (proxy.Listen != "0.0.0.0" && proxy.Listen != "::") || !validDomain(proxy.ServerName) {
		return InboundSpec{}, errors.New("unsupported VLESS configuration")
	}
	value := InboundSpec{Source: "vps-panel", ID: strconv.FormatInt(proxy.ID, 10), Listen: proxy.Listen, Port: proxy.Port, Security: proxy.Security, ServerName: proxy.ServerName}
	switch proxy.Security {
	case "tls":
		if proxy.TLS == nil || proxy.Reality != nil || proxy.TLS.Mode != "acme" {
			return InboundSpec{}, errors.New("only ACME TLS is supported")
		}
	case "reality":
		if proxy.Reality == nil || proxy.TLS != nil || proxy.Reality.Target == "" || proxy.Reality.PrivateKey == "" || proxy.Reality.ShortID == "" {
			return InboundSpec{}, errors.New("invalid REALITY configuration")
		}
		if !validRealityTarget(proxy.Reality.Target) || !validShortID(proxy.Reality.ShortID) {
			return InboundSpec{}, errors.New("invalid REALITY target or short ID")
		}
		if _, err := realityPublicKey(proxy.Reality.PrivateKey); err != nil {
			return InboundSpec{}, errors.New("invalid REALITY private key")
		}
		value.RealityTarget, value.PrivateKey, value.ShortID = proxy.Reality.Target, proxy.Reality.PrivateKey, proxy.Reality.ShortID
	default:
		return InboundSpec{}, errors.New("security must be tls or reality")
	}
	seen := map[string]bool{}
	for _, client := range proxy.Clients {
		if seen[client.StatsID] || seen[strings.ToLower(client.UUID)] {
			return InboundSpec{}, errors.New("duplicate client")
		}
		seen[client.StatsID], seen[strings.ToLower(client.UUID)] = true, true
		if client.ID <= 0 || client.StatsID != "vp-client-"+strconv.FormatInt(client.ID, 10) || !validUUID(client.UUID) {
			return InboundSpec{}, errors.New("invalid client")
		}
		value.Clients = append(value.Clients, ClientSpec{UUID: client.UUID, Email: client.StatsID})
	}
	return value, nil
}

func (s *VPSDesiredState) unsupported() error {
	if s.Decommission || s.Block || s.Realm.Enabled || s.Realm.Purge || len(s.Realm.Relays) > 0 || s.Xray.Purge || s.Xray.Preference != "" && s.Xray.Preference != "auto" || len(s.Singbox) > 0 || len(s.Migrations)+len(s.Inactive) > 0 {
		return errors.New("unsupported lifecycle, firewall, outbound preference or runtime")
	}
	return nil
}

func (s *VPSDesiredState) results(err error) map[string]string {
	m := map[string]string{"xray": "success", "realm": "success", "china_firewall": "unknown", "firewall_environment": "unsupported"}
	if err != nil {
		m["xray"] = "failed"
	}
	if s.Xray.Purge || s.Decommission || s.Xray.Preference != "" && s.Xray.Preference != "auto" {
		m["xray"] = "unsupported"
	}
	if s.Realm.Enabled || s.Realm.Purge || len(s.Realm.Relays) > 0 || s.Decommission {
		m["realm"] = "unsupported"
	}
	if s.Block {
		m["china_firewall"] = "unsupported"
	}
	if len(s.Singbox) > 0 {
		m["singbox"] = "unsupported"
	}
	return m
}

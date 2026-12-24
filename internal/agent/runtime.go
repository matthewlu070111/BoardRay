package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type runtimeAgent struct {
	configPath          string
	config              Config
	state               persistentState
	version             string
	http                *http.Client
	boardless           *boardLessClient
	vps                 *vpsPanelClient
	xray                *xrayManager
	mu                  sync.Mutex
	changed             chan struct{}
	connected           bool
	persistRegistration bool
}

func Run(ctx context.Context, configPath, version string) error {
	config, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(configPath, 0o600); err != nil {
		return fmt.Errorf("secure config: %w", err)
	}
	state, err := loadState(config.Runtime.StatePath)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	value := &runtimeAgent{
		configPath: configPath, config: config, state: state, version: version,
		http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: rejectRedirect}, xray: newXrayManager(config.Runtime),
	}
	if config.BoardLess != nil && config.Mode != "vps-panel" {
		value.boardless = &boardLessClient{config: config.BoardLess, client: value.http, version: version}
	}
	if config.VPSPanel != nil && config.Mode != "boardless" {
		value.vps = &vpsPanelClient{config: config.VPSPanel, client: value.http, version: version}
	}
	fallbackErr := make(chan error, 1)
	if !config.Runtime.FallbackProxyProtocol {
		go func() { fallbackErr <- serveFallback(ctx, config.Runtime.FallbackAddress) }()
	}
	configChanged := make(chan struct{}, 1)
	value.changed = configChanged
	if err := value.sync(ctx); err != nil {
		log.Printf("initial synchronization failed: %v", err)
	}
	if err := value.traffic(ctx); err != nil {
		log.Printf("initial traffic report failed: %v", err)
	}
	syncTicker := time.NewTicker(30 * time.Second)
	trafficTicker := time.NewTicker(15 * time.Second)
	renewTicker := time.NewTicker(12 * time.Hour)
	defer syncTicker.Stop()
	defer trafficTicker.Stop()
	defer renewTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fallbackErr:
			return fmt.Errorf("fallback server: %w", err)
		case <-configChanged:
			if err := value.sync(ctx); err != nil {
				log.Printf("configuration synchronization failed: %v", err)
			}
		case <-syncTicker.C:
			if err := value.sync(ctx); err != nil {
				log.Printf("configuration synchronization failed: %v", err)
			}
		case <-renewTicker.C:
			if err := value.sync(ctx); err != nil {
				log.Printf("certificate renewal check failed: %v", err)
			}
		case <-trafficTicker.C:
			if err := value.traffic(ctx); err != nil {
				log.Printf("traffic report failed: %v", err)
			}
		}
	}
}

func (a *runtimeAgent) sync(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	previous := a.state.BoardLessSnapshot
	now := time.Now().UTC()
	var operationErrors []error
	if a.boardless != nil {
		requestContext, cancel := context.WithTimeout(ctx, 15*time.Second)
		snapshot, err := a.boardless.fetch(requestContext)
		cancel()
		if err == nil {
			a.state.BoardLessSnapshot, a.state.BoardLessFetched = &snapshot, now
		} else if isUnauthorized(err) {
			a.state.BoardLessSnapshot = nil
			a.state.BoardLessFetched = time.Time{}
			operationErrors = append(operationErrors, errors.New("BoardLess authentication rejected; access revoked"))
		} else {
			operationErrors = append(operationErrors, fmt.Errorf("fetch BoardLess snapshot: %w", err))
			grace := time.Duration(a.config.Runtime.StaleGraceSeconds) * time.Second
			if a.state.BoardLessFetched.IsZero() || now.Sub(a.state.BoardLessFetched) > grace {
				a.state.BoardLessSnapshot = nil
			}
		}
		heartbeatContext, cancelHeartbeat := context.WithTimeout(ctx, 10*time.Second)
		if err := a.boardless.heartbeat(heartbeatContext); err != nil {
			operationErrors = append(operationErrors, fmt.Errorf("BoardLess heartbeat: %w", err))
		}
		cancelHeartbeat()
	}
	var desired *VPSDesiredState
	if a.vps != nil {
		if !a.connected {
			if a.vps.config.AgentToken == "" {
				a.persistRegistration = true
			}
			if err := a.vps.register(ctx); err != nil {
				operationErrors = append(operationErrors, err)
			} else {
				if a.persistRegistration {
					if err := saveConfig(a.configPath, a.config); err != nil {
						return err
					}
					a.persistRegistration = false
				}
				a.connected = true
				go runVPSWebSocket(ctx, a.vps, a.changed)
			}
		}
		if a.connected {
			d, err := a.vps.fetch(ctx)
			if err != nil {
				operationErrors = append(operationErrors, err)
			} else if a.state.acceptVersion(d.Version) {
				desired = &d
			}
		}
	}
	var boardlessSpec *InboundSpec
	if a.boardless != nil {
		value, enabled, err := boardLessInbound(a.state.BoardLessSnapshot, a.config.BoardLess, now)
		if err != nil {
			operationErrors = append(operationErrors, err)
		} else if enabled {
			boardlessSpec = &value
		}
		if boardlessSpec == nil && a.config.Runtime.FallbackAlwaysOn {
			if value, enabled := boardLessFallbackInbound(a.config.BoardLess); enabled {
				boardlessSpec = &value
			}
		}
	}
	var vpsSpecs []InboundSpec
	var validation error
	if a.vps != nil {
		vpsSpecs, _ = vpsInbounds(a.state.VPSDesired)
		if desired != nil {
			var candidate []InboundSpec
			candidate, validation = vpsInbounds(desired)
			if validation == nil {
				vpsSpecs = candidate
			}
		}
	}
	specs, compatibilityErr := mergeInbounds(boardlessSpec, vpsSpecs, validation)
	a.xray.beforeRestart = func(ctx context.Context) error { return a.capture(ctx, previous) }
	applyContext, cancelApply := context.WithTimeout(ctx, 8*time.Minute)
	hash, applyErr := a.xray.apply(applyContext, specs)
	cancelApply()
	if applyErr == nil {
		a.state.AppliedHash = hash
		if desired != nil && validation == nil {
			a.state.VPSDesired = desired
		}
	}
	result := errors.Join(compatibilityErr, applyErr)
	if desired != nil && (desired.Version != a.state.VPSReportedVersion || result != nil || desired.Components && !a.state.ComponentReceipt) {
		if err := saveState(a.config.Runtime.StatePath, a.state); err != nil {
			return err
		}
		if err := a.vps.reportConfig(ctx, desired, result); err != nil {
			operationErrors = append(operationErrors, err)
		} else {
			a.state.ComponentReceipt = desired.Components
			if result == nil {
				a.state.VPSReportedVersion = desired.Version
			} else {
				a.state.VPSReportedVersion = 0
			}
		}
	}
	if applyErr != nil {
		operationErrors = append(operationErrors, applyErr)
	}
	if compatibilityErr != nil {
		operationErrors = append(operationErrors, compatibilityErr)
	}
	if err := saveState(a.config.Runtime.StatePath, a.state); err != nil {
		operationErrors = append(operationErrors, fmt.Errorf("save state: %w", err))
	}
	return errors.Join(operationErrors...)
}

func (a *runtimeAgent) traffic(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	sampleErr := a.capture(ctx, a.state.BoardLessSnapshot)
	if sampleErr != nil {
		if err := saveState(a.config.Runtime.StatePath, a.state); err != nil {
			return errors.Join(sampleErr, err)
		}
	}
	var vpsErr error
	if a.vps != nil && a.connected {
		upload, cancel := context.WithTimeout(ctx, 15*time.Second)
		vpsErr = a.uploadVPS(upload)
		cancel()
	}
	if a.boardless != nil {
		for n := 0; n < 10 && len(a.state.Pending) > 0; n++ {
			if err := a.boardless.upload(ctx, a.state.Pending[0]); err != nil {
				return errors.Join(err, vpsErr)
			}
			a.state.Pending = a.state.Pending[1:]
			if err := saveState(a.config.Runtime.StatePath, a.state); err != nil {
				return err
			}
		}
	}
	return errors.Join(sampleErr, vpsErr)
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (s *persistentState) acceptVersion(v int64) bool {
	high := max(s.VPSHighWater, s.VPSReportedVersion)
	if s.VPSDesired != nil {
		high = max(high, s.VPSDesired.Version)
	}
	if v < high || v <= 0 {
		return false
	}
	s.VPSHighWater = v
	return true
}

// The service InvocationID changes even if the new process has already
// exceeded the previous byte count when the next sample arrives.
func (a *runtimeAgent) capture(ctx context.Context, snapshot *BoardLessSnapshot) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg := a.config.Runtime
	generation := func() string {
		b, err := a.xray.run(ctx, "systemctl", "show", "--property=InvocationID", "--value", cfg.XrayService)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	id := generation()
	if id == "" {
		return errors.New("cannot identify Xray generation")
	}
	counters, err := collectStats(ctx, cfg, a.xray.run)
	if err != nil {
		return err
	}
	if id != generation() {
		return errors.New("Xray changed during sample")
	}
	a.state.record(id, counters, snapshot, time.Now().UTC())
	return saveState(cfg.StatePath, a.state)
}

func (s *persistentState) record(id string, counters map[string]Counter, snapshot *BoardLessSnapshot, now time.Time) {
	if s.Totals == nil {
		s.Totals = map[string]Counter{}
	}
	if s.Generation != "" && s.Generation != id || s.Counters == nil {
		s.Counters = map[string]Counter{}
	}
	s.Generation = id
	deltas := counterDeltas(s, counters)
	updateBoardLessUsage(s, snapshot, deltas, now)
	for key, d := range countersWithPrefix(deltas, "vp-client-") {
		t := s.Totals[key]
		s.Totals[key] = Counter{t.Uplink + d.Uplink, t.Downlink + d.Downlink}
	}
}

// Checkpoint runs only under the installer lock with the agent stopped.
func Checkpoint(ctx context.Context, path string) error {
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	state, err := loadState(cfg.Runtime.StatePath)
	if err != nil {
		return err
	}
	a := runtimeAgent{config: cfg, state: state, xray: newXrayManager(cfg.Runtime)}
	return a.capture(ctx, state.BoardLessSnapshot)
}

// Panel treats the first sample as a baseline. Persist acknowledgement before
// sending nonzero totals so a lost response can never cause a later zero reset.
func (a *runtimeAgent) uploadVPS(ctx context.Context) error {
	if a.state.Baselines == nil {
		a.state.Baselines = map[string]bool{}
	}
	missing := map[string]Counter{}
	active := map[string]Counter{}
	if a.state.VPSDesired != nil {
		for _, p := range a.state.VPSDesired.Xray.Proxies {
			for _, c := range p.Clients {
				active[c.StatsID] = a.state.Totals[c.StatsID]
			}
		}
	}
	for key := range active {
		if !a.state.Baselines[key] {
			missing[key] = Counter{}
		}
	}
	if len(missing) > 0 {
		if err := a.vps.reportTraffic(ctx, missing); err != nil {
			return err
		}
		for k := range missing {
			a.state.Baselines[k] = true
		}
		if err := saveState(a.config.Runtime.StatePath, a.state); err != nil {
			for k := range missing {
				delete(a.state.Baselines, k)
			}
			return err
		}
	}
	if a.state.Delivered == nil {
		a.state.Delivered = map[string]Counter{}
	}
	if err := a.vps.reportTraffic(ctx, active); err != nil {
		return err
	}
	for key, value := range active {
		a.state.Delivered[key] = value
	}
	// Try final usage separately. A deleted client yields HTTP 400 for the
	// entire batch, so it must never prevent uploads for remaining clients.
	for key, total := range a.state.Totals {
		if _, ok := active[key]; ok || a.state.Delivered[key] == total || !a.state.Baselines[key] {
			continue
		}
		err := a.vps.reportTraffic(ctx, map[string]Counter{key: total})
		var status *statusError
		if err != nil && (!errors.As(err, &status) || status.Status != http.StatusBadRequest) {
			return err
		}
		if err != nil {
			log.Print("Panel no longer accepts final traffic for a removed client")
		}
		a.state.Delivered[key] = total
	}
	return saveState(a.config.Runtime.StatePath, a.state)
}

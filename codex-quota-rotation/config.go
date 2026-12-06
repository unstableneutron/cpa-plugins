package main

import (
	"errors"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
	"gopkg.in/yaml.v3"
)

const (
	credentialsPath   = "/v8/management/credentials"
	managementKeyEnv  = "CPA_QUOTA_ROTATION_MANAGEMENT_KEY"
	defaultReservePct = 5.0
)

type observerConfig struct {
	SolUltrafastIDs map[string]bool
	Endpoint        *url.URL
	PollInterval    time.Duration
	Policy          quotarotation.Config
	Active          bool
	HardFloorPct    *float64
}

func parseConfig(raw []byte) (observerConfig, error) {
	var input struct {
		SolUltrafastIDs    []string                      `yaml:"sol_ultrafast_ids"`
		Enabled            bool                          `yaml:"enabled"`
		Observe            bool                          `yaml:"observe"`
		Active             bool                          `yaml:"active"`
		SchedulerExclusive bool                          `yaml:"scheduler_exclusive"`
		ManagementURL      string                        `yaml:"management_url"`
		PollInterval       *time.Duration                `yaml:"poll_interval"`
		MaxAge             *time.Duration                `yaml:"max_age"`
		DefaultReservePct  *float64                      `yaml:"default_reserve_pct"`
		HardFloorPct       *float64                      `yaml:"hard_floor_pct"`
		AccountReservePct  map[string]float64            `yaml:"account_reserve_pct"`
		WindowReservePct   map[string]map[string]float64 `yaml:"window_reserve_pct"`
	}
	if err := yaml.Unmarshal(raw, &input); err != nil {
		return observerConfig{}, errors.New("invalid observer YAML or field type")
	}
	if !input.Enabled {
		return observerConfig{}, nil
	}
	var ultra map[string]bool
	if input.SolUltrafastIDs != nil {
		if !input.Active || len(input.SolUltrafastIDs) == 0 {
			return observerConfig{}, errors.New("sol_ultrafast_ids requires active mode and at least one credential ID")
		}
		ultra = make(map[string]bool, len(input.SolUltrafastIDs))
		for _, id := range input.SolUltrafastIDs {
			if id == "" || id != strings.TrimSpace(id) || ultra[id] {
				return observerConfig{}, errors.New("invalid or duplicate sol_ultrafast_ids entry")
			}
			ultra[id] = true
		}
	}
	if input.Active && (!input.Observe || !input.SchedulerExclusive) {
		return observerConfig{}, errors.New("active requires observe and a verified scheduler_exclusive attestation")
	}
	if !input.Observe {
		return observerConfig{}, nil
	}
	if input.HardFloorPct != nil && (!input.Active || !validPercent(*input.HardFloorPct)) {
		return observerConfig{}, errors.New("hard_floor_pct requires active mode and must be between 0 and 100")
	}
	endpoint, err := credentialsEndpoint(input.ManagementURL)
	if err != nil {
		return observerConfig{}, err
	}
	interval := time.Minute
	if input.PollInterval != nil {
		interval = *input.PollInterval
	}
	if interval < 10*time.Second {
		return observerConfig{}, errors.New("poll_interval must be at least 10s")
	}
	maxAge := 15 * time.Minute
	if input.MaxAge != nil {
		maxAge = *input.MaxAge
	}
	if maxAge <= 0 {
		return observerConfig{}, errors.New("max_age must be positive")
	}
	defaultReserve := defaultReservePct
	if input.DefaultReservePct != nil {
		defaultReserve = *input.DefaultReservePct
	}
	if !validPercent(defaultReserve) {
		return observerConfig{}, errors.New("default_reserve_pct must be between 0 and 100")
	}
	for id, reserve := range input.AccountReservePct {
		if strings.TrimSpace(id) == "" || !validPercent(reserve) {
			return observerConfig{}, errors.New("invalid account_reserve_pct entry")
		}
	}
	windowReserves := make(map[string]map[string]float64, len(input.WindowReservePct))
	for id, windows := range input.WindowReservePct {
		if strings.TrimSpace(id) == "" {
			return observerConfig{}, errors.New("invalid window_reserve_pct account")
		}
		normalized := make(map[string]float64, len(windows))
		for window, reserve := range windows {
			if window == "5h" {
				window = "300m" // Preserve the existing report's bucket spelling.
			}
			if !validWindowName(window) || !validPercent(reserve) {
				return observerConfig{}, errors.New("invalid window_reserve_pct entry")
			}
			if input.Active {
				window = activeWindowName(window)
			}
			if other, exists := normalized[window]; exists && other != reserve {
				return observerConfig{}, errors.New("conflicting window_reserve_pct aliases")
			}
			normalized[window] = reserve
		}
		windowReserves[id] = normalized
	}
	return observerConfig{
		SolUltrafastIDs: ultra,
		Endpoint:        endpoint,
		PollInterval:    interval,
		Active:          input.Active,
		HardFloorPct:    input.HardFloorPct,
		Policy: quotarotation.Config{
			DefaultReservePct: &defaultReserve,
			AccountReservePct: input.AccountReservePct,
			WindowReservePct:  windowReserves,
			MaxAge:            maxAge,
		},
	}, nil
}

func credentialsEndpoint(origin string) (*url.URL, error) {
	errOrigin := errors.New("management_url must be an explicit http:// loopback IP origin with port")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || u.ForceQuery || u.RawQuery != "" || strings.Contains(origin, "#") {
		return nil, errOrigin
	}
	ip, errIP := netip.ParseAddr(u.Hostname())
	port, errPort := strconv.ParseUint(u.Port(), 10, 16)
	if errIP != nil || !ip.IsLoopback() || ip.Zone() != "" || errPort != nil || port == 0 {
		return nil, errOrigin
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(ip.String(), strconv.FormatUint(port, 10)), Path: credentialsPath}, nil
}

func validPercent(pct float64) bool {
	return !math.IsNaN(pct) && pct >= 0 && pct <= 100
}

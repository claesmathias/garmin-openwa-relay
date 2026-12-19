package relay

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	gm "garmin-openwa-relay/internal/hermes"
)

// planCacheTTL is how long a plan check is reused. The plan state changes
// rarely, and the page polls.
const planCacheTTL = 5 * time.Minute

// PlanStatus is the service plan of the plan account (config section plan),
// as the admin page and the "plan" command show it.
type PlanStatus struct {
	// Configured is false while plan.phone is empty.
	Configured bool   `json:"configured"`
	Phone      string `json:"phone,omitempty"`
	// LoggedIn is true when the plan session exists and belongs to Phone.
	LoggedIn     bool   `json:"logged_in"`
	SessionPhone string `json:"session_phone,omitempty"`
	// Devices are the account's inReach devices; Capabilities what the
	// account may do (PREMIUM_MESSAGING, ...).
	Devices      []PlanDevice    `json:"devices,omitempty"`
	Capabilities map[string]bool `json:"capabilities,omitempty"`
	CheckedAt    time.Time       `json:"checked_at,omitzero"`
	Error        string          `json:"error,omitempty"`
}

// PlanDevice is one inReach and the state of its plan.
type PlanDevice struct {
	Type      string `json:"type"`
	IMEI      string `json:"imei"`
	UnitID    string `json:"unit_id"`
	Status    string `json:"status"` // e.g. ACTIVE
	Suspended bool   `json:"suspended"`
	SOSOnly   bool   `json:"sos_only"`
}

// planClient is the part of gm.HermesAPI the plan check uses.
type planClient interface {
	FindMyDevices(ctx context.Context) ([]gm.InReachDevice, error)
	GetUserCapabilities(ctx context.Context) ([]gm.UserCapability, error)
}

// planChecker reads the plan with the plan account's own session. It never
// touches the relay's session: the two live in different directories, and
// Validate refuses a config where they are the same.
type planChecker struct {
	log *slog.Logger
	// open loads the session in dir and returns a client and the session's
	// phone number. Swappable for tests.
	open func(ctx context.Context, dir string) (planClient, string, error)

	mu       sync.Mutex
	dir      string // session the cached client belongs to
	client   planClient
	clientPh string
	last     *PlanStatus
}

func newPlanChecker(log *slog.Logger) *planChecker {
	return &planChecker{
		log: log,
		open: func(ctx context.Context, dir string) (planClient, string, error) {
			auth := gm.NewHermesAuth(gm.WithSessionDir(dir), gm.WithLogger(log))
			if err := auth.Resume(ctx); err != nil {
				return nil, "", err
			}
			return gm.NewHermesAPI(auth, gm.WithAPILogger(log)), auth.Phone(), nil
		},
	}
}

// reset forgets the cached session and result, e.g. after a new login.
func (p *planChecker) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.client, p.dir, p.clientPh, p.last = nil, "", "", nil
}

// Status checks the plan of cfg.Plan, reusing a recent result unless force.
func (p *planChecker) Status(ctx context.Context, cfg PlanConfig, force bool) PlanStatus {
	st := PlanStatus{Configured: cfg.Phone != "", Phone: cfg.Phone}
	if !st.Configured {
		return st
	}
	st.SessionPhone = gm.SessionPhone(cfg.SessionDir)
	if st.SessionPhone == "" {
		st.Error = "not logged in: log in with " + cfg.Phone + " on the Plan tab or with 'garmin-openwa-relay plan-login'"
		return st
	}
	if !SamePhone(st.SessionPhone, cfg.Phone) {
		st.Error = fmt.Sprintf("the plan session is for %s, but plan.phone is %s: log in again", st.SessionPhone, cfg.Phone)
		return st
	}
	st.LoggedIn = true

	p.mu.Lock()
	defer p.mu.Unlock()
	dir := filepath.Clean(cfg.SessionDir)
	if !force && p.last != nil && p.dir == dir && SamePhone(p.last.Phone, cfg.Phone) &&
		time.Since(p.last.CheckedAt) < planCacheTTL {
		return *p.last
	}
	if p.client == nil || p.dir != dir || !SamePhone(p.clientPh, cfg.Phone) {
		c, phone, err := p.open(ctx, dir)
		if err != nil {
			st.Error = "loading the plan session: " + err.Error()
			return st
		}
		p.client, p.dir, p.clientPh = c, dir, phone
	}

	devices, err := p.client.FindMyDevices(ctx)
	if err != nil {
		st.Error = "reading the devices: " + err.Error()
		return st
	}
	for _, d := range devices {
		st.Devices = append(st.Devices, PlanDevice{
			Type:      d.DeviceType,
			IMEI:      d.IMEI,
			UnitID:    d.UnitID,
			Status:    d.SatelliteSubscriptionStatus,
			Suspended: d.IsSuspended,
			SOSOnly:   d.IsSosOnly,
		})
	}
	// Capabilities are a detail: show the devices even if they fail.
	if caps, err := p.client.GetUserCapabilities(ctx); err != nil {
		p.log.Warn("Plan check: reading the capabilities failed", "error", err)
	} else {
		st.Capabilities = map[string]bool{}
		for _, c := range caps {
			st.Capabilities[c.Capability] = c.UserHasCapability
		}
	}
	st.CheckedAt = time.Now()
	p.last = &st
	return st
}

// CheckPlanConfig validates the plan section against the relay's session
// directory (the "plan-login" command uses it before logging in).
func (c *Config) CheckPlanConfig() error {
	return c.Plan.check(sessionDirOf(c))
}

// CheckPlan reads the plan of cfg.Plan once, for the "plan" command.
func CheckPlan(ctx context.Context, cfg *Config, log *slog.Logger) (PlanStatus, error) {
	if err := cfg.CheckPlanConfig(); err != nil {
		return PlanStatus{}, err
	}
	return newPlanChecker(log).Status(ctx, cfg.Plan, true), nil
}

package relay

import "time"

// stats counts relayed traffic for the admin status page. The counts are part
// of the saved state, so they go on after a restart.
type stats struct{ state *State }

// TrafficStats is what the relay has forwarded since Since.
type TrafficStats struct {
	Since                 time.Time  `json:"since"`
	GarminToWhatsApp      int        `json:"garmin_to_whatsapp"`
	GarminToWhatsAppFails int        `json:"garmin_to_whatsapp_failed"`
	LastGarminToWhatsApp  *time.Time `json:"last_garmin_to_whatsapp,omitempty"`
	WhatsAppToGarmin      int        `json:"whatsapp_to_garmin"`
	WhatsAppToGarminFails int        `json:"whatsapp_to_garmin_failed"`
	LastWhatsAppToGarmin  *time.Time `json:"last_whatsapp_to_garmin,omitempty"`
}

func (s *stats) garminToWA(ok bool) {
	s.state.update(func(d *stateData) {
		count(ok, &d.Traffic.GarminToWhatsApp, &d.Traffic.GarminToWhatsAppFails, &d.Traffic.LastGarminToWhatsApp)
	})
}

func (s *stats) waToGarmin(ok bool) {
	s.state.update(func(d *stateData) {
		count(ok, &d.Traffic.WhatsAppToGarmin, &d.Traffic.WhatsAppToGarminFails, &d.Traffic.LastWhatsAppToGarmin)
	})
}

func count(ok bool, n, fails *int, last **time.Time) {
	if !ok {
		*fails++
		return
	}
	now := time.Now()
	*n++
	*last = &now
}

func (s *stats) snapshot() TrafficStats {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.d.Traffic
}

// resetFails clears the failed counters, leaving the delivered counts and the
// last-delivered times untouched.
func (s *stats) resetFails() {
	s.state.update(func(d *stateData) {
		d.Traffic.GarminToWhatsAppFails, d.Traffic.WhatsAppToGarminFails = 0, 0
	})
}

// RuntimeStatus is the live state of a running relay.
type RuntimeStatus struct {
	StartedAt         time.Time    `json:"started_at"`
	Account           string       `json:"account,omitempty"` // the Garmin account the relay runs as`
	GarminConnected   bool         `json:"garmin_connected"`
	GarminDownSeconds int          `json:"garmin_down_seconds,omitempty"`
	Health            string       `json:"health"` // ok, degraded or unhealthy, as /healthz
	OpenWASessionID   string       `json:"openwa_session_id,omitempty"`
	Traffic           TrafficStats `json:"traffic"`
	Waiting           int          `json:"waiting"` // deliveries that are tried again
}

// RuntimeStatus returns the relay's live state.
func (r *Relay) RuntimeStatus() RuntimeStatus {
	h, _ := r.health.status()
	st := RuntimeStatus{
		StartedAt:         r.started,
		GarminConnected:   h.Garmin == "connected",
		GarminDownSeconds: h.DownSeconds,
		Health:            h.Status,
		Traffic:           r.stats.snapshot(),
		Waiting:           r.outbox.Count(""),
	}
	if r.auth != nil {
		st.Account = r.auth.Phone()
	}
	if r.ow != nil {
		r.ow.mu.Lock()
		st.OpenWASessionID = r.ow.sessionID
		r.ow.mu.Unlock()
	}
	return st
}

// ResetTrafficFails clears the failed-delivery counters.
func (r *Relay) ResetTrafficFails() { r.stats.resetFails() }

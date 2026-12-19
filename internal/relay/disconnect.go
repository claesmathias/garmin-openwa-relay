package relay

import (
	"sync"
	"time"
)

// disconnectAlertAfter is how long Garmin may stay disconnected before an alert.
const disconnectAlertAfter = 5 * time.Minute

// disconnectWatch alerts when the Garmin connection stays down for longer
// than after. Each relay run has its own watch: a close because the relay is
// stopping (restart, config reload, stop) never alerts, and stop cancels a
// pending alert once the run is over.
type disconnectWatch struct {
	after time.Duration
	alert func()

	mu       sync.Mutex
	timer    *time.Timer
	stopped  bool
	connects int
	openedAt time.Time
	closedAt time.Time
}

func newDisconnectWatch(after time.Duration, alert func()) *disconnectWatch {
	return &disconnectWatch{after: after, alert: alert}
}

// opened records a connection. It returns its number and, after a
// disconnect, how long the connection was down.
func (w *disconnectWatch) opened() (n int, downFor time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.connects++
	w.openedAt = time.Now()
	if !w.closedAt.IsZero() {
		downFor = w.openedAt.Sub(w.closedAt)
	}
	w.cancelLocked()
	return w.connects, downFor
}

// closed records a disconnect and, unless it is planned, arms the alert. It
// returns the connection's number and how long it was up.
func (w *disconnectWatch) closed(planned bool) (n int, upFor time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closedAt = time.Now()
	if !w.openedAt.IsZero() {
		upFor = w.closedAt.Sub(w.openedAt)
	}
	if planned {
		w.stopped = true
		w.cancelLocked()
	} else if !w.stopped && w.timer == nil {
		w.timer = time.AfterFunc(w.after, w.fire)
	}
	return w.connects, upFor
}

// stop ends the watch: no alert fires from now on.
func (w *disconnectWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.cancelLocked()
}

func (w *disconnectWatch) fire() {
	w.mu.Lock()
	ok := !w.stopped && w.timer != nil
	w.timer = nil
	w.mu.Unlock()
	if ok {
		w.alert()
	}
}

func (w *disconnectWatch) cancelLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

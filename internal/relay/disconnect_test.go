package relay

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const watchDelay = 20 * time.Millisecond

func newTestWatch() (*disconnectWatch, *atomic.Int32) {
	var alerts atomic.Int32
	return newDisconnectWatch(watchDelay, func() { alerts.Add(1) }), &alerts
}

func TestDisconnectWatchAlertsWhenDownTooLong(t *testing.T) {
	w, alerts := newTestWatch()
	w.opened()
	w.closed(false)
	assert.Eventually(t, func() bool { return alerts.Load() == 1 }, time.Second, time.Millisecond)
	time.Sleep(3 * watchDelay)
	assert.EqualValues(t, 1, alerts.Load(), "one alert per outage")
}

func TestDisconnectWatchReconnectCancelsAlert(t *testing.T) {
	w, alerts := newTestWatch()
	w.opened()
	w.closed(false)
	n, down := w.opened()
	assert.Equal(t, 2, n)
	assert.Greater(t, down, time.Duration(0))
	time.Sleep(3 * watchDelay)
	assert.Zero(t, alerts.Load())
}

// A restart from the admin page cancels the run's context, then SignalR
// closes: the old relay must not alert, the new one is already connected.
func TestDisconnectWatchPlannedCloseNeverAlerts(t *testing.T) {
	w, alerts := newTestWatch()
	w.opened()
	w.closed(true)
	w.closed(false) // a late close after the stop
	time.Sleep(3 * watchDelay)
	assert.Zero(t, alerts.Load())
}

func TestDisconnectWatchStopCancelsPendingAlert(t *testing.T) {
	w, alerts := newTestWatch()
	w.opened()
	w.closed(false)
	w.stop()
	time.Sleep(3 * watchDelay)
	assert.Zero(t, alerts.Load())
}

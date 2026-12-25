package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	gm "garmin-openwa-relay/internal/hermes"
)

// mediaTries is how often an attachment is tried while the other side does
// answer, before the text goes without it: some files are refused every time.
const mediaTries = 2

// Job is a delivery that failed on something that may pass, and is tried again.
type Job struct {
	ID        string    `json:"id"`
	To        string    `json:"to"` // ToWhatsApp or ToGarmin
	Chat      string    `json:"chat"`
	Created   time.Time `json:"created"`
	Next      time.Time `json:"next"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
	HistoryID string    `json:"history_id,omitempty"`
	Garmin    string    `json:"garmin"` // the Garmin sender or recipient

	// To WhatsApp.
	Msg      *gm.MessageModel `json:"msg,omitempty"`
	Label    string           `json:"label,omitempty"`
	TextOnly bool             `json:"text_only,omitempty"` // the attachment is posted

	// To Garmin.
	WA  *WAMessage     `json:"wa,omitempty"`
	IDs *gm.MessageIDs `json:"ids,omitempty"`
}

// Outbox keeps the jobs, each in a file of its own under outbox/ in the
// session directory, so they survive a restart.
type Outbox struct {
	mu   sync.Mutex
	dir  string
	log  *slog.Logger
	jobs map[string]*Job
	wake chan struct{}
}

// OpenOutbox reads the jobs a previous run left.
func OpenOutbox(sessionDir string, log *slog.Logger) *Outbox {
	o := &Outbox{dir: filepath.Join(sessionDir, "outbox"), log: log, jobs: map[string]*Job{}, wake: make(chan struct{}, 1)}
	files, _ := filepath.Glob(filepath.Join(o.dir, "*.json"))
	for _, f := range files {
		var j Job
		data, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(data, &j)
		}
		if err != nil || j.ID == "" || (j.To == ToWhatsApp && j.Msg == nil) || (j.To == ToGarmin && (j.WA == nil || j.IDs == nil)) {
			log.Error("Skipping an unreadable waiting message", "path", f, "error", err)
			continue
		}
		o.jobs[j.ID] = &j
	}
	return o
}

func (o *Outbox) saveLocked(j *Job) {
	if err := writeJSONFile(filepath.Join(o.dir, j.ID+".json"), j); err != nil {
		o.log.Error("Could not save a waiting message; it is lost if the relay restarts", "error", err)
	}
}

// Add queues a job for its first retry.
func (o *Outbox) Add(j Job, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	j.ID, j.Created, j.Next = uuid.NewString(), now, now.Add(outboxDelay(0))
	if err != nil {
		j.LastError = err.Error()
	}
	o.jobs[j.ID] = &j
	o.saveLocked(&j)
}

// outboxDelay is how long to wait after n failed retries: 30s, doubling, at
// most 15 minutes.
func outboxDelay(n int) time.Duration {
	return min(30*time.Second<<min(n, 10), 15*time.Minute)
}

// Due returns the jobs to try now, oldest first.
func (o *Outbox) Due() []Job {
	o.mu.Lock()
	defer o.mu.Unlock()
	var due []Job
	for _, j := range o.jobs {
		if !time.Now().Before(j.Next) {
			due = append(due, *j)
		}
	}
	slices.SortFunc(due, func(a, b Job) int { return a.Created.Compare(b.Created) })
	return due
}

// Again puts a job back after another failure.
func (o *Outbox) Again(j Job, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	j.Attempts++
	j.Next, j.LastError = time.Now().Add(outboxDelay(j.Attempts)), err.Error()
	o.jobs[j.ID] = &j
	o.saveLocked(&j)
}

// Done removes a job.
func (o *Outbox) Done(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.jobs, id)
	if err := os.Remove(filepath.Join(o.dir, id+".json")); err != nil && !os.IsNotExist(err) {
		o.log.Error("Could not remove a delivered message; it may be sent again after a restart", "error", err)
	}
}

// Count returns how many jobs wait, for one chat or (with "") in all.
func (o *Outbox) Count(chat string) (n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, j := range o.jobs {
		if chat == "" || j.Chat == chat {
			n++
		}
	}
	return n
}

// Kick makes the jobs for one side due now: it is reachable again.
func (o *Outbox) Kick(to string) {
	o.mu.Lock()
	for _, j := range o.jobs {
		if j.To == to {
			j.Next = time.Now()
		}
	}
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// retryable reports whether a failed delivery is worth trying again: the
// other side was unreachable, or WhatsApp was not connected.
func retryable(err error) bool {
	var oe *OpenWAError
	if errors.As(err, &oe) && (oe.Status == http.StatusConflict ||
		oe.Status == http.StatusBadRequest && (strings.Contains(oe.Msg, "not started") || strings.Contains(oe.Msg, "not active"))) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || Transient(err)
}

// willRetry reports whether a delivery that failed with err goes to the outbox.
func (r *Relay) willRetry(err error) bool {
	return err != nil && r.cfg.Forwarding.RetryHours > 0 && retryable(err)
}

// outboxWorker tries the waiting deliveries again.
func (r *Relay) outboxWorker(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		for _, j := range r.outbox.Due() {
			if ctx.Err() != nil {
				return
			}
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			r.runJob(c, j)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-r.outbox.wake:
		case <-tick.C:
		}
	}
}

// runJob tries one waiting delivery.
func (r *Relay) runJob(ctx context.Context, j Job) {
	log := r.log.With("chat", j.Chat, "to", j.To, "attempt", j.Attempts+2)
	if !r.knownChat(j.Chat) {
		log.Warn("Dropping a waiting message: its chat is no longer configured")
		r.history.SetStatus(j.HistoryID, HistoryDropped, errors.New("the chat is no longer configured"))
		r.outbox.Done(j.ID)
		return
	}
	var again error
	if j.To == ToWhatsApp {
		res := r.postGarminMessage(ctx, log.With("garmin_msg", j.Msg.MessageID), *j.Msg, j.Garmin, j.Chat, j.Label, j.TextOnly, j.Attempts >= mediaTries)
		j.TextOnly = res.textOnly
		if again = res.again; again == nil {
			r.stats.garminToWA(res.posted)
			if res.posted {
				r.history.SetStatus(j.HistoryID, HistorySent, res.err)
				r.markDelivered(j.Msg.ConversationID, j.Msg.MessageID)
			} else {
				r.history.SetStatus(j.HistoryID, HistoryFailed, res.err)
			}
		}
	} else {
		err := r.sendToGarmin(ctx, []string{j.Garmin}, j.WA, *j.IDs, j.HistoryID)
		if r.willRetry(err) {
			again = err
		} else {
			r.finishToGarmin(ctx, log.With("garmin_to", j.Garmin), j.WA, j.HistoryID, err)
		}
	}
	if again == nil {
		r.outbox.Done(j.ID)
		return
	}
	if ctx.Err() != nil && errors.Is(again, context.Canceled) {
		return // the relay is stopping: not the delivery's fault, it stays as it is
	}
	limit := time.Duration(r.cfg.Forwarding.RetryHours) * time.Hour
	if time.Since(j.Created) < limit {
		log.Warn("Delivery failed again; it stays queued", "error", again)
		r.outbox.Again(j, again)
		return
	}
	log.Error("Giving up on a delivery", "tried_for", limit.String(), "error", again)
	r.outbox.Done(j.ID)
	r.history.SetStatus(j.HistoryID, HistoryFailed, again)
	if j.To == ToWhatsApp {
		r.stats.garminToWA(false)
		r.alerter.Send(AlertGivenUp, "A Garmin message from "+firstNonEmpty(j.Label, j.Garmin)+" could not be delivered to WhatsApp: "+again.Error())
		return
	}
	r.stats.waToGarmin(false)
	r.notify(ctx, j.Chat, "Gave up delivering to Garmin: “"+snippet(j.WA.Text(), 60)+"” ("+again.Error()+")")
}

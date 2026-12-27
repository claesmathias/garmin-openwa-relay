package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	Msg   *gm.MessageModel `json:"msg,omitempty"`
	Label string           `json:"label,omitempty"`
	Part  Part             `json:"part,omitempty"`

	// To Garmin.
	WA  *WAMessage     `json:"wa,omitempty"`
	IDs *gm.MessageIDs `json:"ids,omitempty"`
	// Timeouts counts the tries that timed out after a connection was made.
	Timeouts int `json:"timeouts,omitempty"`
	// Told is set when the chat knows that the message waits.
	Told bool `json:"told,omitempty"`
}

// Part is what is left to post of a Garmin message.
type Part string

const (
	WholeMessage Part = ""
	OnlyText     Part = "text"  // the attachment is posted
	OnlyMedia    Part = "media" // the text is posted
)

// maxTimeouts is how often posting to a WhatsApp that does answer may time out:
// the message may well be posted each time. After that an attachment is given
// up, and a text, which matters more, is tried only every slowRetry.
const (
	maxTimeouts = 5
	slowRetry   = 2 * time.Hour
)

// keepOrderFor is for how many failures of a message the later ones wait. If
// it still fails then, the cause may be that message, so they may pass it.
const keepOrderFor = 6

// sameWay reports whether two jobs go to the same place, where they should
// arrive in order. An attachment whose text is posted has lost its place.
func (j *Job) sameWay(to, chat, garmin string) bool {
	return j.To == to && j.Part != OnlyMedia && (to == ToWhatsApp && j.Chat == chat || to == ToGarmin && j.Garmin == garmin)
}

// Outbox keeps the jobs, each in a file of its own under outbox/ in the
// session directory, so they survive a restart.
type Outbox struct {
	mu   sync.Mutex
	dir  string
	log  *slog.Logger
	jobs map[string]*Job
	wake map[string]chan struct{} // by side
}

// OpenOutbox reads the jobs a previous run left.
func OpenOutbox(sessionDir string, log *slog.Logger) *Outbox {
	o := &Outbox{dir: filepath.Join(sessionDir, "outbox"), log: log, jobs: map[string]*Job{}, wake: map[string]chan struct{}{
		ToWhatsApp: make(chan struct{}, 1), ToGarmin: make(chan struct{}, 1),
	}}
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

// AddBehind queues a job if others wait to go the same way, and makes all of
// those due now: a new message must not overtake older ones, and is the
// occasion to try them again.
func (o *Outbox) AddBehind(j Job) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	now, waiting := time.Now(), false
	for _, x := range o.jobs {
		if x.sameWay(j.To, j.Chat, j.Garmin) {
			waiting = true
			x.Next = now
		}
	}
	if !waiting {
		return false
	}
	j.ID, j.Created, j.Next = uuid.NewString(), now, now
	o.jobs[j.ID] = &j
	o.saveLocked(&j)
	o.wakeUp(j.To)
	return true
}

func (o *Outbox) wakeUp(to string) {
	select {
	case o.wake[to] <- struct{}{}:
	default:
	}
}

// outboxDelay is how long to wait after n failed retries: 30s, doubling, at
// most 15 minutes.
func outboxDelay(n int) time.Duration {
	return min(30*time.Second<<min(n, 10), 15*time.Minute)
}

// Due returns the jobs for one side to try now, oldest first. When one is due,
// the older ones that go the same way are too, so that it does not overtake them.
func (o *Outbox) Due(to string) []Job {
	o.mu.Lock()
	defer o.mu.Unlock()
	var due []Job
	for _, j := range o.jobs {
		if j.To == to && !time.Now().Before(j.Next) {
			due = append(due, *j)
		}
	}
	for _, j := range o.jobs {
		if j.To == to && time.Now().Before(j.Next) && slices.ContainsFunc(due, func(d Job) bool {
			return j.Created.Before(d.Created) && j.sameWay(d.To, d.Chat, d.Garmin) && d.Part != OnlyMedia
		}) {
			j.Next = time.Now()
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
	delay := outboxDelay(j.Attempts)
	if j.To == ToWhatsApp && j.Timeouts >= maxTimeouts {
		delay = slowRetry
	}
	j.Next, j.LastError = time.Now().Add(delay), err.Error()
	o.jobs[j.ID] = &j
	o.saveLocked(&j)
	if j.Part == OnlyMedia || j.Attempts >= keepOrderFor {
		return
	}
	for _, x := range o.jobs { // the later ones wait for it
		if x.ID != j.ID && x.Created.After(j.Created) && x.Next.Before(j.Next) && x.sameWay(j.To, j.Chat, j.Garmin) {
			x.Next = j.Next
		}
	}
}

// isDue reports whether a job still waits and may be tried now.
func (o *Outbox) isDue(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	j, ok := o.jobs[id]
	return ok && !time.Now().Before(j.Next)
}

// Keep saves a job whose try was cut short, without counting that.
func (o *Outbox) Keep(j Job) {
	o.mu.Lock()
	defer o.mu.Unlock()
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
	defer o.mu.Unlock()
	for _, j := range o.jobs {
		if j.To == to {
			j.Next = time.Now()
			defer o.wakeUp(to)
		}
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

// timedOut reports whether err is a request that was sent, as far as known, but
// not answered in time. That the other side could not be reached is not.
func timedOut(err error) bool {
	if op := (*net.OpError)(nil); errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// willRetry reports whether a delivery that failed with err goes to the outbox.
func (r *Relay) willRetry(err error) bool {
	return err != nil && r.cfg.Forwarding.RetryHours > 0 && retryable(err)
}

// outboxWorker tries the waiting deliveries to one side again. Each side has
// its own, so that one that hangs does not hold up the other.
func (r *Relay) outboxWorker(ctx context.Context, to string) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		for _, j := range r.outbox.Due(to) {
			if ctx.Err() != nil {
				return
			}
			if r.outbox.isDue(j.ID) { // not put off by an older one that failed just now
				r.runJob(ctx, j)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-r.outbox.wake[to]:
		case <-tick.C:
		}
	}
}

// runJob tries one waiting delivery.
func (r *Relay) runJob(ctx context.Context, j Job) {
	log := r.log.With("chat", j.Chat, "to", j.To, "attempt", j.Attempts+1)
	if !r.knownChat(j.Chat) {
		log.Warn("Dropping a waiting message: its chat is no longer configured")
		r.history.SetStatus(j.HistoryID, HistoryDropped, errors.New("the chat is no longer configured"))
		r.outbox.Done(j.ID)
		return
	}
	var again error
	if j.To == ToWhatsApp {
		again = r.runWhatsAppJob(ctx, log, &j)
	} else {
		again = r.runGarminJob(ctx, log, &j)
	}
	if again == nil {
		r.outbox.Done(j.ID)
		return
	}
	if ctx.Err() != nil {
		r.outbox.Keep(j) // the relay is stopping: not the delivery's fault
		return
	}
	if timedOut(again) {
		j.Timeouts++
	}
	limit := time.Duration(r.cfg.Forwarding.RetryHours) * time.Hour
	if time.Since(j.Created) < limit && (j.Timeouts < maxTimeouts || j.Part != OnlyMedia && !errors.Is(again, errConversion)) {
		log.Warn("Delivery failed; it stays queued", "error", again)
		r.history.SetStatus(j.HistoryID, HistoryWaiting, again)
		if j.To == ToGarmin && !j.Told {
			j.Told = true
			r.tellWaiting(ctx, j.WA)
		}
		r.outbox.Again(j, again)
		return
	}
	log.Error("Giving up on a delivery", "tried_for", time.Since(j.Created).Round(time.Second).String(), "error", again)
	r.outbox.Done(j.ID)
	r.history.SetStatus(j.HistoryID, HistoryFailed, again)
	if j.To == ToGarmin {
		r.stats.waToGarmin(false)
		_ = r.notify(ctx, j.Chat, "Gave up delivering to Garmin: “"+j.WA.Summary()+"” ("+again.Error()+")")
		return
	}
	if j.Part == OnlyMedia {
		_ = r.notify(ctx, j.Chat, "The attachment of an earlier Garmin message could not be forwarded.")
	} else {
		r.stats.garminToWA(false)
	}
	r.alerter.Send(AlertGivenUp, "A Garmin message from "+firstNonEmpty(j.Label, j.Garmin)+" could not be delivered to WhatsApp: "+again.Error())
}

func (r *Relay) runWhatsAppJob(ctx context.Context, log *slog.Logger, j *Job) (again error) {
	before := j.Part
	res := r.postGarminMessage(ctx, log.With("garmin_msg", j.Msg.MessageID), *j.Msg, j.Garmin, j.Chat, j.Label, before)
	j.Part = res.left
	if before != OnlyMedia && (res.again == nil || res.left == OnlyMedia) { // the message itself is dealt with
		r.stats.garminToWA(res.posted)
		if res.posted {
			r.markDelivered(j.Msg.ConversationID, j.Msg.MessageID)
		}
	}
	if res.again == nil {
		status := HistorySent
		if !res.posted {
			status = HistoryFailed
		}
		r.history.SetStatus(j.HistoryID, status, res.err)
	}
	return res.again
}

func (r *Relay) runGarminJob(ctx context.Context, log *slog.Logger, j *Job) (again error) {
	c, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err := r.sendToGarmin(c, []string{j.Garmin}, j.WA, *j.IDs, j.HistoryID)
	if r.willRetry(err) {
		return err
	}
	r.finishToGarmin(ctx, log.With("garmin_to", j.Garmin), j.WA, j.HistoryID, err)
	return nil
}

// tellWaiting tells a chat that m is kept until Garmin can be reached.
func (r *Relay) tellWaiting(ctx context.Context, m *WAMessage) {
	_ = r.notify(ctx, m.Chat(), fmt.Sprintf("Garmin can't be reached now. “%s” is kept, and sent as soon as it can be, for up to %d hours.",
		m.Summary(), r.cfg.Forwarding.RetryHours))
}

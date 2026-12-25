package relay

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	gm "garmin-openwa-relay/internal/hermes"
)

const (
	// catchUpOverlap is how far before the last look a new one starts:
	// messages dealt with are recognised, and a late one is not missed.
	catchUpOverlap  = 6 * time.Hour
	catchUpInterval = 15 * time.Minute
	catchUpRetry    = time.Minute
	catchUpPage     = 50
	catchUpPages    = 10
	// lateAfter is how old a message must be to be posted with its time.
	lateAfter = 10 * time.Minute
)

// catchUpWorker looks for missed Garmin messages after every (re)connection,
// and now and then in between.
func (r *Relay) catchUpWorker(ctx context.Context) {
	t := time.NewTimer(catchUpInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.catchUpNow:
		case <-t.C:
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := r.catchUp(c)
		cancel()
		next := catchUpInterval
		if err != nil && ctx.Err() == nil {
			r.log.Warn("Could not look for missed Garmin messages; trying again", "in", catchUpRetry.String(), "error", err)
			next = catchUpRetry
		}
		t.Reset(next)
	}
}

// catchUp queues the Garmin messages that came in while the relay was not
// connected, and picks up missed delivery reports.
func (r *Relay) catchUp(ctx context.Context) error {
	start := time.Now()
	if err := r.catchUpStatuses(ctx); err != nil {
		return err
	}
	if r.cfg.Forwarding.CatchUpHours <= 0 {
		// Nothing from this time is wanted if it is turned on later.
		r.state.update(func(d *stateData) { d.Baseline, d.SyncedAt = start, start })
		return nil
	}
	baseline, since := r.state.sync()
	since = since.Add(-catchUpOverlap)
	if oldest := start.Add(-time.Duration(r.cfg.Forwarding.CatchUpHours) * time.Hour); since.Before(oldest) {
		since = oldest
	}
	if since.Before(baseline) {
		since = baseline
	}
	const limit = 100
	convs, err := r.garmin.GetConversations(ctx, gm.WithLimit(limit), gm.WithAfterDate(since.UTC()))
	if err != nil {
		return fmt.Errorf("listing conversations: %w", err)
	}
	if len(convs.Conversations) >= limit {
		r.log.Warn("Many Garmin conversations changed; the oldest missed messages may not be found", "limit", limit)
	}
	var missed []gm.MessageModel
	for _, c := range convs.Conversations {
		msgs, err := r.messagesSince(ctx, c.ConversationID, since)
		if err != nil {
			return fmt.Errorf("reading conversation %s: %w", c.ConversationID, err)
		}
		missed = append(missed, msgs...)
	}
	slices.SortStableFunc(missed, func(a, b gm.MessageModel) int { return messageTime(a).Compare(messageTime(b)) })
	if len(missed) > 0 {
		r.log.Info("Found Garmin messages that did not come in live", "count", len(missed), "since", since.Format(time.RFC3339))
	}
	for _, m := range missed {
		select {
		case r.garminQ <- m:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.state.update(func(d *stateData) { d.SyncedAt = start })
	return nil
}

// messagesSince returns a conversation's messages from others since a time
// that the relay has not dealt with.
func (r *Relay) messagesSince(ctx context.Context, conv uuid.UUID, since time.Time) ([]gm.MessageModel, error) {
	var out []gm.MessageModel
	opts := []gm.GetConversationDetailOption{gm.WithDetailLimit(catchUpPage)}
	for range catchUpPages {
		detail, err := r.garmin.GetConversationDetail(ctx, conv, opts...)
		if err != nil {
			return nil, err
		}
		var oldest time.Time
		var oldestID uuid.UUID
		for _, cm := range detail.Messages {
			m := fullMessage(conv, cm)
			at := messageTime(m)
			if at.IsZero() {
				continue
			}
			if oldest.IsZero() || at.Before(oldest) {
				oldest, oldestID = at, m.MessageID
			}
			if at.Before(since) || m.MessageType.IsReaction() || r.own[normalizeGarminAddr(derefStr(m.From))] ||
				r.seen.has("g:"+m.MessageID.String()) {
				continue
			}
			out = append(out, m)
		}
		if len(detail.Messages) < catchUpPage || oldest.IsZero() || oldest.Before(since) {
			break
		}
		opts = []gm.GetConversationDetailOption{gm.WithDetailLimit(catchUpPage), gm.WithOlderThanID(oldestID)}
	}
	return out, nil
}

// messageTime is when Garmin got a message; satellite messages can arrive
// long after they were written.
func messageTime(m gm.MessageModel) time.Time {
	switch {
	case m.ReceivedAt != nil:
		return *m.ReceivedAt
	case m.SentAt != nil:
		return *m.SentAt
	}
	return time.Time{}
}

// fullMessage turns a message of a conversation's history into the form live
// ones have. History has no recipients; routing asks for the members then.
func fullMessage(conv uuid.UUID, m gm.ConversationMessageModel) gm.MessageModel {
	return gm.MessageModel{
		MessageID: m.MessageID, ConversationID: conv, ParentMessageID: m.ParentMessageID,
		MessageBody: m.MessageBody, From: m.From, SentAt: m.SentAt, ReceivedAt: m.ReceivedAt, Status: m.Status,
		UserLocation: m.UserLocation, ReferencePoint: m.ReferencePoint, MessageType: m.MessageType,
		MapShareUrl: m.MapShareUrl, MapSharePassword: m.MapSharePassword, LiveTrackUrl: m.LiveTrackUrl,
		FromDeviceType: m.FromDeviceType, MediaID: m.MediaID, MediaType: m.MediaType, UUID: m.UUID,
		Transcription: m.Transcription, OtaUuid: m.OtaUuid, FromUnitID: m.FromUnitID, IntendedUnitID: m.IntendedUnitID,
		SentVia: m.SentVia, FromImei: m.FromImei, IntendedImei: m.IntendedImei, LiveTrackAccessCode: m.LiveTrackAccessCode,
	}
}

// lateNote says when a message was sent, if that is a while ago.
func lateNote(m gm.MessageModel) string {
	at := messageTime(m)
	if m.SentAt != nil {
		at = *m.SentAt
	}
	if at.IsZero() || time.Since(at) < lateAfter {
		return ""
	}
	return "_🕓 sent " + shortTime(at) + "_"
}

// shortTime formats a time in the relay's time zone (TZ), with the date
// unless it is today.
func shortTime(t time.Time) string {
	t = t.Local()
	if now := time.Now(); t.YearDay() == now.YearDay() && t.Year() == now.Year() {
		return t.Format("15:04")
	}
	return t.Format("2 Jan 15:04")
}

// ---------------------------------------------------------------------------
// Delivery reports of messages sent to Garmin
// ---------------------------------------------------------------------------

func (r *Relay) catchUpStatuses(ctx context.Context) error {
	since := r.state.oldestUndelivered()
	if since.IsZero() {
		return nil
	}
	// One that never gets a report must not hold the start back for days.
	if _, synced := r.state.sync(); synced.Add(-catchUpOverlap).After(since) {
		since = synced.Add(-catchUpOverlap)
	}
	res, err := r.garmin.GetUpdatedStatuses(ctx, since.UTC(), gm.WithStatusLimit(100))
	if err != nil {
		return fmt.Errorf("reading delivery reports: %w", err)
	}
	for _, m := range res.StatusReceiptsForMessages {
		for _, s := range m.StatusReceipts {
			r.onGarminStatus(ctx, m.MessageID, s.UserID, s.MessageStatus)
		}
	}
	return nil
}

// garminStatus is a live report about a message.
type garminStatus struct {
	id     uuid.UUID
	user   string
	status gm.MessageStatus
}

// queueStatus hands a live report to statusWorker: showing it takes a request
// to OpenWA, which must not hold up the Garmin connection.
func (r *Relay) queueStatus(u gm.MessageStatusUpdate) {
	if u.MessageStatus == nil || u.UserID == nil {
		return
	}
	select {
	case r.statusQ <- garminStatus{u.MessageID.MessageID, u.UserID.String(), *u.MessageStatus}:
	default: // catchUpStatuses finds it later
	}
}

func (r *Relay) statusWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-r.statusQ:
			c, cancel := context.WithTimeout(ctx, time.Minute)
			r.onGarminStatus(c, s.id, s.user, s.status)
			cancel()
		}
	}
}

// onGarminStatus handles a report about a message: it shows on the WhatsApp
// message that the inReach user got it, or did not.
func (r *Relay) onGarminStatus(ctx context.Context, id uuid.UUID, user string, st gm.MessageStatus) {
	if r.own[normalizeGarminAddr(user)] {
		return // the relay's own copy
	}
	if o, news := r.state.setStatus(id, st); news {
		r.showStatus(ctx, o, st)
	}
}

// showStatus tells the chat about the new status of o, whose Status is still
// the previous one.
func (r *Relay) showStatus(ctx context.Context, o Outgoing, st gm.MessageStatus) {
	emoji := ""
	switch st {
	case gm.MessageStatusDelivered, gm.MessageStatusRead:
		status := HistoryDelivered
		if st == gm.MessageStatusRead {
			status = HistoryRead
		}
		r.history.SetStatus(o.HistoryID, status, nil)
		if o.Status == "" {
			emoji = "✅"
		}
	default:
		r.history.SetStatus(o.HistoryID, HistoryFailed, fmt.Errorf("Garmin reports it as %s", strings.ToLower(string(st))))
		emoji = "❌"
		r.notify(ctx, o.Chat, "Garmin could not deliver “"+o.Text+"”.")
	}
	if emoji == "" || !r.cfg.Forwarding.DeliveryStatus || o.WAID == "" {
		return
	}
	if err := r.wa.React(ctx, o.Chat, o.WAID, emoji); err != nil {
		r.log.Warn("Could not show the delivery status in WhatsApp", "chat", o.Chat, "error", err)
	}
}

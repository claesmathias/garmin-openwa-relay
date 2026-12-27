package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gm "garmin-openwa-relay/internal/hermes"
)

var errDown = &OpenWAError{Status: http.StatusServiceUnavailable, Msg: "down"}

// forgetHistory makes the next OpenHistory read the file, as a new process does.
func forgetHistory(dir string) {
	histories.Lock()
	defer histories.Unlock()
	delete(histories.m, filepath.Join(dir, "history.json"))
}

// restarted returns a new relay on the same session directory and fakes.
func restarted(r *Relay, g *fakeGarmin, w *fakeWA) *Relay {
	store, err := NewMsgStore(filepath.Dir(r.store.path), 7)
	if err != nil {
		panic(err)
	}
	forgetHistory(filepath.Dir(r.store.path))
	return newRelay(r.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), g, w, store)
}

// runJobs tries every waiting delivery now.
func runJobs(r *Relay) {
	for _, to := range []string{ToWhatsApp, ToGarmin} {
		r.outbox.Kick(to)
		for _, j := range r.outbox.Due(to) {
			r.runJob(context.Background(), j)
		}
	}
}

func textFrom(chat, id, body string) string {
	return fmt.Sprintf(`{"id": %q, "type": "text", "body": %q, "from": %q, "chatId": %q}`, id, body, chat, chat)
}

const dadChat = "4790000001@c.us"

func TestGarminMessageWaitsForWhatsApp(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	var delivered int
	r.markDelivered = func(uuid.UUID, uuid.UUID) { delivered++ }
	w.err = errDown
	msg := garminMsg("+4711111111", "At the hut")
	lat, lon := 61.5, 8.5
	sent := time.Now().Add(-time.Hour)
	msg.SentAt, msg.UserLocation = &sent, &gm.UserLocation{LatitudeDegrees: &lat, LongitudeDegrees: &lon}
	r.handleGarminMessage(context.Background(), msg)
	assert.Zero(t, delivered)
	assert.Equal(t, 1, r.outbox.Count(dadChat))
	assert.Empty(t, r.outbox.Due(ToWhatsApp), "not tried again at once")
	assert.Equal(t, HistoryWaiting, r.history.List()[0].Status)

	runJobs(r)
	assert.Equal(t, 1, r.outbox.Count(""), "still down: it stays queued")

	r = restarted(r, g, w)
	r.markDelivered = func(uuid.UUID, uuid.UUID) { delivered++ }
	w.err = nil
	runJobs(r)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "At the hut")
	assert.Contains(t, w.sent[0].Text, "61.50000, 8.50000")
	assert.Contains(t, w.sent[0].Text, "🕓 sent", "a late message says when it was sent")
	assert.Zero(t, r.outbox.Count(""))
	assert.Equal(t, 1, delivered)
	assert.Equal(t, HistorySent, r.history.List()[0].Status)
	f, ok := r.store.Lookup("STANZA1")
	require.True(t, ok, "it can be quoted")
	assert.Equal(t, "+4711111111", f.GarminFrom)

	// The message comes in again after the restart.
	r.handleGarminMessage(context.Background(), msg)
	assert.Len(t, w.sent, 1)
}

func TestOnlyPassingFailuresAreRetried(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("bad"), false},
		{errDown, true},
		{&OpenWAError{Status: 409, Msg: "engine not ready"}, true},
		{&OpenWAError{Status: 400, Msg: "Session is not started. Call POST /sessions/:sessionId/start first."}, true},
		{&OpenWAError{Status: 400, Msg: "chatId must be a string"}, false},
		{&OpenWAError{Status: 401}, false},
		{&gm.APIError{StatusCode: 502}, true},
		{&gm.APIError{StatusCode: 400}, false},
		{context.DeadlineExceeded, true},
	} {
		assert.Equal(t, tc.want, retryable(tc.err), "%v", tc.err)
	}

	cfg := baseConfig()
	cfg.Forwarding.RetryHours = 0
	r, _, w := testRelay(t, cfg)
	w.err = errDown
	r.handleGarminMessage(context.Background(), garminMsg("+4711111111", "x"))
	assert.Zero(t, r.outbox.Count(""), "turned off")
	assert.Equal(t, HistoryFailed, r.history.List()[0].Status)
}

func TestOnlyTheFailedChatIsRetried(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []Route{{Garmin: []string{"+4733333333"}, WhatsApp: []string{"4790000007@c.us", "4790000008@c.us"}}}
	r, _, w := testRelay(t, cfg)
	msg := garminMsg("+4711111111", "hi")
	msg.To = []string{"+4700000000", "+4733333333"}
	w.err = errDown
	r.handleGarminMessage(context.Background(), msg)
	w.err = nil
	jobs := r.outbox.jobs
	require.Len(t, jobs, 2)
	for _, j := range jobs {
		if j.Chat == "4790000007@c.us" {
			r.runJob(context.Background(), *j)
		}
	}
	require.Len(t, w.sent, 1)
	assert.Equal(t, "4790000007@c.us", w.sent[0].To)
	runJobs(r)
	require.Len(t, w.sent, 2)
	assert.Equal(t, "4790000008@c.us", w.sent[1].To)
}

func TestTextDoesNotWaitForTheAttachment(t *testing.T) {
	requireFFmpeg(t)
	r, g, w := testRelay(t, baseConfig())
	avif, err := transcodeImageToAVIF(context.Background(), testJPEG(t))
	require.NoError(t, err)
	g.media = avif
	w.imageErr = errDown
	msg := garminMediaMsg("look", gm.MediaTypeImageAvif)
	r.handleGarminMessage(context.Background(), msg)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "look")
	assert.Contains(t, w.sent[0].Text, "attachment follows")
	for range maxTimeouts + 1 {
		runJobs(r)
	}
	assert.Equal(t, 1, r.outbox.Count(""), "an outage does not use up the tries")
	r.handleGarminMessage(context.Background(), garminMsg("+4711111111", "next"))
	assert.Contains(t, w.sent[1].Text, "next", "nor hold up later messages")
	w.imageErr = nil
	runJobs(r)
	assert.Len(t, w.images, 1)
	require.Len(t, w.sent, 3)
	assert.Equal(t, "[image] ", w.sent[2].Text, "the text is not repeated")
	assert.Zero(t, r.outbox.Count(""))
	assert.Equal(t, 2, r.stats.snapshot().GarminToWhatsApp)

	// Each time out may have posted it: that is not repeated all day.
	w.imageErr = context.DeadlineExceeded
	r.handleGarminMessage(context.Background(), garminMediaMsg("slow", gm.MediaTypeImageAvif))
	for range maxTimeouts {
		runJobs(r)
	}
	assert.Zero(t, r.outbox.Count(""))
	assert.Contains(t, w.sent[len(w.sent)-1].Text, "attachment of an earlier Garmin message could not be forwarded")
	assert.False(t, timedOut(fmt.Errorf("x: %w", &net.OpError{Op: "dial", Err: context.DeadlineExceeded})))
}

func TestMessagesStayInOrder(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	ctx := context.Background()
	g.err = &gm.APIError{StatusCode: 503}
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A1", "Go east")))
	old := onlyJob(r)
	old.WA.Timestamp = time.Now().Add(-time.Hour).Unix()
	g.err = nil
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A2", "No, stay")))
	assert.Empty(t, g.sent, "a new message waits behind the old one")
	for _, j := range r.outbox.Due(ToGarmin) {
		r.runJob(ctx, j)
	}
	require.Len(t, g.sent, 2)
	assert.Contains(t, g.sent[0].Body, "Go east")
	assert.Contains(t, g.sent[0].Body, "(sent ")
	assert.Equal(t, "No, stay", g.sent[1].Body)

	// The backoff of an older one does not let a younger one pass.
	w.err = errDown
	r.handleGarminMessage(ctx, garminMsg("+4711111111", "one"))
	r.handleGarminMessage(ctx, garminMsg("+4711111111", "two"))
	w.err = nil
	for _, j := range r.outbox.jobs {
		if *j.Msg.MessageBody == "one" {
			j.Next = time.Now().Add(time.Hour)
		}
	}
	due := r.outbox.Due(ToWhatsApp)
	require.Len(t, due, 2)
	assert.Equal(t, "one", *due[0].Msg.MessageBody)
}

// A message that fails again must not be passed by a later one in the same pass.
func TestLaterMessagesWaitForAFailedOne(t *testing.T) {
	r, g, _ := testRelay(t, baseConfig())
	ctx := context.Background()
	g.err = &gm.APIError{StatusCode: 503}
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A1", "one")))
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A2", "two")))
	pass := func() (ran int) {
		for _, j := range r.outbox.Due(ToGarmin) {
			if r.outbox.isDue(j.ID) {
				r.runJob(ctx, j)
				ran++
			}
		}
		return ran
	}
	assert.Equal(t, 1, pass(), "the second waits for the first")
	assert.Zero(t, pass(), "and does not make it due every time")
	for range keepOrderFor {
		r.outbox.Kick(ToGarmin)
		pass()
	}
	r.outbox.Kick(ToGarmin)
	assert.Equal(t, 2, pass(), "a message that keeps failing does not hold up the rest for good")
	g.err = nil
	r.outbox.Kick(ToGarmin)
	pass()
	require.Len(t, g.sent, 2)
	assert.Equal(t, "one", g.sent[0].Body)
}

func TestTextThatTimesOutIsRepeatedSlowly(t *testing.T) {
	r, _, w := testRelay(t, baseConfig())
	w.err = context.DeadlineExceeded
	r.handleGarminMessage(context.Background(), garminMsg("+4711111111", "x"))
	for range maxTimeouts {
		runJobs(r)
	}
	j := onlyJob(r)
	require.NotNil(t, j, "a text is not given up")
	assert.Greater(t, time.Until(j.Next), slowRetry-time.Minute)
}

func TestConversionCutShortIsRetried(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := stopping(ctx, errors.New("ffmpeg: signal: killed"))
	assert.True(t, retryable(err))
	assert.True(t, timedOut(err))
	bad := errors.New("bad file")
	assert.Equal(t, bad, stopping(context.Background(), bad))
}

func TestStoppingOnPurposeEndsTheFailure(t *testing.T) {
	cfg := baseConfig()
	cfg.Garmin.SessionDir = t.TempDir()
	open := func() *State { return OpenState(sessionDirOf(&cfg), cfg.Garmin.Phone, discardLog()) }
	require.False(t, open().failing().IsZero())
	ForgetFailures(&cfg, discardLog())
	assert.True(t, open().d.FailingSince.IsZero())
}

func TestDamagedReplyListDoesNotStopTheRelay(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "forwarded_messages.json"), []byte("[{"), 0o600))
	s, err := NewMsgStore(dir, 7)
	require.NoError(t, err)
	require.NoError(t, s.Add(Forwarded{Stanza: "S", SentAt: time.Now()}))
}

func TestStoppingMidRetryDoesNotRepeatTheAttachment(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.media = []byte("ogg")
	w.err = errDown
	r.handleGarminMessage(context.Background(), garminMediaMsg("listen", gm.MediaTypeAudioOgg))
	j := *onlyJob(r)
	j.Part = WholeMessage
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.voices, w.err = nil, nil
	w.textErr = context.Canceled
	r.runJob(ctx, j)
	require.Len(t, w.voices, 1)
	r = restarted(r, g, w)
	assert.Equal(t, OnlyText, onlyJob(r).Part)
	assert.Zero(t, onlyJob(r).Attempts)
	w.textErr = nil
	runJobs(r)
	assert.Len(t, w.voices, 1)
	assert.Contains(t, w.sent[len(w.sent)-1].Text, "listen")
}

func TestWhatsAppMessageWaitsForGarmin(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.err = &gm.APIError{StatusCode: 503}
	r.handleWAMessage(context.Background(), waMsg(t, textFrom(dadChat, "A1", "Turn back")))
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "“Turn back” is kept")
	require.Equal(t, 1, r.outbox.Count(dadChat))
	ids := *onlyJob(r).IDs

	r = restarted(r, g, w)
	assert.Equal(t, ids, *onlyJob(r).IDs, "a retry reuses the message's IDs")
	r.handleWAMessage(context.Background(), waMsg(t, textFrom(dadChat, "A1", "Turn back")))
	assert.Equal(t, 1, r.outbox.Count(""), "OpenWA's redelivery after a restart is a duplicate")
	g.err = nil
	runJobs(r)
	require.Len(t, g.sent, 1)
	assert.Equal(t, "Turn back", g.sent[0].Body)
	assert.Zero(t, r.outbox.Count(""))
	assert.Len(t, w.sent, 1)
}

func onlyJob(r *Relay) *Job {
	for _, j := range r.outbox.jobs {
		return j
	}
	return nil
}

func TestGivingUpTellsTheChat(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.err = &gm.APIError{StatusCode: 503}
	r.handleWAMessage(context.Background(), waMsg(t, textFrom(dadChat, "A1", "Turn back")))
	onlyJob(r).Created = time.Now().Add(-25 * time.Hour)
	runJobs(r)
	assert.Zero(t, r.outbox.Count(""))
	require.Len(t, w.sent, 2)
	assert.Contains(t, w.sent[1].Text, "Gave up delivering to Garmin: “Turn back”")
	assert.Equal(t, HistoryFailed, r.history.List()[0].Status)
}

func TestMessagesQueuedAtStopAreKept(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	g.err = context.Canceled // what a request with the stopped relay's context ends in
	r.waQ <- waMsg(t, textFrom(dadChat, "A1", "late"))
	r.drainWhatsApp()
	assert.Equal(t, 1, r.outbox.Count(""))
	assert.Empty(t, w.sent, "no notice: the relay is only restarting")
}

// history returns a message as conversation history has it: sender by user ID.
func historyMsg(from, body string, at time.Time) gm.ConversationMessageModel {
	id := gm.PhoneToHermesUserID(from)
	return gm.ConversationMessageModel{MessageID: uuid.New(), From: &id, MessageBody: &body, SentAt: &at, ReceivedAt: &at}
}

func TestCatchUp(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	now := time.Now()
	addr, id := "+4711111111", gm.PhoneToHermesUserID("+4711111111")
	g.members = []gm.UserInfoModel{{UserIdentifier: &id, Address: &addr}}
	g.convs = map[uuid.UUID][]gm.ConversationMessageModel{uuid.New(): {
		historyMsg("+4711111111", "second", now.Add(-20*time.Minute)),
		historyMsg("+4711111111", "first", now.Add(-40*time.Minute)),
		historyMsg("+4700000000", "own", now.Add(-30*time.Minute)),
		historyMsg("+4711111111", "ancient", now.Add(-50*time.Hour)),
	}}
	require.NoError(t, r.catchUp(context.Background()))
	assert.Empty(t, w.sent, "messages from before the first run are never relayed")

	r.state.update(func(d *stateData) {
		d.Baseline, d.SyncedAt = now.Add(-100*time.Hour), now.Add(-90*time.Hour)
	})
	g.convErr = errors.New("offline")
	require.Error(t, r.catchUp(context.Background()))
	_, synced := r.state.sync()
	assert.WithinDuration(t, now.Add(-90*time.Hour), synced, time.Second, "a failed look is repeated in full")
	g.convErr = nil
	require.NoError(t, r.catchUp(context.Background()))
	require.Len(t, w.sent, 2)
	assert.Contains(t, w.sent[0].Text, "first")
	assert.Contains(t, w.sent[1].Text, "second")
	assert.Contains(t, w.sent[1].Text, "🕓 sent")

	r = restarted(r, g, w)
	require.NoError(t, r.catchUp(context.Background()))
	assert.Len(t, w.sent, 2, "each is found once, also after a restart")
}

// One failing request does not keep the rest from the chat, nor does a stop
// lose what was not reached yet.
func TestCatchUpWithFailures(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	now := time.Now()
	g.convs = map[uuid.UUID][]gm.ConversationMessageModel{
		uuid.New(): {historyMsg("+4711111111", "found", now.Add(-10*time.Hour))},
		uuid.New(): nil,
	}
	for id, msgs := range g.convs {
		if msgs == nil {
			g.detailErr = map[uuid.UUID]error{id: &gm.APIError{StatusCode: 503}}
		}
	}
	g.statusErr = &gm.APIError{StatusCode: 500}
	start := now.Add(-20 * time.Hour)
	r.state.update(func(d *stateData) { d.Baseline, d.SyncedAt = start, start })

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, r.catchUp(stopped))
	assert.Empty(t, w.sent)
	r = restarted(r, g, w)

	require.Error(t, r.catchUp(context.Background()))
	require.Len(t, w.sent, 1)
	_, synced := r.state.sync()
	assert.WithinDuration(t, start, synced, time.Second, "the unread conversation is looked at again")

	for id := range g.detailErr {
		g.detailErr[id] = &gm.APIError{StatusCode: 403}
	}
	g.statusErr = nil
	require.NoError(t, r.catchUp(context.Background()), "one that is gone does not hold up the rest for good")
	_, synced = r.state.sync()
	assert.WithinDuration(t, time.Now(), synced, time.Minute)
	assert.Len(t, w.sent, 1)
}

func TestCatchUpOffForgetsTheTimeInBetween(t *testing.T) {
	cfg := baseConfig()
	cfg.Forwarding.CatchUpHours = 0
	r, _, _ := testRelay(t, cfg)
	r.state.update(func(d *stateData) { d.Baseline = time.Now().Add(-time.Hour) })
	require.NoError(t, r.catchUp(context.Background()))
	baseline, _ := r.state.sync()
	assert.WithinDuration(t, time.Now(), baseline, time.Second)
}

// With catching up off, a message that came in while the relay renewed its
// connection is still forwarded, but nothing older.
func TestRenewalGapIsLookedAtWithCatchUpOff(t *testing.T) {
	cfg := baseConfig()
	cfg.Forwarding.CatchUpHours = 0
	r, g, w := testRelay(t, cfg)
	g.convs = map[uuid.UUID][]gm.ConversationMessageModel{uuid.New(): {
		historyMsg("+4711111111", "gap", time.Now().Add(-5*time.Second)),
		historyMsg("+4711111111", "older", time.Now().Add(-time.Hour)),
	}}
	require.NoError(t, r.catchUp(context.Background()))
	assert.Empty(t, w.sent)
	gap := time.Now().Add(-renewGap)
	r.gapSince.Store(&gap)
	g.convErr = errors.New("offline")
	require.Error(t, r.catchUp(context.Background()))
	g.convErr = nil
	require.NoError(t, r.catchUp(context.Background()), "tried again")
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "gap")
	assert.Nil(t, r.gapSince.Load())
}

func TestDeliveryStatus(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	dad := gm.PhoneToHermesUserID("+4711111111")
	own := gm.PhoneToHermesUserID("+4700000000")
	ctx := context.Background()

	g.nextID = uuid.New()
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A1", "ok?")))
	assert.Equal(t, HistorySent, r.history.List()[0].Status)
	r.onGarminStatus(ctx, g.nextID, own, gm.MessageStatusDelivered)
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusSent)
	assert.Empty(t, w.reactions, "neither the relay's own copy nor sent counts")
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusDelivered)
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusDelivered)
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusRead)
	assert.Equal(t, []string{dadChat + " A1 ✅"}, w.reactions)
	assert.Equal(t, HistoryRead, r.history.List()[0].Status)

	// The report is faster than the answer to the send.
	g.nextID = uuid.New()
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusDelivered)
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A2", "fast")))
	assert.Equal(t, dadChat+" A2 ✅", w.reactions[1])
	assert.Equal(t, HistoryDelivered, r.history.List()[0].Status)

	// Undeliverable, found by catching up after a restart.
	g.nextID = uuid.New()
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A3", "lost")))
	r = restarted(r, g, w)
	g.statuses = []gm.StatusReceiptsForMessage{{MessageID: g.nextID, StatusReceipts: []gm.StatusReceipt{
		{UserID: "+4700000000", MessageStatus: gm.MessageStatusDelivered},
		{UserID: "+4711111111", MessageStatus: gm.MessageStatusUndeliverable},
	}}}
	require.NoError(t, r.catchUp(ctx))
	assert.Equal(t, dadChat+" A3 ❌", w.reactions[2])
	assert.Contains(t, w.sent[len(w.sent)-1].Text, "Garmin could not deliver “lost”")
	assert.Equal(t, HistoryFailed, r.history.List()[0].Status)
}

func TestDeliveryStatusWaitsForWhatsApp(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	ctx := context.Background()
	dad := gm.PhoneToHermesUserID("+4711111111")
	g.nextID = uuid.New()
	r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, "A1", "Meet at the hut")))
	w.err = errDown
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusExpired)
	assert.Empty(t, w.reactions)
	r = restarted(r, g, w)
	w.err = nil
	r.showPending(ctx)
	r.showPending(ctx)
	require.Len(t, w.sent, 1)
	assert.Contains(t, w.sent[0].Text, "could not deliver “Meet at the hut”")
	assert.Equal(t, []string{dadChat + " A1 ❌"}, w.reactions)

	// Another device got it after all; a later failure no longer matters.
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusDelivered)
	r.onGarminStatus(ctx, g.nextID, dad, gm.MessageStatusUndeliverable)
	assert.Equal(t, []string{dadChat + " A1 ❌", dadChat + " A1 ✅"}, w.reactions)
	assert.Equal(t, HistoryDelivered, r.history.List()[0].Status)
}

func TestCountsAndLogsSurviveARestart(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	r.handleGarminMessage(context.Background(), garminMsg("+4711111111", "hi"))
	r = restarted(r, g, w)
	assert.Equal(t, 1, r.stats.snapshot().GarminToWhatsApp)
	assert.False(t, r.stats.snapshot().Since.IsZero())

	path := filepath.Join(t.TempDir(), "sub", "logs.jsonl")
	run := func(msgs ...string) []string {
		b := NewLogBuffer(5)
		log := slog.New(b.Handler(slog.DiscardHandler))
		log.Info("early " + msgs[0]) // before the file is known
		require.NoError(t, b.Persist(path))
		for _, m := range msgs {
			log.Info(m, "k", "v")
			log.Debug("secret")
		}
		var out []string
		for _, e := range b.Entries() {
			out = append(out, e.Message)
		}
		return out
	}
	assert.Equal(t, []string{"early a", "a"}, run("a"))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, _ = f.WriteString(`{"time":"20`) // cut off by a crash
	_ = f.Close()
	assert.Equal(t, []string{"early a", "a", "early b", "b"}, run("b"))
	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprint(i)
	}
	assert.Equal(t, many[35:], run(many...))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Less(t, strings.Count(string(data), "\n"), 16, "the file stays small")
	assert.NotContains(t, string(data), "secret")
}

func TestCommands(t *testing.T) {
	r, g, w := testRelay(t, baseConfig())
	ctx := context.Background()
	ask := func(id, text string) string {
		n := len(w.sent)
		r.handleWAMessage(ctx, waMsg(t, textFrom(dadChat, id, text)))
		if len(w.sent) == n {
			return ""
		}
		return w.sent[len(w.sent)-1].Text
	}
	assert.Contains(t, ask("1", "/last"), "No position")
	msg := garminMsg("+4711111111", "here")
	lat, lon, at := 61.5, 8.5, time.Now().Add(-5*time.Minute)
	msg.UserLocation, msg.SentAt = &gm.UserLocation{LatitudeDegrees: &lat, LongitudeDegrees: &lon}, &at
	r.handleGarminMessage(ctx, msg)
	r = restarted(r, g, w)
	assert.Contains(t, ask("2", "/LAST"), "*Dad*, ")
	assert.Contains(t, ask("3", "/last"), "(5 min ago)\n📍 61.50000, 8.50000")
	assert.Contains(t, ask("4", "/status"), "Last message from Garmin: ")
	assert.Contains(t, ask("5", "/lost"), "was not sent to Garmin")
	assert.Empty(t, g.sent)

	assert.Empty(t, ask("6", "/ 5 people"))
	assert.Empty(t, ask("7", "/last seen at the hut"))
	assert.Len(t, g.sent, 2, "a text that is not only a command is relayed")

	// The group has no position of Dad's, and strangers get no answer.
	n := len(w.sent)
	r.handleWAMessage(ctx, waMsg(t, textFrom("120363000000000001@g.us", "8", "/last")))
	assert.Contains(t, w.sent[n].Text, "No position")
	r.handleWAMessage(ctx, waMsg(t, textFrom("4795555555@c.us", "9", "/last")))
	assert.Len(t, w.sent, n+1)

	r.cfg.Forwarding.ForwardLocation = false
	assert.NotContains(t, ask("10", "/last"), "61.5")
	r.cfg.Forwarding.Commands = false
	assert.Empty(t, ask("11", "/last"))
	assert.Equal(t, "/last", g.sent[2].Body)
}

func TestStateOfAnotherAccountIsNotUsed(t *testing.T) {
	dir := t.TempDir()
	s := OpenState(dir, "+4700000000", discardLog())
	s.contact("c", "x", time.Now(), nil)
	_, at := OpenState(dir, "+47 00000000", discardLog()).positions("c")
	assert.False(t, at.IsZero())
	_, at = OpenState(dir, "+4700000001", discardLog()).positions("c")
	assert.True(t, at.IsZero())
}

func TestHistoryKeepsAndClears(t *testing.T) {
	dir := t.TempDir()
	h := OpenHistory(dir, 7, discardLog())
	assert.Same(t, h, OpenHistory(dir, 7, discardLog()), "the relay and the page share one")
	for i := range maxHistory + 5 {
		h.Add(HistoryEntry{Text: fmt.Sprint(i)})
		if i == 0 {
			h.path = filepath.Join(dir, "off", "history.json") // keep the loop off the real file
		}
	}
	list := h.List()
	require.Len(t, list, maxHistory)
	assert.Equal(t, fmt.Sprint(maxHistory+4), list[0].Text, "newest first")
	h.entries[0].Time = time.Now().Add(-8 * 24 * time.Hour)
	assert.Len(t, h.List(), maxHistory-1)

	forgetHistory(dir)
	assert.Len(t, OpenHistory(dir, 7, discardLog()).List(), 1)
	assert.Nil(t, OpenHistory(dir, 0, discardLog()))
	assert.NoFileExists(t, filepath.Join(dir, "history.json"), "turning it off deletes it")
}

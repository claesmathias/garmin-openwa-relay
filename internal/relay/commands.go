package relay

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// commandRe matches a message that is only a slash and a word. A mistyped
// command must not cost a satellite message, so all of them stay here.
var commandRe = regexp.MustCompile(`^/[A-Za-z]+$`)

const commandHelp = "*/last* – last known position\n*/status* – is the relay connected, is anything waiting\n" +
	"Anything else you write here goes to Garmin."

// knownChat reports whether chat is configured for messages to Garmin.
func (r *Relay) knownChat(chat string) bool {
	return chat != "" && (len(r.byChat[chat]) > 0 || r.routeChats[chat] || chat == r.cfg.Fallback.WhatsApp)
}

// command answers a WhatsApp command. It reports whether m was one.
func (r *Relay) command(ctx context.Context, m *WAMessage) bool {
	text := m.Text()
	if !r.cfg.Forwarding.Commands || m.Type != "text" || !commandRe.MatchString(text) || !r.knownChat(m.Chat()) {
		return false
	}
	var answer string
	switch strings.ToLower(text) {
	case "/last":
		answer = r.lastPositions(m.Chat())
	case "/status":
		answer = r.statusText(m.Chat())
	case "/help":
		answer = commandHelp
	default:
		answer = text + " is not a command, and was not sent to Garmin.\n" + commandHelp
	}
	if _, err := r.wa.SendText(ctx, m.Chat(), answer); err != nil {
		r.log.Warn("Could not answer a WhatsApp command", "chat", m.Chat(), "command", text, "error", err)
	}
	return true
}

func (r *Relay) lastPositions(chat string) string {
	if !r.cfg.Forwarding.ForwardLocation {
		return "Positions are not forwarded (forwarding.forward_location is off)."
	}
	list, _ := r.state.positions(chat)
	if len(list) == 0 {
		return "No position has been posted in this chat yet."
	}
	var parts []string
	for _, p := range list {
		parts = append(parts, fmt.Sprintf("*%s*, %s (%s)\n%s", p.Name, shortTime(p.Time), ago(p.Time), formatLocation("📍", &p.Location)))
	}
	return strings.Join(parts, "\n\n")
}

func (r *Relay) statusText(chat string) string {
	lines := []string{"Garmin: connected"}
	if h, _ := r.health.status(); h.Garmin != "connected" {
		lines[0] = "Garmin: disconnected for " + roughDuration(time.Duration(h.DownSeconds)*time.Second)
	}
	if _, at := r.state.positions(chat); at.IsZero() {
		lines = append(lines, "Last message from Garmin: none yet")
	} else {
		lines = append(lines, fmt.Sprintf("Last message from Garmin: %s (%s)", shortTime(at), ago(at)))
	}
	if n := r.outbox.Count(chat); n > 0 {
		lines = append(lines, fmt.Sprintf("Waiting to be delivered: %d", n))
	}
	return strings.Join(lines, "\n")
}

func ago(t time.Time) string { return roughDuration(time.Since(t)) + " ago" }

// roughDuration formats a duration for people: "45 s", "12 min", "3 h 5 min", "2 d 4 h".
func roughDuration(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d d %d h", int(d.Hours())/24, int(d.Hours())%24)
}

package relay

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// WAMessage is the part of OpenWA's message object (the data of a
// message.received webhook) that the relay uses. Chat IDs are normalized by
// OpenWA to "<digits>@c.us" / "<id>@g.us".
type WAMessage struct {
	ID        string     `json:"id"`
	From      string     `json:"from"`
	To        string     `json:"to"`
	ChatID    string     `json:"chatId"`
	Body      string     `json:"body"` // text, or a media caption
	Type      string     `json:"type"` // text, image, video, audio, voice, document, sticker, location, ...
	Timestamp int64      `json:"timestamp"`
	FromMe    bool       `json:"fromMe"`
	IsGroup   bool       `json:"isGroup"`
	Author    string     `json:"author"` // group sender
	Contact   *WAContact `json:"contact"`
	Media     *WAMedia   `json:"media"`
	Location  *struct {
		Latitude    float64 `json:"latitude"`
		Longitude   float64 `json:"longitude"`
		Description string  `json:"description"`
		Address     string  `json:"address"`
	} `json:"location"`
	QuotedMessage *struct {
		ID   string `json:"id"`
		Body string `json:"body"`
	} `json:"quotedMessage"`
}

// WAContact is the minimal sender info OpenWA includes.
type WAContact struct {
	Name     string `json:"name"`
	PushName string `json:"pushName"`
}

// WAMedia is inline media. Data is base64 and absent when Omitted (the file
// was larger than OpenWA's WEBHOOK_MEDIA_INLINE_MAX_BYTES).
type WAMedia struct {
	Mimetype  string `json:"mimetype"`
	Filename  string `json:"filename"`
	Data      string `json:"data"`
	Omitted   bool   `json:"omitted"`
	SizeBytes int64  `json:"sizeBytes"`
}

// ParseWAMessage decodes a message object.
func ParseWAMessage(raw json.RawMessage) (*WAMessage, error) {
	var m WAMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Chat returns the chat the message belongs to.
func (m *WAMessage) Chat() string {
	if m.ChatID != "" {
		return m.ChatID
	}
	if m.FromMe {
		return m.To
	}
	return m.From
}

// IsGroupChat reports whether the message was posted in a group chat.
func (m *WAMessage) IsGroupChat() bool {
	return m.IsGroup || strings.HasSuffix(m.Chat(), "@g.us")
}

// SenderName returns the best available display name of the sender.
func (m *WAMessage) SenderName() string {
	if m.Contact != nil {
		for _, n := range []string{m.Contact.Name, m.Contact.PushName} {
			if n = strings.TrimSpace(n); n != "" {
				return n
			}
		}
	}
	sender := m.Author
	if sender == "" {
		sender = m.From
	}
	if num, host, ok := strings.Cut(sender, "@"); ok && host == "c.us" {
		return "+" + num
	}
	return sender
}

// Text returns the user-visible text: the body (a caption for media), or for
// a location its name/address.
func (m *WAMessage) Text() string {
	if m.Type == "location" && m.Location != nil {
		parts := []string{}
		for _, s := range []string{m.Location.Description, m.Location.Address} {
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ", ")
		}
	}
	return strings.TrimSpace(m.Body)
}

// Summary names the message in a notice: the start of its text, or its type.
func (m *WAMessage) Summary() string { return firstNonEmpty(snippet(m.Text(), 60), m.Type) }

// SentTime is when the message was written, or zero when that is not known.
func (m *WAMessage) SentTime() time.Time {
	at := time.Unix(m.Timestamp, 0)
	if m.Timestamp <= 0 || at.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}
	}
	return at
}

// InlineMedia returns the decoded inline media, or ok=false when it is not
// inlined (absent or omitted).
func (m *WAMessage) InlineMedia() (data []byte, ok bool) {
	if m.Media == nil || m.Media.Omitted || m.Media.Data == "" {
		return nil, false
	}
	b64 := m.Media.Data
	if _, rest, found := strings.Cut(b64, ";base64,"); found && strings.HasPrefix(b64, "data:") {
		b64 = rest
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, false
	}
	return data, true
}

// QuotedStanza returns the stanza ID of the quoted message, or "".
func (m *WAMessage) QuotedStanza() string {
	if m.QuotedMessage == nil || m.QuotedMessage.ID == "" {
		return ""
	}
	return stanzaID(m.QuotedMessage.ID)
}

// stanzaID returns the stanza part of a message ID. Baileys sessions already
// use the bare stanza ("3EB0C767D1D7E8A2F1C4"); whatsapp-web.js sessions use
// the serialized form, whose third segment is the stanza:
//
//	true_4712345678@c.us_3EB0C767D1D7E8A2F1C4         -> 3EB0C767D1D7E8A2F1C4
//	false_1203630123@g.us_3EB0C7D5E4A1B2_4799@c.us   -> 3EB0C7D5E4A1B2
func stanzaID(id string) string {
	parts := strings.Split(id, "_")
	if len(parts) >= 3 && (parts[0] == "true" || parts[0] == "false") {
		return parts[2]
	}
	return id
}

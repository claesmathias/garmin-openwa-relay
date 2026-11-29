package relay

import (
	"encoding/json"
	"strings"
)

// waID decodes a WhatsApp ID that open-wa may send either as a plain string
// ("4712345678@c.us") or as a wid object ({"_serialized": "...", ...}).
type waID string

func (w *waID) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*w = waID(s)
		return nil
	}
	var obj struct {
		Serialized string `json:"_serialized"`
		ID         string `json:"id"`
	}
	if json.Unmarshal(b, &obj) == nil {
		if obj.Serialized != "" {
			*w = waID(obj.Serialized)
		} else {
			*w = waID(obj.ID)
		}
	}
	return nil // unknown shapes decode to ""
}

// WAContact is the subset of open-wa's Contact we use for display names.
type WAContact struct {
	ID            waID   `json:"id"`
	Pushname      string `json:"pushname"`
	Name          string `json:"name"`
	FormattedName string `json:"formattedName"`
	ShortName     string `json:"shortName"`
}

// WAMessage is the subset of open-wa's Message object the relay needs.
// Raw keeps the full object, which /api/media/decrypt requires.
type WAMessage struct {
	ID             waID            `json:"id"`
	Type           string          `json:"type"`
	Body           string          `json:"body"`
	Caption        string          `json:"caption"`
	From           waID            `json:"from"`
	To             waID            `json:"to"`
	ChatID         waID            `json:"chatId"`
	Author         waID            `json:"author"`
	FromMe         bool            `json:"fromMe"`
	IsGroupMsg     bool            `json:"isGroupMsg"`
	IsMedia        bool            `json:"isMedia"`
	NotifyName     string          `json:"notifyName"`
	Sender         *WAContact      `json:"sender"`
	Mimetype       string          `json:"mimetype"`
	Size           int64           `json:"size"`
	Lat            *float64        `json:"lat"`
	Lng            *float64        `json:"lng"`
	Loc            string          `json:"loc"`
	QuotedStanzaID string          `json:"quotedStanzaID"`
	QuotedMsg      json.RawMessage `json:"quotedMsg"`
	QuotedMsgObj   json.RawMessage `json:"quotedMsgObj"`
	Timestamp      int64           `json:"timestamp"`

	Raw json.RawMessage `json:"-"`
}

// ParseWAMessage decodes a message object and keeps the raw JSON.
func ParseWAMessage(raw json.RawMessage) (*WAMessage, error) {
	var m WAMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	m.Raw = raw
	return &m, nil
}

// Chat returns the chat the message belongs to.
func (m *WAMessage) Chat() string {
	if m.ChatID != "" {
		return string(m.ChatID)
	}
	if m.FromMe {
		return string(m.To)
	}
	return string(m.From)
}

// IsGroup reports whether the message was posted in a group chat.
func (m *WAMessage) IsGroup() bool {
	return m.IsGroupMsg || strings.HasSuffix(m.Chat(), "@g.us")
}

// SenderName returns the best available display name of the author.
func (m *WAMessage) SenderName() string {
	if m.Sender != nil {
		for _, n := range []string{m.Sender.Pushname, m.Sender.Name, m.Sender.ShortName, m.Sender.FormattedName} {
			if n = strings.TrimSpace(n); n != "" {
				return n
			}
		}
	}
	if n := strings.TrimSpace(m.NotifyName); n != "" {
		return n
	}
	author := string(m.Author)
	if author == "" && m.Sender != nil {
		author = string(m.Sender.ID)
	}
	if author == "" {
		author = string(m.From)
	}
	if num, _, ok := strings.Cut(author, "@"); ok {
		return "+" + num
	}
	return author
}

// Text returns the user-visible text: the caption for media, else the body.
// For media messages open-wa's body can hold a base64 thumbnail, so it is
// never used as text there.
func (m *WAMessage) Text() string {
	switch m.Type {
	case "chat":
		return strings.TrimSpace(m.Body)
	case "location":
		return strings.TrimSpace(m.Loc)
	default:
		return strings.TrimSpace(m.Caption)
	}
}

// QuotedStanza returns the stanza ID of the quoted message, or "".
func (m *WAMessage) QuotedStanza() string {
	if m.QuotedStanzaID != "" {
		return m.QuotedStanzaID
	}
	for _, raw := range []json.RawMessage{m.QuotedMsgObj, m.QuotedMsg} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var q struct {
			ID waID `json:"id"`
		}
		if json.Unmarshal(raw, &q) == nil && q.ID != "" {
			return stanzaID(string(q.ID))
		}
	}
	return ""
}

// stanzaID extracts the stanza part of a serialized message ID:
//
//	true_4712345678@c.us_3EB0C767D1D7E8A2F1C4           -> 3EB0C767D1D7E8A2F1C4
//	false_1203630123@g.us_3EB0C7D5E4A1B2_4799@c.us     -> 3EB0C7D5E4A1B2
//
// The stanza is the same on both sides of a quote, so it is what we key on.
func stanzaID(id string) string {
	parts := strings.Split(id, "_")
	if len(parts) >= 3 && (parts[0] == "true" || parts[0] == "false") {
		return parts[2]
	}
	return id
}

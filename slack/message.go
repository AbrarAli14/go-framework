package slack

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"strings"
)

// Message represents a Slack message with fallback [Markdown] text, Block Kit
// blocks, and delivery options such as thread replies:
//
//	slack.Message{
//		Text: "Invoice #42 was paid",
//		Blocks: []slack.Block{
//			slack.Header{Text: "Invoice paid"},
//			slack.Section{Text: slack.Markdownf("*%s* paid invoice *#42*.", customer.Name)},
//			slack.Divider{},
//			slack.Actions{Elements: []slack.Element{slack.Button{Label: "View invoice", URL: invoiceURL, Style: slack.Primary}}},
//		},
//	}
//
// Slack displays Text in push notifications and screen readers instead of
// Blocks, so summarize the message clearly in Text. Plain-text fields such as
// headers and button labels are not parsed as markup.
//
// Before posting, Laravel validates the message with [Message.Validate]
// against Slack's Block Kit limits, reporting every violation before sending
// any network request.
type Message struct {
	// Text is the fallback mrkdwn shown in notifications and screen readers,
	// or the entire message when Blocks is empty.
	Text Markdown
	// Blocks holds up to 50 Block Kit blocks that define the message layout.
	Blocks []Block

	// Thread posts the message as a reply in the thread identified by this
	// parent message timestamp ("ts").
	Thread string
	// ReplyBroadcast also posts a thread reply to the parent channel when
	// Thread is set.
	ReplyBroadcast bool
	// Username overrides the bot's display name. Requires the
	// chat:write.customize scope and is ignored by incoming webhooks.
	Username string
	// IconEmoji overrides the bot's avatar with an emoji such as ":rocket:".
	// Requires chat:write.customize and is ignored by incoming webhooks.
	IconEmoji string
	// IconURL overrides the bot's avatar with an image URL. Requires
	// chat:write.customize and is ignored by incoming webhooks.
	IconURL string
	// HideLinkPreviews disables Slack link unfurling for this message.
	HideLinkPreviews bool
	// HideMediaPreviews disables Slack media unfurling for this message.
	HideMediaPreviews bool
}

type wireMessage struct {
	Channel         string           `json:"channel,omitzero"`
	ResponseType    string           `json:"response_type,omitzero"`
	ReplaceOriginal *bool            `json:"replace_original,omitzero"`
	Text            string           `json:"text"`
	Blocks          []jsontext.Value `json:"blocks,omitzero"`
	ThreadTS        string           `json:"thread_ts,omitzero"`
	ReplyBroadcast  bool             `json:"reply_broadcast,omitzero"`
	Username        string           `json:"username,omitzero"`
	IconEmoji       string           `json:"icon_emoji,omitzero"`
	IconURL         string           `json:"icon_url,omitzero"`
	UnfurlLinks     *bool            `json:"unfurl_links,omitzero"`
	UnfurlMedia     *bool            `json:"unfurl_media,omitzero"`
}

func (m Message) wire() (wireMessage, error) {
	w := wireMessage{
		Text:           string(m.Text),
		ThreadTS:       m.Thread,
		ReplyBroadcast: m.ReplyBroadcast,
		Username:       m.Username,
		IconEmoji:      m.IconEmoji,
		IconURL:        m.IconURL,
	}
	for _, block := range m.Blocks {
		data, err := json.Marshal(block.wire(), json.Deterministic(true))
		if err != nil {
			return wireMessage{}, err
		}
		w.Blocks = append(w.Blocks, data)
	}
	off := false
	if m.HideLinkPreviews {
		w.UnfurlLinks = &off
	}
	if m.HideMediaPreviews {
		w.UnfurlMedia = &off
	}

	return w, nil
}

// MarshalJSON encodes m into the JSON payload expected by Slack's API.
func (m Message) MarshalJSON() ([]byte, error) {
	w, err := m.wire()
	if err != nil {
		return nil, err
	}

	return json.Marshal(w)
}

// UnmarshalJSON decodes a message produced by [Message.MarshalJSON], such as
// when a queue worker loads a queued notification. Decoded blocks retain their
// raw JSON representation.
func (m *Message) UnmarshalJSON(data []byte) error {
	var w wireMessage
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*m = Message{
		Text:              Markdown(w.Text),
		Thread:            w.ThreadTS,
		ReplyBroadcast:    w.ReplyBroadcast,
		Username:          w.Username,
		IconEmoji:         w.IconEmoji,
		IconURL:           w.IconURL,
		HideLinkPreviews:  w.UnfurlLinks != nil && !*w.UnfurlLinks,
		HideMediaPreviews: w.UnfurlMedia != nil && !*w.UnfurlMedia,
	}
	for _, raw := range w.Blocks {
		m.Blocks = append(m.Blocks, decodedBlock(raw))
	}

	return nil
}

// BuilderURL returns a Slack Block Kit Builder URL that previews m.Blocks in
// the browser while designing a message layout.
func (m Message) BuilderURL() (string, error) {
	w, err := m.wire()
	if err != nil {
		return "", err
	}
	preview, err := json.Marshal(struct {
		Blocks []jsontext.Value `json:"blocks"`
	}{w.Blocks})
	if err != nil {
		return "", err
	}

	return "https://app.slack.com/block-kit-builder#" + strings.ReplaceAll(url.QueryEscape(string(preview)), "+", "%20"), nil
}

// decodedBlock is a block read back from JSON, which posts as it was
// encoded.
type decodedBlock jsontext.Value

func (decodedBlock) kind() string { return "JSON" }

func (b decodedBlock) wire() any {
	return jsontext.Value(b)
}

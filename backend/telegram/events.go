package telegram

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/automagicops/haliphron/backend/app"
)

// What arrives in an update, and what it says.
//
// The bot asks for three update types: message, edited_message and
// my_chat_member. A message from an allowed chat is journalled and handed to
// the rules; an edit is journalled and nothing more — a person correcting a
// typo has not asked for a second run; a membership change is logged.
//
// A message names the bot when it @-mentions it, mentions it by link (a
// text_mention), addresses a command to it (/cmd@bot), or replies to one of
// its messages: in Telegram a reply is how a person answers someone, and the
// bot is someone.
//
// Entity offsets are in UTF-16 code units, as Telegram counts them; the text
// is cut in those units, never in bytes.

// wireUpdate is one update.
type wireUpdate struct {
	UpdateID      int64        `json:"update_id"`
	Message       *wireMessage `json:"message"`
	EditedMessage *wireMessage `json:"edited_message"`
	MyChatMember  *struct {
		Chat          wireChat `json:"chat"`
		NewChatMember struct {
			Status string `json:"status"`
		} `json:"new_chat_member"`
	} `json:"my_chat_member"`
}

type wireUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

func (u *wireUser) fullName() string {
	if u == nil {
		return ""
	}
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

type wireChat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
	IsForum  bool   `json:"is_forum"`
	// FirstName and LastName are a private chat's other party.
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// name is what a person would call the chat.
func (c wireChat) name() string {
	switch {
	case c.Title != "":
		return c.Title
	case c.Username != "":
		return c.Username
	}
	return strings.TrimSpace(c.FirstName + " " + c.LastName)
}

// kind is the rules' type letter: D a private chat, O a chat anyone can find
// by its public username, P any other group.
func (c wireChat) kind() string {
	switch {
	case c.Type == "private":
		return "D"
	case c.Username != "" || c.Type == "channel":
		return "O"
	}
	return "P"
}

type wireEntity struct {
	Type   string    `json:"type"`
	Offset int       `json:"offset"`
	Length int       `json:"length"`
	User   *wireUser `json:"user"`
}

type wireFile struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type wireMessage struct {
	MessageID       int64        `json:"message_id"`
	MessageThreadID int64        `json:"message_thread_id"`
	IsTopicMessage  bool         `json:"is_topic_message"`
	From            *wireUser    `json:"from"`
	SenderChat      *wireChat    `json:"sender_chat"`
	Chat            wireChat     `json:"chat"`
	Date            int64        `json:"date"`
	ReplyToMessage  *wireMessage `json:"reply_to_message"`
	Text            string       `json:"text"`
	Entities        []wireEntity `json:"entities"`
	Caption         string       `json:"caption"`
	CaptionEntities []wireEntity `json:"caption_entities"`

	Document  *wireFile  `json:"document"`
	Photo     []wireFile `json:"photo"`
	Video     *wireFile  `json:"video"`
	Audio     *wireFile  `json:"audio"`
	Voice     *wireFile  `json:"voice"`
	Animation *wireFile  `json:"animation"`

	ForumTopicCreated *struct {
		Name string `json:"name"`
	} `json:"forum_topic_created"`
	MigrateToChatID   int64 `json:"migrate_to_chat_id"`
	MigrateFromChatID int64 `json:"migrate_from_chat_id"`

	// service is set when the message is one Telegram generated: a join, a
	// title change, a pin.
	service bool
}

// serviceFields are the keys a message Telegram generated carries instead of
// something a person wrote.
var serviceFields = []string{
	"new_chat_members", "left_chat_member", "new_chat_title", "new_chat_photo", "delete_chat_photo",
	"group_chat_created", "supergroup_chat_created", "channel_chat_created",
	"message_auto_delete_timer_changed", "migrate_to_chat_id", "migrate_from_chat_id", "pinned_message",
	"forum_topic_created", "forum_topic_edited", "forum_topic_closed", "forum_topic_reopened",
	"general_forum_topic_hidden", "general_forum_topic_unhidden", "video_chat_scheduled",
	"video_chat_started", "video_chat_ended", "video_chat_participants_invited", "write_access_allowed",
	"users_shared", "chat_shared", "boost_added", "chat_background_set",
}

func (m *wireMessage) UnmarshalJSON(raw []byte) error {
	type plain wireMessage
	if err := json.Unmarshal(raw, (*plain)(m)); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return err
	}
	for _, k := range serviceFields {
		if _, ok := keys[k]; ok {
			m.service = true
			break
		}
	}
	return nil
}

func (m *wireMessage) time() time.Time {
	if m.Date == 0 {
		return time.Now()
	}
	return time.Unix(m.Date, 0)
}

// body is what the person wrote: the text, or a file's caption.
func (m *wireMessage) body() (string, []wireEntity) {
	if m.Text != "" {
		return m.Text, m.Entities
	}
	return m.Caption, m.CaptionEntities
}

// files is what is attached. Of a photo's sizes, the largest.
func (m *wireMessage) files() []app.ChatFile {
	var out []app.ChatFile
	add := func(f *wireFile, name, media string) {
		if f == nil || f.FileID == "" {
			return
		}
		if f.FileName != "" {
			name = f.FileName
		}
		if f.MimeType != "" {
			media = f.MimeType
		}
		out = append(out, app.ChatFile{ID: f.FileID, Name: name, MediaType: media, SizeBytes: f.FileSize})
	}
	add(m.Document, "document", "application/octet-stream")
	if len(m.Photo) > 0 {
		largest := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.FileSize >= largest.FileSize {
				largest = p
			}
		}
		add(&largest, "photo.jpg", "image/jpeg")
	}
	add(m.Video, "video.mp4", "video/mp4")
	add(m.Audio, "audio", "audio/mpeg")
	add(m.Voice, "voice.ogg", "audio/ogg")
	add(m.Animation, "animation.mp4", "video/mp4")
	return out
}

// fromBot is a message by automation: another bot, or a message sent in the
// name of a chat — an anonymous administrator, a linked channel.
func (m *wireMessage) fromBot(self Identity) bool {
	if m.SenderChat != nil {
		return true
	}
	return m.From != nil && m.From.IsBot && m.From.ID != self.ID
}

func (m *wireMessage) fromSelf(self Identity) bool {
	return m.From != nil && self.ID != 0 && m.From.ID == self.ID
}

// realReply is the message this one answers, or nil. Inside a forum topic
// every message is formally a reply to the topic's creation; that is where it
// was written, not whom it answers.
func (m *wireMessage) realReply() *wireMessage {
	r := m.ReplyToMessage
	if r == nil || r.ForumTopicCreated != nil {
		return nil
	}
	if m.IsTopicMessage && r.MessageID == m.MessageThreadID {
		return nil
	}
	return r
}

// topicThread is the message's forum topic as a thread identifier, or empty
// outside a topic: in a group without topics, and in a forum's General topic.
func (m *wireMessage) topicThread() string {
	if m.IsTopicMessage && m.MessageThreadID != 0 {
		return topicID(m.Chat.ID, m.MessageThreadID)
	}
	return ""
}

// username is how the journal names the sender: the handle, or the name for
// a person who has none.
func (m *wireMessage) username() string {
	switch {
	case m.SenderChat != nil:
		return m.SenderChat.name()
	case m.From == nil:
		return ""
	case m.From.Username != "":
		return m.From.Username
	}
	return m.From.fullName()
}

func (m *wireMessage) userID() string {
	switch {
	case m.From != nil:
		return strconv.FormatInt(m.From.ID, 10)
	case m.SenderChat != nil:
		return strconv.FormatInt(m.SenderChat.ID, 10)
	}
	return ""
}

// journalPost is the message as the journal keeps it, in thread.
func journalPost(m *wireMessage, thread string, self Identity) app.ChatJournalPost {
	text, _ := m.body()
	system := m.service
	if m.ForumTopicCreated != nil {
		// A topic's title is what the thread is about, and its creator is a
		// participant: kept as their post rather than as noise.
		text, system = "Topic: "+m.ForumTopicCreated.Name, false
	}
	var files []app.ChatJournalFile
	for _, f := range m.files() {
		files = append(files, app.ChatJournalFile{ID: f.ID, Name: f.Name, MediaType: f.MediaType, SizeBytes: f.SizeBytes})
	}
	return app.ChatJournalPost{
		Platform:  Name,
		MessageID: postID(m.Chat.ID, m.MessageID),
		ChannelID: strconv.FormatInt(m.Chat.ID, 10),
		ThreadID:  thread,
		UserID:    m.userID(),
		Username:  m.username(),
		Text:      text,
		Files:     files,
		FromSelf:  m.fromSelf(self),
		FromBot:   m.fromBot(self) || m.fromSelf(self),
		System:    system,
		CreatedAt: m.time(),
	}
}

// decodeMessage turns a message into what the rules read, in thread.
func decodeMessage(m *wireMessage, thread string, self Identity) app.ChatMessage {
	raw, entities := m.body()
	named, others := mentions(raw, entities, self)
	if r := m.realReply(); r != nil && r.fromSelf(self) {
		named = true
	}
	id := postID(m.Chat.ID, m.MessageID)
	out := app.ChatMessage{
		ID:                 id,
		ChannelID:          strconv.FormatInt(m.Chat.ID, 10),
		ChannelName:        m.Chat.name(),
		ChannelDisplayName: m.Chat.name(),
		ChannelType:        m.Chat.kind(),
		Text:               stripMention(raw, entities, self),
		CreatedAt:          m.time(),
		Direct:             m.Chat.Type == "private",
		MentionsBot:        named,
		MentionsOthers:     others,
		FromSelf:           m.fromSelf(self),
		FromBot:            m.fromBot(self),
		System:             m.service,
		Files:              m.files(),
		UserID:             m.userID(),
	}
	if thread != id {
		out.RootID = thread
	}
	if m.From != nil && m.SenderChat == nil {
		out.Username = m.From.Username
		out.UserFullName = m.From.fullName()
	}
	return out
}

// entityText is the part of text an entity covers.
func entityText(units []uint16, e wireEntity) string {
	if e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > len(units) {
		return ""
	}
	return string(utf16.Decode(units[e.Offset : e.Offset+e.Length]))
}

// mentions reports whether a text names the bot, and whether it names anyone
// else.
func mentions(text string, entities []wireEntity, self Identity) (named, others bool) {
	units := utf16.Encode([]rune(text))
	handle := "@" + strings.ToLower(self.Username)
	for _, e := range entities {
		switch e.Type {
		case "mention":
			if self.Username != "" && strings.EqualFold(entityText(units, e), handle) {
				named = true
			} else {
				others = true
			}
		case "text_mention":
			if e.User != nil && e.User.ID == self.ID {
				named = true
			} else {
				others = true
			}
		case "bot_command":
			cmd := entityText(units, e)
			if at := strings.IndexByte(cmd, '@'); at >= 0 && self.Username != "" &&
				strings.EqualFold(cmd[at:], handle) {
				named = true
			}
		}
	}
	return named, others
}

// stripMention removes the bot's mention from the start of a text, with the
// punctuation people put after it. A mention later in the text is left where
// it is: removing it would change the sentence.
func stripMention(text string, entities []wireEntity, self Identity) string {
	units := utf16.Encode([]rune(text))
	for _, e := range entities {
		if e.Offset != 0 {
			continue
		}
		word := entityText(units, e)
		bot := (e.Type == "mention" && self.Username != "" && strings.EqualFold(word, "@"+self.Username)) ||
			(e.Type == "text_mention" && e.User != nil && e.User.ID == self.ID) ||
			// /ask@duty_bot: the command is how the bot was addressed, not
			// part of what was asked.
			(e.Type == "bot_command" && self.Username != "" &&
				strings.HasSuffix(strings.ToLower(word), "@"+strings.ToLower(self.Username)))
		if !bot || e.Length > len(units) {
			continue
		}
		rest := string(utf16.Decode(units[e.Length:]))
		return strings.TrimSpace(strings.TrimLeft(rest, " \t\r\n,:;"))
	}
	return strings.TrimSpace(text)
}

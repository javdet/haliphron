package telegram

import (
	"encoding/json"
	"testing"
)

var testSelf = Identity{ID: 777, Username: "duty_bot"}

func decodeWire(t *testing.T, raw string) *wireMessage {
	t.Helper()
	var m wireMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return &m
}

func TestAMessageInAForumTopicBelongsToTheTopicEvenWhenItRepliesToSomething(t *testing.T) {
	m := decodeWire(t, `{"message_id": 40, "message_thread_id": 12, "is_topic_message": true,
		"chat": {"id": -1001, "type": "supergroup", "title": "Ops", "is_forum": true},
		"from": {"id": 5, "first_name": "Alice", "last_name": "Smith", "username": "alice"},
		"date": 1700000000, "text": "@duty_bot look at it",
		"entities": [{"type": "mention", "offset": 0, "length": 9}],
		"reply_to_message": {"message_id": 39, "chat": {"id": -1001, "type": "supergroup"},
		                     "from": {"id": 6, "first_name": "Bob"}, "text": "the disk is full"}}`)
	if got := m.topicThread(); got != "-1001:t12" {
		t.Fatalf("thread %q, want the topic", got)
	}
	got := decodeMessage(m, m.topicThread(), testSelf)
	if got.ID != "-1001:40" || got.RootID != "-1001:t12" || got.ChannelID != "-1001" || got.ChannelType != "P" {
		t.Errorf("decoded %+v", got)
	}
	if !got.MentionsBot || got.MentionsOthers || got.Text != "look at it" || got.Direct {
		t.Errorf("mention %v others %v text %q direct %v", got.MentionsBot, got.MentionsOthers, got.Text, got.Direct)
	}
	if got.Username != "alice" || got.UserFullName != "Alice Smith" || got.UserID != "5" || got.ChannelName != "Ops" {
		t.Errorf("sender %q %q %q in %q", got.Username, got.UserFullName, got.UserID, got.ChannelName)
	}
}

func TestTheImplicitReplyToATopicsCreationIsNotAnAnswerToAnyone(t *testing.T) {
	m := decodeWire(t, `{"message_id": 13, "message_thread_id": 12, "is_topic_message": true,
		"chat": {"id": -1001, "type": "supergroup"}, "from": {"id": 5, "first_name": "Alice"},
		"text": "first message",
		"reply_to_message": {"message_id": 12, "chat": {"id": -1001, "type": "supergroup"},
		                     "from": {"id": 777, "is_bot": true, "first_name": "Duty"},
		                     "forum_topic_created": {"name": "Backups"}}}`)
	if m.realReply() != nil {
		t.Error("the topic's creation counted as the message being answered")
	}
	// Even a topic the bot created is not the bot being named.
	if got := decodeMessage(m, m.topicThread(), testSelf); got.MentionsBot {
		t.Error("a message in a topic the bot created counted as naming the bot")
	}
}

func TestAReplyToTheBotNamesTheBot(t *testing.T) {
	m := decodeWire(t, `{"message_id": 51, "chat": {"id": -2002, "type": "group", "title": "team"},
		"from": {"id": 5, "first_name": "Alice"}, "text": "and staging too?",
		"reply_to_message": {"message_id": 50, "chat": {"id": -2002, "type": "group"},
		                     "from": {"id": 777, "is_bot": true, "first_name": "Duty"}, "text": "done"}}`)
	if m.topicThread() != "" {
		t.Fatal("a group without topics has no topic")
	}
	got := decodeMessage(m, "-2002:49", testSelf)
	if !got.MentionsBot || got.RootID != "-2002:49" || got.Username != "" || got.UserFullName != "Alice" {
		t.Errorf("decoded %+v", got)
	}
}

func TestMentionsAreFoundInUTF16Offsets(t *testing.T) {
	// "🔥 " is three UTF-16 units: the entity offsets count the surrogate pair.
	m := decodeWire(t, `{"message_id": 1, "chat": {"id": 9, "type": "private", "first_name": "Al"},
		"from": {"id": 9, "first_name": "Al"}, "text": "🔥 @Duty_Bot and @carol, check",
		"entities": [{"type": "mention", "offset": 3, "length": 9},
		             {"type": "mention", "offset": 17, "length": 6}]}`)
	got := decodeMessage(m, "9:1", testSelf)
	if !got.MentionsBot || !got.MentionsOthers || !got.Direct || got.ChannelType != "D" || got.RootID != "" {
		t.Errorf("decoded %+v", got)
	}
	// Not at the start: left where it is.
	if got.Text != "🔥 @Duty_Bot and @carol, check" {
		t.Errorf("text %q", got.Text)
	}
}

func TestATextMentionOfTheBotIsStrippedFromTheStart(t *testing.T) {
	m := decodeWire(t, `{"message_id": 2, "chat": {"id": -3, "type": "supergroup"},
		"from": {"id": 5, "first_name": "Alice"}, "caption": "Duty: what is in this log?",
		"caption_entities": [{"type": "text_mention", "offset": 0, "length": 4, "user": {"id": 777, "is_bot": true}}],
		"document": {"file_id": "BQAC", "file_name": "app.log", "mime_type": "text/plain", "file_size": 120}}`)
	got := decodeMessage(m, "-3:2", testSelf)
	if !got.MentionsBot || got.Text != "what is in this log?" {
		t.Errorf("mention %v text %q", got.MentionsBot, got.Text)
	}
	if len(got.Files) != 1 || got.Files[0].ID != "BQAC" || got.Files[0].Name != "app.log" ||
		got.Files[0].MediaType != "text/plain" || got.Files[0].SizeBytes != 120 {
		t.Errorf("files %+v", got.Files)
	}
}

func TestTheLargestSizeOfAPhotoIsTheFile(t *testing.T) {
	m := decodeWire(t, `{"message_id": 3, "chat": {"id": -3, "type": "supergroup"}, "from": {"id": 5},
		"photo": [{"file_id": "small", "file_size": 100}, {"file_id": "big", "file_size": 9000},
		          {"file_id": "mid", "file_size": 2000}]}`)
	files := m.files()
	if len(files) != 1 || files[0].ID != "big" || files[0].MediaType != "image/jpeg" {
		t.Errorf("files %+v", files)
	}
}

func TestServiceMessagesAnonymousAdminsAndOtherBotsAreNotPeople(t *testing.T) {
	join := decodeWire(t, `{"message_id": 4, "chat": {"id": -3, "type": "supergroup"}, "from": {"id": 5},
		"new_chat_members": [{"id": 777, "is_bot": true}]}`)
	if got := decodeMessage(join, "-3:4", testSelf); !got.System {
		t.Error("a join is not a service message")
	}
	anon := decodeWire(t, `{"message_id": 5, "chat": {"id": -3, "type": "supergroup"},
		"from": {"id": 1087968824, "is_bot": true, "first_name": "Group"},
		"sender_chat": {"id": -3, "type": "supergroup", "title": "Ops"}, "text": "@duty_bot hi",
		"entities": [{"type": "mention", "offset": 0, "length": 9}]}`)
	if got := decodeMessage(anon, "-3:5", testSelf); !got.FromBot || got.Username != "" {
		t.Errorf("an anonymous administrator is %+v", got)
	}
	own := decodeWire(t, `{"message_id": 6, "chat": {"id": -3, "type": "supergroup"},
		"from": {"id": 777, "is_bot": true}, "text": "the answer"}`)
	if got := decodeMessage(own, "-3:6", testSelf); !got.FromSelf || got.FromBot {
		t.Errorf("the bot's own post is %+v", got)
	}
}

func TestATopicsCreationIsJournalledAsWhatTheThreadIsAbout(t *testing.T) {
	m := decodeWire(t, `{"message_id": 12, "message_thread_id": 12, "is_topic_message": true,
		"chat": {"id": -1001, "type": "supergroup"}, "from": {"id": 5, "username": "alice"},
		"forum_topic_created": {"name": "Nightly backup failed"}}`)
	p := journalPost(m, m.topicThread(), testSelf)
	if p.Text != "Topic: Nightly backup failed" || p.System || p.ThreadID != "-1001:t12" || p.MessageID != "-1001:12" {
		t.Errorf("journalled %+v", p)
	}
	if got := decodeMessage(m, m.topicThread(), testSelf); !got.System {
		t.Error("a topic's creation is a request")
	}
}

func TestThreadIdentifiersRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		id    string
		chat  int64
		msg   int64
		topic bool
	}{{"-1001:40", -1001, 40, false}, {"-1001:t12", -1001, 12, true}, {"9:1", 9, 1, false}} {
		ref, err := parseThread(tc.id)
		if err != nil || ref.chat != tc.chat || ref.id != tc.msg || ref.topic != tc.topic {
			t.Errorf("%s: %+v %v", tc.id, ref, err)
		}
	}
	for _, bad := range []string{"", "-1001", "-1001:", "x:1", "-1001:tx", "-1001:0"} {
		if _, err := parseThread(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestACommandAddressedToTheBotNamesItAndIsNotPartOfTheRequest(t *testing.T) {
	m := decodeWire(t, `{"message_id": 7, "chat": {"id": -3, "type": "supergroup"}, "from": {"id": 5},
		"text": "/ask@Duty_Bot restart staging", "entities": [{"type": "bot_command", "offset": 0, "length": 13}]}`)
	got := decodeMessage(m, "-3:7", testSelf)
	if !got.MentionsBot || got.Text != "restart staging" {
		t.Errorf("mention %v text %q", got.MentionsBot, got.Text)
	}
	other := decodeWire(t, `{"message_id": 8, "chat": {"id": -3, "type": "supergroup"}, "from": {"id": 5},
		"text": "/start@other_bot", "entities": [{"type": "bot_command", "offset": 0, "length": 16}]}`)
	if got := decodeMessage(other, "-3:8", testSelf); got.MentionsBot {
		t.Error("a command for another bot named this one")
	}
}

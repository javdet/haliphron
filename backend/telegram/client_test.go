package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automagicops/haliphron/backend/app"
)

const testToken = "123456:AAH-secret-token"

type memJournal struct {
	mu    sync.Mutex
	posts []app.ChatJournalPost
}

func (j *memJournal) RecordChatPost(_ context.Context, p app.ChatJournalPost) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.posts = append(j.posts, p)
	return nil
}

func (j *memJournal) ChatJournalThreadOf(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

func (j *memJournal) ChatJournalThread(context.Context, string, string) ([]app.ChatThreadPost, error) {
	return nil, nil
}

func (j *memJournal) ChatJournalRoots(context.Context, string, string, time.Time, int) ([]app.ChatThreadPost, error) {
	return nil, nil
}

// botAPI is a Bot API that records each sendMessage body and answers with
// answer(method, body).
func botAPI(t *testing.T, answer func(method string, body map[string]any) (int, string)) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var (
		mu   sync.Mutex
		sent []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := "/bot" + testToken + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
			return
		}
		method := strings.TrimPrefix(r.URL.Path, prefix)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if method == "sendMessage" {
			mu.Lock()
			sent = append(sent, body)
			mu.Unlock()
		}
		status, out := answer(method, body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	return srv, &sent
}

func testClient(t *testing.T, srv *httptest.Server, j Journal) *Client {
	base, _ := url.Parse(srv.URL)
	return NewClient(Config{BaseURL: base, Token: testToken, Journal: j})
}

func TestAReplyInATopicGoesToTheTopicAndOneInAChainRepliesToItsRoot(t *testing.T) {
	srv, sent := botAPI(t, func(method string, _ map[string]any) (int, string) {
		return 200, `{"ok":true,"result":{"message_id":90,"date":1700000000,"chat":{"id":-1001,"type":"supergroup"}}}`
	})
	j := &memJournal{}
	c := testClient(t, srv, j)
	ctx := context.Background()

	id, err := c.Post(ctx, app.ChatPost{ChannelID: "-1001", RootID: "-1001:t12", Text: "**done**", Kind: app.ChatPostResult})
	if err != nil || id != "-1001:90" {
		t.Fatalf("post: %q %v", id, err)
	}
	if _, err := c.Post(ctx, app.ChatPost{ChannelID: "-1001", RootID: "-1001:40", Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	topic, chain := (*sent)[0], (*sent)[1]
	if topic["message_thread_id"] != float64(12) || topic["reply_parameters"] != nil ||
		topic["text"] != "<b>done</b>" || topic["parse_mode"] != "HTML" {
		t.Errorf("topic post %v", topic)
	}
	reply, _ := chain["reply_parameters"].(map[string]any)
	if chain["message_thread_id"] != nil || reply["message_id"] != float64(40) || reply["allow_sending_without_reply"] != true {
		t.Errorf("chain post %v", chain)
	}
	if len(j.posts) != 2 || j.posts[0].ThreadID != "-1001:t12" || !j.posts[0].FromSelf ||
		j.posts[0].Kind != app.ChatPostResult || j.posts[0].Text != "**done**" || j.posts[1].ThreadID != "-1001:40" {
		t.Errorf("journalled %+v", j.posts)
	}

	if _, err := c.Post(ctx, app.ChatPost{ChannelID: "-1001", RootID: "-2002:t1", Text: "x"}); err == nil {
		t.Error("a post into another chat's thread was sent")
	}
}

func TestMarkupTelegramRefusesIsSentAsPlainText(t *testing.T) {
	srv, sent := botAPI(t, func(_ string, body map[string]any) (int, string) {
		if body["parse_mode"] == "HTML" {
			return 400, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: unclosed tag"}`
		}
		return 200, `{"ok":true,"result":{"message_id":91,"chat":{"id":-1001,"type":"supergroup"}}}`
	})
	c := testClient(t, srv, &memJournal{})
	if _, err := c.Post(context.Background(), app.ChatPost{ChannelID: "-1001", Text: "**a [b** c](https://x.y)"}); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 2 || (*sent)[1]["parse_mode"] != nil || (*sent)[1]["text"] != "**a [b** c](https://x.y)" {
		t.Errorf("sent %v", *sent)
	}
}

func TestAnEditThatChangesNothingIsNotAFailureAndADeletedPostIs(t *testing.T) {
	refusal := ""
	var edits []map[string]any
	srv, _ := botAPI(t, func(method string, body map[string]any) (int, string) {
		if method != "editMessageText" {
			t.Errorf("unexpected call to %s", method)
		}
		edits = append(edits, body)
		if refusal != "" {
			return 400, `{"ok":false,"error_code":400,"description":"Bad Request: ` + refusal + `"}`
		}
		return 200, `{"ok":true,"result":{"message_id":90}}`
	})
	j := &memJournal{}
	c := testClient(t, srv, j)
	edit := func() error {
		return c.Edit(context.Background(), "-1001:90", app.ChatPost{
			ChannelID: "-1001", RootID: "-1001:t12", Text: "**testing**", Kind: app.ChatPostProgress})
	}
	if err := edit(); err != nil {
		t.Fatal(err)
	}
	if e := edits[0]; e["chat_id"] != float64(-1001) || e["message_id"] != float64(90) || e["text"] != "<b>testing</b>" {
		t.Errorf("edit %v", e)
	}
	if len(j.posts) != 1 || j.posts[0].MessageID != "-1001:90" || j.posts[0].ThreadID != "-1001:t12" ||
		j.posts[0].Kind != app.ChatPostProgress {
		t.Errorf("journalled %+v", j.posts)
	}
	refusal = "message is not modified"
	if err := edit(); err != nil {
		t.Errorf("an edit that changes nothing failed: %v", err)
	}
	refusal = "message to edit not found"
	if err := edit(); err == nil {
		t.Error("an edit of a deleted post succeeded")
	}
}

func TestNoErrorCarriesTheToken(t *testing.T) {
	srv, _ := botAPI(t, func(string, map[string]any) (int, string) {
		return 429, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`
	})
	c := testClient(t, srv, nil)
	_, err := c.Post(context.Background(), app.ChatPost{ChannelID: "-1001", Text: "x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RetryAfter != 7*time.Second || apiErr.Permanent() {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("the error carries the token: %v", err)
	}

	// A transport failure names the URL in Go's own error; it must not here.
	srv.Close()
	_, err = c.Me(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "/bot") {
		t.Errorf("transport error %v", err)
	}
}

func TestAFileOverTwentyMegabytesIsNotFetched(t *testing.T) {
	srv, _ := botAPI(t, func(method string, _ map[string]any) (int, string) {
		t.Errorf("%s was called", method)
		return 500, ""
	})
	c := testClient(t, srv, nil)
	_, err := c.Download(context.Background(), app.ChatFile{ID: "x", SizeBytes: 21 << 20}, 1<<20)
	var fileErr *app.ChatFileError
	if !errors.As(err, &fileErr) || !strings.Contains(fileErr.Reason, "20 MB") {
		t.Errorf("err %v", err)
	}
}

func TestAFileIsDownloadedFromTheBotAPIHost(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + testToken + "/getFile":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"file_path":"documents/file_1.log"}}`)
		case "/file/bot" + testToken + "/documents/file_1.log":
			_, _ = io.WriteString(w, "0123456789")
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := testClient(t, srv, nil)
	body, err := c.Download(context.Background(), app.ChatFile{ID: "BQAC", SizeBytes: 10}, 4)
	if err != nil || string(body) != "01234" {
		t.Errorf("downloaded %q %v, want limit+1 bytes", body, err)
	}
}

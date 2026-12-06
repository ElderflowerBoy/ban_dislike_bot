package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ElderflowerBoy/ban_dislike_bot/internal/core"
	"github.com/ElderflowerBoy/ban_dislike_bot/internal/storage"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	captchaChatID   = -100123
	captchaNewcomer = 42
)

type captchaHTTPClient struct {
	requests  []*http.Request
	mute      int
	sendFails bool
}

func (c *captchaHTTPClient) Do(request *http.Request) (*http.Response, error) {
	c.requests = append(c.requests, request)
	result := "true"
	switch path.Base(request.URL.Path) {
	case "getMe":
		result = `{"id":123,"is_bot":true,"first_name":"test"}`
	case "getChatMember":
		switch request.FormValue("user_id") {
		case "123", "99":
			result = `{"status":"administrator","user":{"id":123},"can_restrict_members":true}`
		default:
			if c.mute == 0 {
				result = `{"status":"member","user":{"id":42}}`
			} else {
				result = fmt.Sprintf(`{"status":"restricted","user":{"id":42},"is_member":true,"until_date":%d}`, c.mute)
			}
		}
	case "restrictChatMember":
		c.mute, _ = strconv.Atoi(request.FormValue("until_date"))
	case "sendMessage":
		if c.sendFails {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(
				`{"ok":false,"error_code":400,"description":"failed to send"}`))}, nil
		}
		result = `{"message_id":0,"ephemeral_message_id":13}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
		`{"ok":true,"result":` + result + `}`))}, nil
}

func (c *captchaHTTPClient) calls(method string) []*http.Request {
	var requests []*http.Request
	for _, request := range c.requests {
		if path.Base(request.URL.Path) == method {
			requests = append(requests, request)
		}
	}
	return requests
}

func newCaptchaTestApp(t *testing.T, client *captchaHTTPClient, dbPath string) *App {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	telegramBot, err := bot.New("123:test", bot.WithHTTPClient(time.Second, client))
	if err != nil {
		t.Fatal(err)
	}
	return &App{bot: telegramBot, store: store, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func newCaptchaJoinUpdate() *models.Update {
	user := &models.User{ID: captchaNewcomer}
	return &models.Update{ID: 1, ChatMember: &models.ChatMemberUpdated{
		Chat: models.Chat{ID: captchaChatID, Type: models.ChatTypeSupergroup},
		Date: int(time.Now().Unix()),
		OldChatMember: models.ChatMember{
			Type: models.ChatMemberTypeLeft, Left: &models.ChatMemberLeft{User: user},
		},
		NewChatMember: models.ChatMember{
			Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{User: user},
		},
	}}
}

func captchaAnswerData(t *testing.T, app *App, request *http.Request) (string, core.Captcha) {
	t.Helper()
	var keyboard models.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(request.FormValue("reply_markup")), &keyboard); err != nil {
		t.Fatal(err)
	}
	for _, row := range keyboard.InlineKeyboard {
		for _, button := range row {
			data := strings.TrimPrefix(button.CallbackData, captchaPrefix)
			token, _, _ := strings.Cut(data, ":")
			captcha, found, err := app.store.Captcha(context.Background(), token)
			if err != nil || !found {
				t.Fatalf("read captcha from button: found=%v err=%v", found, err)
			}
			if button.Text == strconv.Itoa(captcha.Left+captcha.Right) {
				return button.CallbackData, captcha
			}
		}
	}
	t.Fatal("keyboard did not include the correct answer")
	return "", core.Captcha{}
}

func TestCaptchaUsesPrivateMessageAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	client := &captchaHTTPClient{}
	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	app := newCaptchaTestApp(t, client, dbPath)
	join := newCaptchaJoinUpdate()
	app.handleUpdate(ctx, app.bot, join)
	if len(client.calls("sendMessage")) != 0 || client.mute != 0 {
		t.Fatal("captcha must be opt-in")
	}

	app.handleCommand(ctx, &models.Message{
		Chat: join.ChatMember.Chat, From: &models.User{ID: 99}, Text: "/captcha on",
	})
	client.requests = nil
	app.handleUpdate(ctx, app.bot, join)
	app.handleUpdate(ctx, app.bot, join)
	sends := client.calls("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sent %d captcha messages for duplicate updates", len(sends))
	}
	var ephemeral models.EphemeralMessageParameters
	if err := json.Unmarshal([]byte(sends[0].FormValue("ephemeral_message_parameters")), &ephemeral); err != nil {
		t.Fatal(err)
	}
	if ephemeral.ReceiverUserID != captchaNewcomer || sends[0].FormValue("chat_id") != strconv.Itoa(captchaChatID) {
		t.Fatal("captcha was not addressed to the newcomer in the group")
	}
	if client.mute == 0 {
		t.Fatal("newcomer was not restricted")
	}
	answer, captcha := captchaAnswerData(t, app, sends[0])

	restarted := newCaptchaTestApp(t, client, dbPath)
	callback := &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "other-user", From: models.User{ID: 51}, Data: answer,
	}}
	restarted.handleUpdate(ctx, restarted.bot, callback)
	if len(client.calls("restrictChatMember")) != 1 {
		t.Fatal("another user was able to answer")
	}
	callback.CallbackQuery.ID = "newcomer"
	callback.CallbackQuery.From.ID = captchaNewcomer
	restarted.handleUpdate(ctx, restarted.bot, callback)
	restarted.handleUpdate(ctx, restarted.bot, callback)
	if len(client.calls("restrictChatMember")) != 2 || client.mute != 0 {
		t.Fatal("the correct answer did not lift the restriction exactly once")
	}
	if got := client.calls("deleteEphemeralMessage"); len(got) != 1 || got[0].FormValue("ephemeral_message_id") != "13" {
		t.Fatal("completed captcha was not removed")
	}
	if saved, found, err := restarted.store.Captcha(ctx, captcha.Token); err != nil || !found || saved.State != core.CaptchaDone {
		t.Fatalf("finished captcha: found=%v state=%v err=%v", found, saved.State, err)
	}
}

func TestCaptchaExpiryAndDisable(t *testing.T) {
	tests := []struct {
		name        string
		sendFails   bool
		disable     bool
		wrongAnswer bool
		changeMute  bool
		wantBan     int
		wantLift    bool
	}{
		{name: "unanswered captcha", wantBan: 1},
		{name: "wrong answer uses the only attempt", wrongAnswer: true, wantBan: 1},
		{name: "unsent captcha", sendFails: true, wantLift: true},
		{name: "captcha disabled", disable: true, wantLift: true},
		{name: "manual restrictions", changeMute: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client := &captchaHTTPClient{sendFails: tt.sendFails}
			app := newCaptchaTestApp(t, client, filepath.Join(t.TempDir(), "test.sqlite"))
			if err := app.store.SetCaptchaEnabled(ctx, captchaChatID, true); err != nil {
				t.Fatal(err)
			}
			app.handleUpdate(ctx, app.bot, newCaptchaJoinUpdate())
			tokens, err := app.store.DueCaptchas(ctx, time.Now().Add(captchaWindow).Unix(), 20)
			if err != nil || len(tokens) != 1 {
				t.Fatalf("due captchas: %v, %v", tokens, err)
			}
			if tt.disable {
				if disableErr := app.store.SetCaptchaEnabled(ctx, captchaChatID, false); disableErr != nil {
					t.Fatal(disableErr)
				}
			}
			if tt.wrongAnswer {
				answer, issued := captchaAnswerData(t, app, client.calls("sendMessage")[0])
				app.handleCaptchaCallback(ctx, &models.CallbackQuery{
					ID: "wrong", From: models.User{ID: captchaNewcomer},
					Data: captchaPrefix + issued.Token + ":" + strconv.Itoa(issued.Left+issued.Right-1),
				})
				app.handleCaptchaCallback(ctx, &models.CallbackQuery{
					ID: "second", From: models.User{ID: captchaNewcomer}, Data: answer,
				})
			}
			captcha, found, err := app.store.Captcha(ctx, tokens[0])
			if err != nil || !found {
				t.Fatalf("captcha: found=%v err=%v", found, err)
			}
			if tt.wrongAnswer && captcha.State != core.CaptchaFailed {
				t.Fatalf("state after wrong answer and retry = %s, want failed", captcha.State)
			}
			if !tt.disable {
				captcha.Deadline = time.Now().Add(-time.Second).Unix()
			}
			if tt.changeMute {
				client.mute++
			}
			if err := app.processCaptcha(ctx, captcha); err != nil {
				t.Fatal(err)
			}
			bans := client.calls("banChatMember")
			if len(bans) != tt.wantBan {
				t.Fatalf("got %d ban requests, want %d", len(bans), tt.wantBan)
			}
			if len(bans) == 1 {
				until, _ := strconv.Atoi(bans[0].FormValue("until_date"))
				if int64(until) <= time.Now().Add(30*time.Second).Unix() {
					t.Fatal("removal must allow rejoining after a temporary ban")
				}
			}
			if (client.mute == 0) != tt.wantLift {
				t.Fatalf("restriction lift = %t, want %t", client.mute == 0, tt.wantLift)
			}
		})
	}
}

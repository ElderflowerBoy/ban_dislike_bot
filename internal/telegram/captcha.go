package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/ElderflowerBoy/ban_dislike_bot/internal/core"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	captchaPrefix = "captcha:"
	captchaWindow = 2 * time.Minute
	// Telegram lifts the mute itself if the bot stays offline past this grace period.
	captchaMuteGrace = 10 * time.Minute
	captchaRetry     = 10 * time.Second
)

func (a *App) commandCaptcha(ctx context.Context, message *models.Message) {
	chatID := message.Chat.ID
	if message.Chat.Type != models.ChatTypeSupergroup {
		a.send(ctx, chatID, "Капча доступна в супергруппах.")
		return
	}
	fields := strings.Fields(message.Text)
	if len(fields) != 2 || (fields[1] != "on" && fields[1] != "off") {
		a.send(ctx, chatID, "Использование: /captcha on или /captcha off")
		return
	}
	enabled := fields[1] == "on"
	if enabled {
		rights, err := a.BotRights(ctx, chatID)
		if err != nil {
			a.send(ctx, chatID, "Не удалось проверить права бота. Попробуйте позже.")
			return
		}
		if !rights.Administrator || !rights.CanRestrict {
			a.send(ctx, chatID, "Для капчи бот должен быть администратором с правом ограничивать участников.")
			return
		}
	}
	a.captchaMu.Lock()
	err := a.store.SetCaptchaEnabled(ctx, chatID, enabled)
	a.captchaMu.Unlock()
	if err != nil {
		a.storageError(ctx, chatID, err)
		return
	}
	if enabled {
		a.send(ctx, chatID, "Капча для новичков включена.")
		return
	}
	a.send(ctx, chatID, "Капча выключена. Бот снимет ограничения, которые наложил для проверки.")
}

func (a *App) handleCaptchaJoin(ctx context.Context, member core.MemberChange, updateID int64) {
	a.captchaMu.Lock()
	defer a.captchaMu.Unlock()
	deadline := member.JoinedAt.Add(captchaWindow)
	if !time.Now().Before(deadline) {
		return
	}
	settings, err := a.store.Settings(ctx, member.ChatID)
	if err != nil {
		a.logger.Error("read captcha settings", "chat_id", member.ChatID, "error", err)
		return
	}
	if !settings.CaptchaEnabled {
		return
	}
	captcha := core.Captcha{
		Token: rand.Text(), ChatID: member.ChatID, UserID: member.UserID,
		JoinUpdate: updateID, JoinedAt: member.JoinedAt.Unix(), Deadline: deadline.Unix(),
		MutedUntil: deadline.Add(captchaMuteGrace).Unix(),
		Left:       2 + mathrand.IntN(8), Right: 2 + mathrand.IntN(8), State: core.CaptchaPending,
	}
	added, err := a.store.AddCaptcha(ctx, captcha)
	if err != nil {
		a.logCaptchaError(captcha, err)
		return
	}
	if added {
		a.advanceCaptcha(ctx, captcha)
	}
}

func (a *App) runCaptchas(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		tokens, err := a.store.DueCaptchas(ctx, time.Now().Unix(), 20)
		if err != nil && ctx.Err() == nil {
			a.logger.Error("list due captchas", "error", err)
		}
		for _, token := range tokens {
			if ctx.Err() != nil {
				return
			}
			a.captchaMu.Lock()
			captcha, found, err := a.store.Captcha(ctx, token)
			if err != nil && ctx.Err() == nil {
				a.logger.Error("read due captcha", "error", err)
			}
			if found {
				a.advanceCaptcha(ctx, captcha)
			}
			a.captchaMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) advanceCaptcha(ctx context.Context, captcha core.Captcha) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := a.processCaptcha(ctx, captcha); err != nil && ctx.Err() != context.Canceled {
		a.logCaptchaError(captcha, err)
	}
}

func (a *App) processCaptcha(ctx context.Context, captcha core.Captcha) error {
	now := time.Now().Unix()
	expired := now >= captcha.Deadline
	if captcha.State == core.CaptchaDone ||
		(!expired && (captcha.State == core.CaptchaSent || captcha.State == core.CaptchaFailed)) {
		return nil
	}
	if now >= captcha.MutedUntil {
		return a.finishCaptcha(ctx, captcha)
	}
	if err := a.store.SaveCaptcha(ctx, captcha, now+int64(captchaRetry/time.Second)); err != nil {
		return err
	}
	member, err := a.bot.GetChatMember(ctx, &bot.GetChatMemberParams{
		ChatID: captcha.ChatID, UserID: captcha.UserID,
	})
	if err != nil {
		return err
	}
	// The expiration identifies our mute. Leave other admins' restrictions alone.
	muted := member.Restricted != nil && member.Restricted.IsMember &&
		int64(member.Restricted.UntilDate) == captcha.MutedUntil
	if captcha.State == core.CaptchaPending && !expired {
		switch {
		case muted:
		case member.Type == models.ChatMemberTypeMember:
			if err := a.setCaptchaMute(ctx, captcha, true); err != nil {
				return err
			}
		default:
			return a.finishCaptcha(ctx, captcha)
		}
		return a.sendCaptcha(ctx, captcha)
	}
	if muted {
		switch captcha.State {
		case core.CaptchaSent, core.CaptchaFailed:
			removed, err := a.bot.BanChatMember(ctx, &bot.BanChatMemberParams{
				ChatID: captcha.ChatID, UserID: captcha.UserID,
				UntilDate: int(time.Now().Add(time.Minute).Unix()),
			})
			if err != nil {
				return err
			}
			if !removed {
				return errors.New("telegram returned false while removing the unverified participant")
			}
		default:
			// A send that never succeeded must not lead to removing the user.
			if err := a.setCaptchaMute(ctx, captcha, false); err != nil {
				return err
			}
		}
	}
	return a.finishCaptcha(ctx, captcha)
}

func (a *App) setCaptchaMute(ctx context.Context, captcha core.Captcha, muted bool) error {
	permissions := &models.ChatPermissions{}
	var until int
	if muted {
		until = int(captcha.MutedUntil)
	} else {
		permissions = &models.ChatPermissions{
			CanSendMessages: true, CanSendAudios: true, CanSendDocuments: true,
			CanSendPhotos: true, CanSendVideos: true, CanSendVideoNotes: true,
			CanSendVoiceNotes: true, CanSendPolls: true, CanSendOtherMessages: true,
			CanAddWebPagePreviews: true, CanChangeInfo: true, CanInviteUsers: true,
			CanPinMessages: true, CanManageTopics: true, CanEditTag: true, CanReactToMessages: true,
		}
	}
	ok, err := a.bot.RestrictChatMember(ctx, &bot.RestrictChatMemberParams{
		ChatID: captcha.ChatID, UserID: captcha.UserID, Permissions: permissions,
		UseIndependentChatPermissions: true, UntilDate: until,
	})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("telegram returned false while changing captcha restrictions")
	}
	return nil
}

func (a *App) sendCaptcha(ctx context.Context, captcha core.Captcha) error {
	sum := captcha.Left + captcha.Right
	answers := []int{sum}
	for _, offset := range mathrand.Perm(15) {
		if answer := offset + 4; answer != sum {
			answers = append(answers, answer)
		}
		if len(answers) == 6 {
			break
		}
	}
	mathrand.Shuffle(len(answers), func(i, j int) { answers[i], answers[j] = answers[j], answers[i] })
	var rows [][]models.InlineKeyboardButton
	for index := 0; index < len(answers); index += 3 {
		var row []models.InlineKeyboardButton
		for _, answer := range answers[index : index+3] {
			label := strconv.Itoa(answer)
			row = append(row, models.InlineKeyboardButton{
				Text: label, CallbackData: captchaPrefix + captcha.Token + ":" + label,
			})
		}
		rows = append(rows, row)
	}
	message, err := a.bot.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:                     captcha.ChatID,
		Text:                       fmt.Sprintf("Решите пример, чтобы писать в группе. Выберите один ответ в течение двух минут после вступления.\n\n%d + %d = ?", captcha.Left, captcha.Right),
		EphemeralMessageParameters: &models.EphemeralMessageParameters{ReceiverUserID: captcha.UserID},
		ReplyMarkup:                models.InlineKeyboardMarkup{InlineKeyboard: rows},
	})
	if err != nil {
		return err
	}
	captcha.State = core.CaptchaSent
	captcha.MessageID = message.EphemeralMessageID
	return a.store.SaveCaptcha(ctx, captcha, captcha.Deadline)
}

func (a *App) handleCaptchaCallback(ctx context.Context, query *models.CallbackQuery) {
	data, ok := strings.CutPrefix(query.Data, captchaPrefix)
	if !ok {
		return
	}
	token, value, _ := strings.Cut(data, ":")
	answer, err := strconv.Atoi(value)
	if err != nil {
		a.answerCaptcha(ctx, query.ID, "Кнопка проверки недействительна.")
		return
	}
	a.captchaMu.Lock()
	defer a.captchaMu.Unlock()
	captcha, found, err := a.store.Captcha(ctx, token)
	if err != nil {
		a.logCaptchaError(captcha, err)
		a.answerCaptcha(ctx, query.ID, "Не удалось проверить ответ. Попробуйте ещё раз.")
		return
	}
	switch {
	case !found || captcha.UserID != query.From.ID || time.Now().Unix() >= captcha.Deadline:
		a.answerCaptcha(ctx, query.ID, "Эта проверка недоступна.")
		return
	case captcha.State == core.CaptchaFailed:
		a.answerCaptcha(ctx, query.ID, "Попытка уже использована.")
		return
	case captcha.State != core.CaptchaSent:
		a.answerCaptcha(ctx, query.ID, "Эта проверка недоступна.")
		return
	}
	if answer != captcha.Left+captcha.Right {
		captcha.State = core.CaptchaFailed
		if err := a.store.SaveCaptcha(ctx, captcha, captcha.Deadline); err != nil {
			a.logCaptchaError(captcha, err)
			a.answerCaptcha(ctx, query.ID, "Не удалось проверить ответ. Попробуйте ещё раз.")
			return
		}
		a.answerCaptcha(ctx, query.ID, "Ответ неверный. После удаления из группы можно вступить снова через минуту.")
		return
	}
	captcha.State = core.CaptchaRelease
	if err := a.store.SaveCaptcha(ctx, captcha, time.Now().Unix()); err != nil {
		a.logCaptchaError(captcha, err)
		a.answerCaptcha(ctx, query.ID, "Не удалось проверить ответ. Попробуйте ещё раз.")
		return
	}
	a.answerCaptcha(ctx, query.ID, "Ответ верный. Бот снимает ограничение.")
	a.advanceCaptcha(ctx, captcha)
}

func (a *App) answerCaptcha(ctx context.Context, queryID, text string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := a.bot.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
		CallbackQueryID: queryID, Text: text, ShowAlert: true,
	}); err != nil {
		a.logger.Warn("answer captcha callback", "error", err)
	}
}

func (a *App) finishCaptcha(ctx context.Context, captcha core.Captcha) error {
	captcha.State = core.CaptchaDone
	if err := a.store.SaveCaptcha(ctx, captcha, 0); err != nil {
		return err
	}
	if captcha.MessageID != 0 {
		if _, err := a.bot.DeleteEphemeralMessage(ctx, &bot.DeleteEphemeralMessageParams{
			ChatID: captcha.ChatID, ReceiverUserID: captcha.UserID, EphemeralMessageID: captcha.MessageID,
		}); err != nil {
			a.logger.Debug("delete captcha message", "chat_id", captcha.ChatID, "user_id", captcha.UserID, "error", err)
		}
	}
	return nil
}

func (a *App) logCaptchaError(captcha core.Captcha, err error) {
	a.logger.Error("process captcha", "chat_id", captcha.ChatID, "user_id", captcha.UserID, "state", captcha.State, "error", err)
}

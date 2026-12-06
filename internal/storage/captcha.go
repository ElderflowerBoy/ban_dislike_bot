package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ElderflowerBoy/ban_dislike_bot/internal/core"
)

func (s *Store) SetCaptchaEnabled(ctx context.Context, chatID int64, enabled bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_settings(chat_id, captcha_enabled, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET captcha_enabled=excluded.captcha_enabled, updated_at=excluded.updated_at
	`, chatID, enabled, now); err != nil {
		return err
	}
	if !enabled {
		if _, err := tx.ExecContext(ctx, `
			UPDATE captchas SET state=?, next_action_at=? WHERE chat_id=? AND state <> 'done'
		`, core.CaptchaRelease, now, chatID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) AddCaptcha(ctx context.Context, captcha core.Captcha) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO captchas(chat_id, user_id, token, join_update, joined_at, deadline, muted_until,
			left_operand, right_operand, state, next_action_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, user_id) DO UPDATE SET token=excluded.token,
			join_update=excluded.join_update, joined_at=excluded.joined_at, deadline=excluded.deadline,
			muted_until=excluded.muted_until, left_operand=excluded.left_operand,
			right_operand=excluded.right_operand, message_id=0, state=excluded.state,
			next_action_at=excluded.next_action_at
		WHERE excluded.joined_at > captchas.joined_at
			OR (excluded.joined_at = captchas.joined_at AND excluded.join_update > captchas.join_update)
	`, captcha.ChatID, captcha.UserID, captcha.Token, captcha.JoinUpdate, captcha.JoinedAt,
		captcha.Deadline, captcha.MutedUntil, captcha.Left, captcha.Right, core.CaptchaPending, time.Now().Unix())
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Store) Captcha(ctx context.Context, token string) (core.Captcha, bool, error) {
	captcha := core.Captcha{Token: token}
	err := s.db.QueryRowContext(ctx, `
		SELECT chat_id, user_id, join_update, joined_at, deadline, muted_until,
			left_operand, right_operand, message_id, state FROM captchas WHERE token=?
	`, token).Scan(&captcha.ChatID, &captcha.UserID, &captcha.JoinUpdate,
		&captcha.JoinedAt, &captcha.Deadline, &captcha.MutedUntil, &captcha.Left, &captcha.Right,
		&captcha.MessageID, &captcha.State)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Captcha{}, false, nil
	}
	return captcha, err == nil, err
}

func (s *Store) SaveCaptcha(ctx context.Context, captcha core.Captcha, nextAction int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE captchas SET message_id=?, state=?, next_action_at=? WHERE token=?
	`, captcha.MessageID, captcha.State, nextAction, captcha.Token)
	return err
}

func (s *Store) DueCaptchas(ctx context.Context, now int64, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT token FROM captchas WHERE state <> 'done' AND next_action_at <= ?
		ORDER BY next_action_at, token LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tokens []string
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

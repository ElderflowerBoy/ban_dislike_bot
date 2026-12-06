package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

func (s *Store) backupBeforeCaptchaMigration(ctx context.Context) error {
	var needed bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='chat_settings')
			AND NOT EXISTS (SELECT 1 FROM pragma_table_info('chat_settings') WHERE name='captcha_enabled')
	`).Scan(&needed); err != nil || !needed {
		return err
	}
	var dbPath string
	if err := s.db.QueryRowContext(ctx, `
		SELECT file FROM pragma_database_list WHERE name='main'
	`).Scan(&dbPath); err != nil || dbPath == "" {
		return err
	}
	backup := dbPath + ".pre-captcha.bak"
	if _, err := os.Stat(backup); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(dbPath), ".pre-captcha-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := file.Close(); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", file.Name()); err != nil {
		return err
	}
	// Publish only a complete snapshot, preserving it if the migration is retried.
	if err := os.Link(file.Name(), backup); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

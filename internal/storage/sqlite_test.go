package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ElderflowerBoy/ban_dislike_bot/internal/core"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestCaptchaMigrationSavesLegacyDatabase(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, createErr := legacy.ExecContext(ctx, `
		PRAGMA journal_mode = WAL;
		CREATE TABLE chat_settings (
			chat_id INTEGER PRIMARY KEY, enabled INTEGER, threshold INTEGER, updated_at INTEGER
		);
		INSERT INTO chat_settings VALUES (-100, 1, 7, 0);
	`); createErr != nil {
		t.Fatal(createErr)
	}
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	settings, err := store.Settings(ctx, -100)
	if err != nil || !settings.Enabled || settings.Threshold != 7 || settings.CaptchaEnabled {
		t.Fatalf("migrated settings = %+v, error = %v", settings, err)
	}
	backupPath := dbPath + ".pre-captcha.bak"
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("backup permissions = %o", info.Mode().Perm())
	}
	backup, err := sql.Open("sqlite", "file:"+backupPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backup.Close() })
	var threshold int
	if err := backup.QueryRowContext(ctx, "SELECT threshold FROM chat_settings WHERE chat_id=-100").Scan(&threshold); err != nil || threshold != 7 {
		t.Fatalf("backup threshold = %d, error = %v", threshold, err)
	}
	var migrated bool
	if err := backup.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pragma_table_info('chat_settings') WHERE name='captcha_enabled')").Scan(&migrated); err != nil || migrated {
		t.Fatalf("backup captured migrated schema = %v, error = %v", migrated, err)
	}
}

func TestConcurrentThresholdCrossingQueuesSingleJob(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -200, MessageID: 8, AuthorID: 55, AuthorName: "user"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := store.SetThreshold(ctx, message.ChatID, 3); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, message.ChatID, true); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		wg.Add(1)
		go func(updateID int64) {
			defer wg.Done()
			_, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: updateID, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 100 + updateID - 100, Delta: 1})
			errs <- err
		}(int64(100 + i))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := store.DueJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("got %d moderation jobs, want 1", len(jobs))
	}
}

func TestApplyReactionQueuesOnceAndDeduplicatesUpdates(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -100, MessageID: 7, AuthorID: 42, AuthorName: "@author"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	settings, settingsErr := store.Settings(ctx, message.ChatID)
	if settingsErr != nil {
		t.Fatal(settingsErr)
	}
	if settings.Enabled || settings.Threshold != core.DefaultThreshold {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if thresholdErr := store.SetThreshold(ctx, message.ChatID, 3); thresholdErr != nil {
		t.Fatal(thresholdErr)
	}
	if enableErr := store.SetEnabled(ctx, message.ChatID, true); enableErr != nil {
		t.Fatal(enableErr)
	}
	first, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 1, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 101, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Known || first.Queued || first.Count != 1 {
		t.Fatalf("unexpected first result: %+v", first)
	}
	duplicate, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 1, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 101, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !duplicate.Duplicate {
		t.Fatalf("expected duplicate, got %+v", duplicate)
	}
	second, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 2, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 102, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if second.Queued || second.Count != 2 {
		t.Fatalf("moderation queued too early: %+v", second)
	}
	triggered, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 3, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 103, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !triggered.Queued || triggered.Count != 3 {
		t.Fatalf("expected queued moderation: %+v", triggered)
	}
	again, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 4, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 104, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if again.Queued {
		t.Fatal("moderation was queued twice")
	}
	jobs, err := store.DueJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].AuthorID != message.AuthorID || jobs[0].NotificationUserID != 103 || jobs[0].Dislikes != 3 {
		t.Fatalf("unexpected jobs: %+v", jobs)
	}
}

func TestApplyReactionIgnoresUnknownAndClampsAtZero(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	unknown, applyErr := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 10, ChatID: -1, MessageID: 1, ActorID: 10, Delta: 1})
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	if unknown.Known {
		t.Fatal("unknown message was treated as tracked")
	}
	if trackErr := store.TrackMessage(ctx, core.TrackedMessage{ChatID: -1, MessageID: 2, AuthorID: 3, AuthorName: "user"}); trackErr != nil {
		t.Fatal(trackErr)
	}
	result, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 11, ChatID: -1, MessageID: 2, ActorID: 10, Delta: -1})
	if err != nil {
		t.Fatal(err)
	}
	if result.Count != 0 {
		t.Fatalf("count should be clamped to zero: %+v", result)
	}
}

func TestNewParticipantsVoteImmediatelyAndAreRecorded(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -2, MessageID: 1, AuthorID: 20, AuthorName: "author"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := store.SetThreshold(ctx, message.ChatID, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, message.ChatID, true); err != nil {
		t.Fatal(err)
	}
	result, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 1, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 21, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Counted || result.Count != 1 || !result.Queued {
		t.Fatalf("new participant vote was not accepted: %+v", result)
	}
	var firstSeen int64
	var active int
	if err := store.db.QueryRowContext(ctx, `SELECT first_seen_at, active FROM chat_participants WHERE chat_id=? AND user_id=?`, message.ChatID, 21).Scan(&firstSeen, &active); err != nil {
		t.Fatal(err)
	}
	if firstSeen == 0 || active != 1 {
		t.Fatalf("participant statistics were not recorded: first_seen=%d active=%d", firstSeen, active)
	}
}

func TestBotSpamVoteCountsButCannotModerateAlone(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -4, MessageID: 1, AuthorID: 20, AuthorName: "author", Content: "suspicious message"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := store.SetThreshold(ctx, message.ChatID, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, message.ChatID, true); err != nil {
		t.Fatal(err)
	}

	botVote, err := store.ApplyReaction(ctx, core.ReactionChange{ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 999, ActorIsBot: true, Automated: true, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !botVote.Counted || botVote.Count != 1 || botVote.Queued {
		t.Fatalf("unexpected bot vote: %+v", botVote)
	}
	if jobs, jobsErr := store.DueJobs(ctx, 10); jobsErr != nil || len(jobs) != 0 {
		t.Fatalf("bot vote queued moderation alone: jobs=%+v err=%v", jobs, jobsErr)
	}

	humanVote, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 10, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 21, Delta: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !humanVote.Queued || humanVote.Count != 2 {
		t.Fatalf("human confirmation did not queue moderation: %+v", humanVote)
	}
	jobs, err := store.DueJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].NotificationUserID != 21 || jobs[0].Content != message.Content {
		t.Fatalf("unexpected moderation job: %+v", jobs)
	}
}

func TestBotVoteCompletingThresholdNotifiesHumanVoter(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -6, MessageID: 1, AuthorID: 20, AuthorName: "author", Content: "suspicious message"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := store.SetThreshold(ctx, message.ChatID, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, message.ChatID, true); err != nil {
		t.Fatal(err)
	}
	if result, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: 11, ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 21, Delta: 1}); err != nil || result.Queued {
		t.Fatalf("unexpected human vote: result=%+v err=%v", result, err)
	}
	result, err := store.ApplyReaction(ctx, core.ReactionChange{ChatID: message.ChatID, MessageID: message.MessageID, ActorID: 999, ActorIsBot: true, Automated: true, Delta: 1})
	if err != nil || !result.Queued {
		t.Fatalf("bot vote did not complete threshold: result=%+v err=%v", result, err)
	}
	jobs, err := store.DueJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].NotificationUserID != 21 {
		t.Fatalf("unexpected moderation job: %+v", jobs)
	}
}

func TestSpamSamplesPersistAndDeduplicate(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	sample := core.SpamSample{ChatID: -5, MessageID: 7, Content: "confirmed spam"}
	if err := store.RecordSpamSample(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSpamSample(ctx, sample); err != nil {
		t.Fatal(err)
	}
	samples, err := store.SpamSamples(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 || samples[0] != sample {
		t.Fatalf("samples = %+v", samples)
	}
}

func TestParticipantHistoryDoesNotChangeThreshold(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	chatID := int64(-3)
	if err := store.RecordMember(ctx, core.MemberChange{ChatID: chatID, UserID: 30, JoinedAt: time.Now().Add(-4 * 24 * time.Hour), Active: true}); err != nil {
		t.Fatal(err)
	}
	for messageID := 1; messageID <= 3; messageID++ {
		if err := store.TrackMessage(ctx, core.TrackedMessage{ChatID: chatID, MessageID: messageID, AuthorID: 30, AuthorName: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetThreshold(ctx, chatID, 3); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, chatID, true); err != nil {
		t.Fatal(err)
	}
	for voterID := int64(40); voterID < 43; voterID++ {
		result, err := store.ApplyReaction(ctx, core.ReactionChange{UpdateID: voterID, ChatID: chatID, MessageID: 1, ActorID: voterID, Delta: 1})
		if err != nil {
			t.Fatal(err)
		}
		if voterID < 42 && result.Queued {
			t.Fatalf("job queued before configured threshold: %+v", result)
		}
	}
	jobs, err := store.DueJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ProtectAuthor || jobs[0].NotificationUserID != 42 || jobs[0].Dislikes != 3 {
		t.Fatalf("participant history changed moderation: %+v", jobs)
	}
}

func TestUnfilteredVoteMigrationEnablesExistingVotes(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	message := core.TrackedMessage{ChatID: -7, MessageID: 1, AuthorID: 20, AuthorName: "author"}
	if err := store.TrackMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO message_votes(chat_id, message_id, voter_id, counted, source, created_at, updated_at) VALUES (?, ?, ?, 0, 'human', 1, 1)`, message.ChatID, message.MessageID, 21); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE name='unfiltered_votes_v1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrateUnfilteredVotes(ctx); err != nil {
		t.Fatal(err)
	}
	var counted, dislikeCount int
	if err := store.db.QueryRowContext(ctx, `SELECT v.counted, m.dislike_count FROM message_votes v JOIN tracked_messages m ON m.chat_id=v.chat_id AND m.message_id=v.message_id WHERE v.chat_id=? AND v.message_id=?`, message.ChatID, message.MessageID).Scan(&counted, &dislikeCount); err != nil {
		t.Fatal(err)
	}
	if counted != 1 || dislikeCount != 1 {
		t.Fatalf("existing vote was not enabled: counted=%d dislike_count=%d", counted, dislikeCount)
	}
}

func TestSettingsPersistAfterReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "persistent.db")
	store, openErr := Open(ctx, path)
	if openErr != nil {
		t.Fatal(openErr)
	}
	if thresholdErr := store.SetThreshold(ctx, -99, 27); thresholdErr != nil {
		t.Fatal(thresholdErr)
	}
	if enableErr := store.SetEnabled(ctx, -99, true); enableErr != nil {
		t.Fatal(enableErr)
	}
	if closeErr := store.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	store, openErr = Open(ctx, path)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer func() { _ = store.Close() }()
	settings, settingsErr := store.Settings(ctx, -99)
	if settingsErr != nil {
		t.Fatal(settingsErr)
	}
	if !settings.Enabled || settings.Threshold != 27 {
		t.Fatalf("settings did not persist: %+v", settings)
	}
}

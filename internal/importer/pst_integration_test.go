package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const pstTestdataDir = "../pst/testdata"

func TestImportPst_SizeLimitFailsInsteadOfImportingPartialMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	mock := &mockIngestFunc{}
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{
		Identifier: "owner@example.test", NoResume: true, MaxMessageBytes: 1, IngestFunc: mock.fn,
	})
	requirements.NoError(err)
	assertions.True(summary.HardErrors)
	assertions.Positive(summary.Errors)
	assertions.Empty(mock.calls)
	var status string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
	assertions.Equal(store.SyncStatusFailed, status)

	retry, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{
		Identifier: "owner@example.test", IngestFunc: mock.fn,
	})
	requirements.NoError(err)
	assertions.False(retry.HardErrors)
	assertions.Len(mock.calls, 17, "retry should process every previously omitted message")
}

func TestImportPst_PassesRealMessageDateToIngestion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	f, err := pstreader.Open(path)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	var expectedID string
	var expected time.Time
	requirements.NoError(f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		if entry.MsgCount == 0 {
			return nil
		}
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return fmt.Errorf("read fixture folder: %w", err)
		}
		for iter.Next() {
			msg := iter.Value()
			props, ok := msg.Properties.(*properties.Message)
			if !ok || props.GetClientSubmitTime() == 0 || expectedID != "" {
				continue
			}
			date := time.Unix(0, props.GetClientSubmitTime()).UTC()
			if date.Year() >= 1990 && date.Year() < 2026 {
				expectedID = fmt.Sprintf("-%d", msg.Identifier)
				expected = date
			}
		}
		return iter.Err()
	}))
	requirements.NotEmpty(expectedID)
	mock := &mockIngestFunc{}
	st := openIntegrationStore(t)
	summary, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "owner@example.test", NoResume: true, IngestFunc: mock.fn})
	requirements.NoError(err)
	requirements.Zero(summary.Errors)
	for _, call := range mock.calls {
		if strings.HasSuffix(call.SourceMsgID, expectedID) {
			assertions.Equal(expected, call.FallbackDate)
			return
		}
	}
	assertions.Fail("expected message was not passed to ingestion")
}

func openIntegrationStore(t *testing.T) *store.Store {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tmp := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
	return st
}

// TestImportPst_SupportPST imports the real support.pst fixture and asserts
// the expected message counts and deduplication behaviour.
func TestImportPst_SupportPST(t *testing.T) {
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")

	// support.pst has 17 email messages across Drafts (6) and Sent Messages (11).
	assertions.Equal(int64(17), summary.MessagesProcessed, "MessagesProcessed")
	assertions.Equal(int64(17), summary.MessagesAdded, "MessagesAdded")
	assertions.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped on first import")
	assertions.Equal(int64(0), summary.Errors, "Errors")
	assertions.False(summary.HardErrors, "HardErrors")
	assertions.Positive(summary.FoldersImported, "FoldersImported")
	assertions.Equal(int64(0), summary.Errors, "Errors")
	assertions.Equal(2, summary.FoldersTotal, "FoldersTotal")
}

func TestImportPst_SearchFolderResume(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	absPath, err := filepath.Abs(pstPath)
	requirements.NoError(err, "abs PST path")
	archiveID, err := pstArchiveFingerprint(absPath)
	requirements.NoError(err, "PST fingerprint")

	tests := []struct {
		name          string
		folderIndex   int
		folderPath    string
		messageIndex  int64
		wantCalls     int
		wantFolders   int
		wantProcessed int64
	}{
		{
			name:          "matching checkpoint resumes in the saved folder",
			folderIndex:   1,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     8,
			wantFolders:   1,
			wantProcessed: 8,
		},
		{
			name:          "shifted checkpoint restarts after path mismatch",
			folderIndex:   0,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     17,
			wantFolders:   2,
			wantProcessed: 17,
		},
		{
			name:          "out of range checkpoint restarts",
			folderIndex:   99,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     17,
			wantFolders:   2,
			wantProcessed: 17,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := openIntegrationStore(t)
			src, err := st.GetOrCreateSource("pst", "resume@example.com")
			requirements.NoError(err, "get/create source")
			syncID, err := st.StartSync(src.ID, "import-pst")
			requirements.NoError(err, "start sync")
			cp := store.Checkpoint{
				MessagesProcessed: 9,
				MessagesAdded:     9,
				ErrorsCount:       1,
			}
			requirements.NoError(savePstCheckpoint(
				st, syncID, absPath, archiveID,
				tc.folderIndex, tc.folderPath, tc.messageIndex, &cp,
			), "save checkpoint")
			requirements.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

			mock := &mockIngestFunc{}
			summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
				Identifier:         "resume@example.com",
				CheckpointInterval: 1,
				IngestFunc:         mock.fn,
			})
			requirements.NoError(err, "ImportPst")
			requirements.True(summary.WasResumed, "expected checkpoint resume")
			assertions.Len(mock.calls, tc.wantCalls, "ingest calls")
			assertions.Equal(tc.wantFolders, summary.FoldersImported, "FoldersImported")
			assertions.Equal(tc.wantProcessed, summary.MessagesProcessed, "MessagesProcessed")

			var errorsCount int64
			requirements.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`,
			).Scan(&errorsCount), "read resumed checkpoint")
			assertions.Equal(int64(1), errorsCount, "prior errors retained")
		})
	}
}

func countEmptyAttachmentTables(t *testing.T, path string) int {
	t.Helper()
	requirements := require.New(t)

	pst, err := pstreader.Open(path)
	requirements.NoError(err, "open PST")
	t.Cleanup(func() {
		requirements.NoError(pst.Close(), "close PST")
	})

	count := 0
	requirements.NoError(pst.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		if entry.MsgCount == 0 {
			return nil
		}
		msgIter, err := folder.GetMessageIterator()
		if err != nil {
			return fmt.Errorf("read fixture messages: %w", err)
		}
		for msgIter.Next() {
			msg := msgIter.Value()
			if pstreader.ExtractMessage(msg, entry.Path) == nil {
				continue
			}
			_, err := msg.GetAttachmentIterator()
			if errors.Is(err, pstlib.ErrTableContextNoRows) {
				count++
			}
		}
		return nil
	}), "walk folders")

	return count
}

// TestImportPst_EmptyAttachmentTableArchive imports a real PST containing a
// message flagged with attachments whose attachment table has no rows. Set
// MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE to its path to run it.
func TestImportPst_EmptyAttachmentTableArchive(t *testing.T) {
	pstPath := os.Getenv("MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE")
	if pstPath == "" {
		t.Skip("set MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE to a PST containing an empty attachment table")
	}
	requirements := require.New(t)
	assertions := assert.New(t)
	requirements.Positive(countEmptyAttachmentTables(t, pstPath), "archive has no empty attachment table")

	var logs bytes.Buffer
	st := openIntegrationStore(t)
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	requirements.NoError(err, "ImportPst")
	assertions.NotContains(logs.String(), "read attachments failed")
	assertions.Positive(summary.MessagesProcessed, "MessagesProcessed")
	assertions.False(summary.HardErrors, "HardErrors")
}

// TestImportPst_SupportPST_Idempotent verifies that re-importing the same PST
// skips all messages (content-hash deduplication).
func TestImportPst_SupportPST_Idempotent(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	}

	// First import.
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	requirements.NoError(err, "first ImportPst")
	requirements.NotZero(first.MessagesAdded, "first import added no messages")

	// Second import — everything should be skipped.
	second, err := ImportPst(t.Context(), st, pstPath, opts)
	requirements.NoError(err, "second ImportPst")
	assertions.Equal(first.MessagesAdded, second.MessagesSkipped,
		"second import skipped count should equal first import added count")
	assertions.Equal(int64(0), second.MessagesAdded, "second import: added")
}

func TestImportPst_DoesNotCheckpointPastHeaderRepairFailure(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	first, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "owner@example.test",
		NoResume:   true,
	})
	requirements.NoError(err)
	requirements.Zero(first.Errors)

	var failedID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT id FROM messages
		WHERE source_id = ? AND rfc822_message_id IS NOT NULL AND rfc822_message_id <> ''
		ORDER BY id LIMIT 1
	`, first.SourceID).Scan(&failedID))
	var laterMessages int
	requirements.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE source_id = ? AND id > ?`, first.SourceID, failedID,
	).Scan(&laterMessages))
	requirements.GreaterOrEqual(laterMessages, 2, "the failed repair must have a later batch")
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET metadata = '{' WHERE id = ?`, failedID)
	requirements.NoError(err)

	failed, err := importPstWithBatchSize(t.Context(), st, pstPath, PstImportOptions{
		Identifier:         "owner@example.test",
		NoResume:           true,
		CheckpointInterval: 1,
	}, 2)
	requirements.NoError(err)
	requirements.True(failed.HardErrors)
	requirements.Equal(int64(1), failed.Errors)

	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET metadata = NULL WHERE id = ?`, failedID)
	requirements.NoError(err)
	resumed, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier:         "owner@example.test",
		CheckpointInterval: 1,
	})
	requirements.NoError(err)
	requirements.True(resumed.WasResumed)

	var metadata string
	requirements.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COALESCE(metadata, '') FROM messages WHERE id = ?`, failedID,
	).Scan(&metadata))
	assertions.Contains(metadata, `"pst_thread_key"`)
}

// TestImportPst_SupportPST_CrossFolderLabels verifies that duplicate messages
// (same content in Drafts and Sent Messages) get both folder labels applied
// rather than being ingested twice.
func TestImportPst_SupportPST_CrossFolderLabels(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")

	// support.pst has 17 raw items but some subjects appear in both Drafts and
	// Sent Messages (duplicates). The total processed should equal all items.
	// Added + Skipped should equal processed (no items dropped).
	assert.Equal(t,
		summary.MessagesProcessed,
		summary.MessagesAdded+summary.MessagesSkipped+summary.MessagesUpdated,
		"accounting mismatch: added(%d)+skipped(%d)+updated(%d) != processed(%d)",
		summary.MessagesAdded, summary.MessagesSkipped, summary.MessagesUpdated, summary.MessagesProcessed)
}

// TestImportPst_SupportPST_SkipFolder verifies that --skip-folder correctly
// excludes the specified folder from import.
func TestImportPst_SupportPST_SkipFolder(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	// Skip Drafts (6 messages) — should only import Sent Messages (11).
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier:  "support@hackingteam.com",
		SkipFolders: []string{"Drafts"},
		NoResume:    true,
	})
	require.NoError(t, err, "ImportPst")

	// With Drafts skipped we process fewer messages. Some "Sent Messages" subjects
	// also appear in Drafts — but those aren't processed since Drafts is skipped.
	// At minimum we should have processed fewer than all 17.
	assert.Less(t, summary.MessagesProcessed, int64(17),
		"MessagesProcessed with Drafts skipped; expected < 17")
	assert.NotZero(t, summary.MessagesProcessed,
		"MessagesProcessed; Sent Messages should still be imported")
}

// TestImportPst_SupportPST_ContextCancelled verifies that cancelling mid-import
// saves a checkpoint and returns cleanly (no panic, no hang).
func TestImportPst_SupportPST_ContextCancelled(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	// Cancel immediately — this should cause ImportPst to abort early.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	summary, _ := ImportPst(ctx, st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})

	// Must not panic and must return a (possibly zero) summary.
	require.NotNil(t, summary, "ImportPst returned nil summary")
}

func TestImportPst_ContextCancellationResumesWithoutSkippingMessages(t *testing.T) {
	for _, tc := range []struct {
		name      string
		batchSize int
	}{
		{"inside a batch", 2},
		{"between batches", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			st := openIntegrationStore(t)
			pstPath := filepath.Join(pstTestdataDir, "support.pst")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var ingestCalls int
			interrupted, err := importPstWithBatchSize(ctx, st, pstPath, PstImportOptions{
				Identifier:         "owner@example.test",
				CheckpointInterval: 200,
				IngestFunc: func(
					ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string,
					labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
					log *slog.Logger,
				) error {
					ingestCalls++
					err := IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs,
						sourceMsgID, rawHash, raw, fallbackDate, log)
					if err == nil && ingestCalls == 1 {
						cancel()
					}
					return err
				},
			}, tc.batchSize)
			requirements.NoError(err, "an interrupted import reports through the summary, not an error")
			requirements.Equal(1, ingestCalls)
			requirements.Equal(int64(1), interrupted.MessagesAdded)

			resumed, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
				Identifier: "owner@example.test",
			})
			requirements.NoError(err)
			assertions.True(resumed.WasResumed)

			var messageCount int64
			requirements.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT COUNT(*) FROM messages WHERE source_id = ?`, interrupted.SourceID,
			).Scan(&messageCount))
			assertions.Equal(int64(17), messageCount)
		})
	}
}

// A folder traversal failure must not be reported as a successful import.
func TestImportPst_32BitPST(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "32-bit.pst")

	_, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
	})
	require.ErrorContains(t, err, "read subfolders")
}

// A cancel that lands after an existing message's header repair commits
// leaves the checkpoint at that message, so a resumed import never revisits
// it. Its folder label must be restored before the import stops.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportPst_CancelAfterHeaderRepairRestoresFolderLabel(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "owner@example.test"}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	requirements.NoError(err)
	requirements.Zero(first.Errors)

	db := st.DB()
	messageLabels := func() []string {
		rows, err := db.QueryContext(t.Context(), `
			SELECT ml.message_id || ':' || ml.label_id FROM message_labels ml
			JOIN messages m ON m.id = ml.message_id
			WHERE m.source_id = ? ORDER BY ml.message_id, ml.label_id`, first.SourceID)
		requirements.NoError(err)
		defer func() { requirements.NoError(rows.Close()) }()
		var labels []string
		for rows.Next() {
			var label string
			requirements.NoError(rows.Scan(&label))
			labels = append(labels, label)
		}
		requirements.NoError(rows.Err())
		return labels
	}
	want := messageLabels()
	requirements.NotEmpty(want)

	// Drop the folder labels the re-import must restore, and the header facts
	// whose repair is the commit the cancel waits for.
	_, err = db.ExecContext(t.Context(), `DELETE FROM message_labels
		WHERE message_id IN (SELECT id FROM messages WHERE source_id = ?)`, first.SourceID)
	requirements.NoError(err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE messages SET rfc822_message_id = NULL WHERE source_id = ?`, first.SourceID)
	requirements.NoError(err)

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var repaired int
		requirements.NoError(db.QueryRowContext(queryCtx, `SELECT COUNT(*) FROM messages
			WHERE source_id = ? AND rfc822_message_id IS NOT NULL`, first.SourceID).Scan(&repaired))
		return repaired > 0
	})

	interrupted, err := ImportPst(ctx, st, pstPath, opts)
	requirements.NoError(err, "an interrupted import reports through the summary, not an error")
	requirements.True(canceled(), "the cancel must land after a header repair commits")
	requirements.Less(interrupted.MessagesProcessed, first.MessagesProcessed, "the cancel must stop the import")

	resumed, err := ImportPst(t.Context(), st, pstPath, opts)
	requirements.NoError(err)
	requirements.True(resumed.WasResumed)
	assertions.Equal(want, messageLabels(), "every message must regain its folder labels")
}

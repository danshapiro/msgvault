package cmd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func saveImportPstState(t *testing.T) func() {
	t.Helper()
	prevSourceType := importPstSourceType
	prevSkipFolders := importPstSkipFolders
	prevNoResume := importPstNoResume
	prevCheckpointInterval := importPstCheckpointInterval
	prevNoAttachments := importPstNoAttachments
	prevMaxMessageBytes := importPstMaxMessageBytes
	return func() {
		importPstSourceType = prevSourceType
		importPstSkipFolders = prevSkipFolders
		importPstNoResume = prevNoResume
		importPstCheckpointInterval = prevCheckpointInterval
		importPstNoAttachments = prevNoAttachments
		importPstMaxMessageBytes = prevMaxMessageBytes
	}
}

func TestImportPstCmdHonorsMessageLimit(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportPstState(t))
	cfg := lifecycleTestConfig(t.TempDir())
	ctx := withStoreResolverConfig(t, cfg)
	path, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	require.NoError(t, err)
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstMaxMessageBytes = 1
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	assert.ErrorContains(t, importPstCmd.RunE(cmd, []string{"owner@example.test", path}), "import completed with")
}

func TestImportMboxCmdHonorsMessageLimit(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	previousLimit := importMboxMaxMessageBytes
	previousType := importMboxSourceType
	previousResume := importMboxNoResume
	t.Cleanup(func() {
		importMboxMaxMessageBytes = previousLimit
		importMboxSourceType = previousType
		importMboxNoResume = previousResume
	})
	dir := t.TempDir()
	ctx := withStoreResolverConfig(t, lifecycleTestConfig(dir))
	path := filepath.Join(dir, "messages.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From alice@example.com Mon Jan 1 00:00:00 2024\nSubject: hello\n\nbody\n"), 0600))
	importMboxSourceType = "mbox"
	importMboxNoResume = true
	importMboxMaxMessageBytes = 1
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	assert.ErrorContains(t, importMboxCmd.RunE(cmd, []string{"owner@example.test", path}), "import completed with")
}

func TestImportMessageLimitIsForwardedToDaemon(t *testing.T) {
	for _, cmd := range []*cobra.Command{importPstCmd, importMboxCmd} {
		t.Run(cmd.Name(), func(t *testing.T) {
			requirements := require.New(t)
			flag := cmd.Flags().Lookup("max-message-bytes")
			requirements.NotNil(flag)
			oldValue, oldChanged := flag.Value.String(), flag.Changed
			t.Cleanup(func() {
				assert.NoError(t, flag.Value.Set(oldValue))
				flag.Changed = oldChanged
			})
			requirements.NoError(cmd.Flags().Set("max-message-bytes", "4096"))
			args, err := daemonCLIArgsFromCobra(cmd, []string{"owner@example.test", "archive"})
			requirements.NoError(err)
			assert.Contains(t, args, "--max-message-bytes=4096")
		})
	}
}

func TestImportPstRunsPostSourceMigrationForEligibleSourceTypes(t *testing.T) {
	assertions := assert.New(t)
	requirements :=
		require.New(t)

	markDaemonCLISubprocessForTest(t)

	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())

	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	requirements.NoError(
		err, "create eligible email source")

	requirements.NoError(
		st.Close(), "close seed store")

	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	requirements.NoError(
		err, "pst fixture path")

	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	requirements.NoError(
		err, "import-pst")

	assertions.Contains(stdout.String(), "Import complete.", "stdout")

	st, err = store.Open(testCfg.DatabaseDSN())
	requirements.NoError(
		err, "open store after import")

	t.Cleanup(func() { _ = st.Close() })

	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	requirements.NoError(
		err, "ListAccountIdentities gmail")

	requirements.Len(emailIDs, 1, "post-source migration should run for eligible email sources")
	assertions.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")

	pstSources, err := st.GetSourcesByIdentifier("archive@example.com")
	requirements.NoError(
		err, "get imported source")

	requirements.Len(pstSources, 1, "imported source")
	assertions.Equal("pst", pstSources[0].SourceType, "imported source type")
	pstIDs, err := st.ListAccountIdentities(pstSources[0].ID)
	requirements.NoError(
		err, "ListAccountIdentities imported source")

	requirements.Len(pstIDs, 2, "eligible imported source should keep default and migrated identities")
	assertions.Equal("archive@example.com", pstIDs[0].Address, "default identity")
	assertions.Equal("account-identifier", pstIDs[0].SourceSignal, "default identity signal")
	assertions.Equal("legacy@example.com", pstIDs[1].Address, "migrated identity")
}

func TestRunPstPostImportMigrationsConfirmsDefaultIdentityBeforeHardErrorMigration(t *testing.T) {
	assertions := assert.New(t)
	requirements :=
		require.New(t)

	tmp := t.TempDir()
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	_ = testCtx

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())

	src, err := st.GetOrCreateSource("mbox", "archive@example.com")
	requirements.NoError(
		err, "create source")

	err = runPstPostImportMigrations(t.Context(), io.Discard, st, &importer.PstImportSummary{
		SourceID:   src.ID,
		HardErrors: true,
	}, "mbox", "archive@example.com", invocationFromContext(testCtx))
	requirements.NoError(
		err, "post-import migrations")

	ids, err := st.ListAccountIdentities(src.ID)
	requirements.NoError(
		err, "ListAccountIdentities")

	requirements.Len(ids, 2, "hard-error migration should not suppress the source identifier")
	assertions.Equal("archive@example.com", ids[0].Address, "default identity")
	assertions.Equal("account-identifier", ids[0].SourceSignal, "default identity signal")
	assertions.Equal("legacy@example.com", ids[1].Address, "migrated identity")
}

// cancelOnLogMessageHandler cancels once when a record with the given message
// is logged.
type cancelOnLogMessageHandler struct {
	slog.Handler

	message string
	cancel  context.CancelFunc
	once    sync.Once
}

func (*cancelOnLogMessageHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *cancelOnLogMessageHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == h.message {
		h.once.Do(h.cancel)
	}
	return nil
}

// An interrupted PST import still runs the post-import identity migration and
// prints its summary. If the migration ran on the cancelled context, it would
// fail, and the command would return that error without printing the summary
// or migrating the legacy identity.
func TestImportPstInterruptedRunsMigrationAndPrintsSummary(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	requirements.NoError(err, "create eligible email source")
	requirements.NoError(st.Close(), "close seed store")
	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	requirements.NoError(err, "pst fixture path")
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true

	// The importer logs this as it reaches the first folder, after the
	// source exists, so the import stops as an interrupt would.
	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	handler := &cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "processing folder", cancel: cancel}
	invocationFromContext(testCtx).logger = slog.New(handler)
	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	requirements.ErrorIs(ctx.Err(), context.Canceled, "the import must be interrupted")
	assertions.Contains(stdout.String(), "Import interrupted. Run again to resume.", "stdout")
	requirements.ErrorIs(err, context.Canceled, "import-pst")

	st, err = store.Open(testCfg.DatabaseDSN())
	requirements.NoError(err, "open store after import")
	t.Cleanup(func() { _ = st.Close() })
	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	requirements.NoError(err, "ListAccountIdentities gmail")
	requirements.Len(emailIDs, 1, "the post-import migration must run for the interrupted import")
	assertions.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")
}

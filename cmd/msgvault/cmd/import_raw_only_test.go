package cmd

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMboxCommandRetainsSelectedAttachmentOnlyInRaw(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	markDaemonCLISubprocessForTest(t)
	oldHashes, oldType, oldNoAttachments := importMboxRawOnlyHashes, importMboxSourceType, importMboxNoAttachments
	t.Cleanup(func() {
		importMboxRawOnlyHashes, importMboxSourceType, importMboxNoAttachments = oldHashes, oldType, oldNoAttachments
	})
	cfg := lifecycleTestConfig(t.TempDir())
	raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{SenderEmail: "sender@example.test", BodyText: "synthetic body"}, []pstreader.AttachmentEntry{
		{Filename: "raw-only.bin", Content: []byte("synthetic selected bytes")},
		{Filename: "accessible.bin", Content: []byte("ordinary bytes")},
	})
	require.NoError(err)
	path := filepath.Join(t.TempDir(), "synthetic.mbox")
	require.NoError(os.WriteFile(path, append([]byte("From sender@example.test Mon Jan 1 00:00:00 2024\n"), raw...), 0600))
	importMboxRawOnlyHashes = []string{fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic selected bytes")))}
	importMboxSourceType, importMboxNoAttachments = "mbox", false
	cmd := &cobra.Command{}
	cmd.SetContext(withStoreResolverConfig(t, cfg))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.NoError(importMboxCmd.RunE(cmd, []string{"owner@example.test", path}))
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	defer func() { _ = st.Close() }()
	var filename string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT filename FROM attachments`).Scan(&filename))
	assert.Equal("accessible.bin", filename)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM attachments`).Scan(&count))
	assert.Equal(1, count)
}

func TestImportRawOnlyHashesForwardToDaemonAndValidateBeforeOpening(t *testing.T) {
	for _, command := range []*cobra.Command{importPstCmd, importMboxCmd} {
		t.Run(command.Name(), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			flag := command.Flags().Lookup("raw-only-attachment-sha256")
			require.NotNil(flag)
			previous, err := command.Flags().GetStringSlice(flag.Name)
			require.NoError(err)
			changed := flag.Changed
			slice, ok := flag.Value.(interface{ Replace(values []string) error })
			require.True(ok)
			t.Cleanup(func() {
				require.NoError(slice.Replace(previous))
				flag.Changed = changed
			})
			hash := strings.Repeat("a", 64)
			require.NoError(command.Flags().Set(flag.Name, hash))
			args, err := daemonCLIArgsFromCobra(command, []string{"owner@example.test", "archive"})
			require.NoError(err)
			assert.Contains(args, "--raw-only-attachment-sha256="+hash)
			require.NoError(command.Flags().Set(flag.Name, "invalid"))
			assert.ErrorContains(command.RunE(&cobra.Command{}, []string{"owner@example.test", "missing"}), "raw-only attachment SHA256")
		})
	}
}

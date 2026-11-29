package importer

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

func TestMboxRawOnlyHashesPreserveTenOccurrencesAndBody(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	var attachments []pstreader.AttachmentEntry
	var hashes []string
	for i := range 9 {
		content := []byte(fmt.Sprintf("synthetic raw-only payload %d", i))
		attachments = append(attachments, pstreader.AttachmentEntry{Filename: fmt.Sprintf("sample-%d.bin", i), Content: content})
		hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256(content)))
	}
	attachments = append(attachments, attachments[0], pstreader.AttachmentEntry{Filename: "accessible.bin", Content: []byte("ordinary synthetic bytes")})
	raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{
		SenderEmail: "sender@example.test", Subject: "Synthetic raw-only import",
		BodyText: "start\r\nFrom sender@example.test Mon Jan 1 00:00:00 2024\r\n>From preserved body\r\nend",
	}, attachments)
	require.NoError(err)
	mboxrd := regexp.MustCompile(`(?m)^(>*From )`).ReplaceAll(raw, []byte(">$1"))
	path := filepath.Join(t.TempDir(), "synthetic.mbox")
	require.NoError(os.WriteFile(path, append([]byte("From sender@example.test Mon Jan 1 00:00:00 2024\n"), mboxrd...), 0600))
	dest := t.TempDir()
	summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{
		Identifier: "owner@example.test", AttachmentsDir: dest, RawOnlyAttachmentSHA256: hashes,
	})
	require.NoError(err)
	assert.False(summary.HardErrors)
	assert.Equal(int64(1), summary.MessagesAdded)
	var id, count int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, attachment_count FROM messages`).Scan(&id, &count))
	assert.Equal(int64(1), count)
	stored, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	assert.Equal(raw, stored, "raw MIME retains all original parts and mboxrd body bytes")
	parsed, err := msgmime.Parse(stored)
	require.NoError(err)
	require.Len(parsed.Attachments, 11)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Contains(body, "\r\nFrom sender@example.test")
	assert.Contains(body, "\r\n>From preserved body")
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), id)
	require.NoError(err)
	require.Len(refs, 1)
	assert.Equal("accessible.bin", refs[0].Filename)
	content, err := os.ReadFile(filepath.Join(dest, refs[0].StoragePath))
	require.NoError(err)
	assert.Equal([]byte("ordinary synthetic bytes"), content)
	var files int
	require.NoError(filepath.WalkDir(dest, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files++
		}
		return err
	}))
	assert.Equal(1, files, "matching contents must never be written to separate files")
}

func TestPstRawOnlyHashUsesRealImportPath(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	baseline := openIntegrationStore(t)
	_, err := ImportPst(t.Context(), baseline, path, PstImportOptions{Identifier: "owner@example.test", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	var hash, storagePath string
	require.NoError(baseline.DB().QueryRowContext(t.Context(), `SELECT content_hash, storage_path FROM attachments LIMIT 1`).Scan(&hash, &storagePath))
	st := openIntegrationStore(t)
	dest := t.TempDir()
	summary, err := ImportPst(t.Context(), st, path, PstImportOptions{
		Identifier: "owner@example.test", AttachmentsDir: dest, RawOnlyAttachmentSHA256: []string{strings.ToUpper(hash)},
	})
	require.NoError(err)
	assert.False(summary.HardErrors)
	var excluded int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM attachments WHERE content_hash = ?`, hash).Scan(&excluded))
	assert.Zero(excluded)
	_, err = os.Stat(filepath.Join(dest, storagePath))
	require.ErrorIs(err, os.ErrNotExist)
	var raws [][]byte
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(rows.Err())
	require.NoError(rows.Close())
	for _, id := range ids {
		raw, err := st.GetMessageRawContext(t.Context(), id)
		require.NoError(err)
		raws = append(raws, raw)
	}
	found := false
	for _, raw := range raws {
		parsed, err := msgmime.Parse(raw)
		require.NoError(err)
		for _, attachment := range parsed.Attachments {
			found = found || attachment.ContentHash == hash
		}
	}
	assert.True(found, "excluded content remains inside archived MIME")
}

func TestRawOnlyHashesRejectInvalidOptionsBeforeSourceWrites(t *testing.T) {
	for _, hash := range []string{"", "not-a-hash", strings.Repeat("g", 64), strings.Repeat("a", 63)} {
		t.Run(fmt.Sprintf("value-%q", hash), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := openIntegrationStore(t)
			_, err := ImportMbox(t.Context(), st, "missing.mbox", MboxImportOptions{
				Identifier: "owner@example.test", RawOnlyAttachmentSHA256: []string{hash},
			})
			require.ErrorContains(err, "raw-only attachment SHA256")
			_, err = ImportPst(t.Context(), st, "missing.pst", PstImportOptions{
				Identifier: "owner@example.test", RawOnlyAttachmentSHA256: []string{hash},
			})
			require.ErrorContains(err, "raw-only attachment SHA256")
			var sources int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sources`).Scan(&sources))
			assert.Zero(sources)
		})
	}
}

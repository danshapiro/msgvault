package importer

import (
	"encoding/binary"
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
	msgmime "go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

// The charset sniffer examines only the beginning of the HTML. Search and the
// archived MIME must instead reflect the entire valid UTF-8 source.
func TestPSTUndeclaredHTMLUTF8AfterSniffWindowSurvivesIngestion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	requirements.True(st.FTS5Available())
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	requirements.NoError(err)
	html := []byte("<html><body>" + strings.Repeat("ordinary prefix ", 90) + "café uniquefindable</body></html>")
	entry := pstreader.ExtractMessage(&pstlib.Message{Identifier: 125, Properties: &properties.Message{}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
		{ID: 0x1013, Type: pstlib.PropertyTypeBinary, Data: html},
	}}}, "Inbox")
	requirements.NotNil(entry)
	requirements.NoError(entry.BodyError)
	assertions.Contains(entry.BodyHTML, "café uniquefindable")
	assertions.NotContains(entry.BodyHTML, "cafÃ©")
	requirements.NotNil(entry.RawHTMLAttachment)
	assertions.Equal(html, entry.RawHTMLAttachment.Content)
	raw, err := pstreader.BuildRFC5322(entry, nil)
	requirements.NoError(err)
	dir := t.TempDir()
	requirements.NoError(pstMessageIngester(nil)(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-undeclared-utf8", "hash", raw, time.Time{}, slog.Default()))
	results, total, err := st.SearchMessages("uniquefindable", 0, 10)
	requirements.NoError(err)
	requirements.Equal(int64(1), total)
	requirements.Len(results, 1)
	accented, total, err := st.SearchMessages("café", 0, 10)
	requirements.NoError(err)
	requirements.Equal(int64(1), total)
	requirements.Len(accented, 1)
	assertions.Equal(results[0].ID, accented[0].ID)
	body, err := st.GetMessageBodyText(t.Context(), results[0].ID)
	requirements.NoError(err)
	assertions.Contains(body, "café uniquefindable")
	stored, err := st.GetMessageRaw(results[0].ID)
	requirements.NoError(err)
	parsed, err := msgmime.Parse(stored)
	requirements.NoError(err)
	assertions.Contains(parsed.BodyHTML, "café uniquefindable")
	requirements.Len(parsed.Attachments, 1)
	assertions.Equal("original-pst-html.bin", parsed.Attachments[0].Filename)
	assertions.Equal(html, parsed.Attachments[0].Content)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), results[0].ID)
	requirements.NoError(err)
	requirements.Len(refs, 1)
	storedBytes, err := os.ReadFile(filepath.Join(dir, refs[0].StoragePath))
	requirements.NoError(err)
	assertions.Equal(html, storedBytes)
}

// When neither HTML nor plain text can be decoded, both original body
// properties must remain available after normal message ingestion.
func TestPSTUndecodableHTMLAndRTFSurviveIngestion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	requirements.NoError(err)
	html := []byte("<meta charset=x-unknown><p>raw \xff html</p>\x00")
	rtfText := []byte(`{\rtf1\ansi original text}`)
	rtf := make([]byte, 16+len(rtfText))
	binary.LittleEndian.PutUint32(rtf[0:4], uint32(len(rtf)-4))
	binary.LittleEndian.PutUint32(rtf[4:8], uint32(len(rtfText)))
	copy(rtf[8:12], "MELA") // An uncompressed MS-OXRTFCP payload.
	copy(rtf[16:], rtfText)
	entry := pstreader.ExtractMessage(&pstlib.Message{Identifier: 126, Properties: &properties.Message{}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
		{ID: 0x1013, Type: pstlib.PropertyTypeBinary, Data: html},
		{ID: 0x1009, Type: pstlib.PropertyTypeBinary, Data: rtf},
	}}}, "Inbox")
	requirements.NotNil(entry)
	requirements.NoError(entry.BodyError)
	ordinary := []byte("ordinary attachment")
	raw, err := pstreader.BuildRFC5322(entry, []pstreader.AttachmentEntry{{Filename: "ordinary.txt", MIMEType: "text/plain", Content: ordinary}})
	requirements.NoError(err)
	dir := t.TempDir()
	requirements.NoError(pstMessageIngester(nil)(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-html-rtf", "hash", raw, time.Time{}, slog.Default()))
	var messageID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-html-rtf").Scan(&messageID))
	stored, err := st.GetMessageRaw(messageID)
	requirements.NoError(err)
	parsed, err := msgmime.Parse(stored)
	requirements.NoError(err)
	assertions.Contains(parsed.BodyText, "original text")
	assertions.Empty(parsed.BodyHTML)
	want := map[string][]byte{
		"original-pst-html.bin":           html,
		"original-pst-rtf-compressed.bin": rtf,
		"ordinary.txt":                    ordinary,
	}
	requirements.Len(parsed.Attachments, len(want))
	for _, attachment := range parsed.Attachments {
		content, ok := want[attachment.Filename]
		requirements.True(ok, "unexpected attachment %q", attachment.Filename)
		assertions.Equal(content, attachment.Content)
	}
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), messageID)
	requirements.NoError(err)
	requirements.Len(refs, len(want))
	for _, ref := range refs {
		content, ok := want[ref.Filename]
		requirements.True(ok, "unexpected stored attachment %q", ref.Filename)
		storedBytes, readErr := os.ReadFile(filepath.Join(dir, ref.StoragePath))
		requirements.NoError(readErr)
		assertions.Equal(content, storedBytes)
	}
}

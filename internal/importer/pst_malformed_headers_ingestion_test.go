package importer

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"mime"
	"net/mail"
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

// A malformed leading line must not make MIME readers treat the whole message,
// including the encoded attachments, as plain text.
func TestPSTMalformedTransportHeadersSurviveIngestion(t *testing.T) {
	for _, tc := range []struct {
		name, leading, trailing string
	}{
		{name: "colonless leading line", leading: "Malformed original header line\r\n"},
		{name: "orphan folded line", leading: "\tOrphan original continuation\r\n"},
		{name: "invalid field name", leading: "Invalid header name: source data\r\n"},
		{name: "embedded separator and trailing data", trailing: "\r\nOriginal trailing data\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			st := openIntegrationStore(t)
			src, err := st.GetOrCreateSource("pst", "owner@example.test")
			requirements.NoError(err)
			headers := tc.leading + "From: Original Sender <sender@example.test>\r\n" +
				"To: recipient@example.test\r\nDate: Mon, 01 Jan 2024 12:00:00 +0000\r\n" +
				"Subject: Malformed header recovery\r\n" + tc.trailing
			rtf := pstTestMELA([]byte(`{\rtf1\ansi Original RTF text searchablertfmessage}`))
			entry := pstreader.ExtractMessage(&pstlib.Message{
				Identifier: 123, Properties: &properties.Message{TransportMessageHeaders: &headers},
				PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
					{ID: 0x1009, Type: pstlib.PropertyTypeBinary, Data: rtf},
				}},
			}, "Inbox")
			requirements.NotNil(entry)
			requirements.NoError(entry.HeaderError)
			requirements.NoError(entry.BodyError)
			requirements.NotNil(entry.RawRTFAttachment)
			assertions.Contains(entry.BodyText, "searchablertfmessage")
			original := []byte{0, 0xff, 1, 2, 3, '\n'}
			raw, err := pstreader.BuildRFC5322(entry, []pstreader.AttachmentEntry{{Filename: "ordinary.bin", MIMEType: "application/octet-stream", Content: original}})
			requirements.NoError(err)

			// net/mail rejects malformed field names and misplaced continuations,
			// while the MIME parser exercises multipart body/attachment decoding.
			message, err := mail.ReadMessage(bytes.NewReader(raw))
			requirements.NoError(err)
			mediaType, _, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
			requirements.NoError(err)
			assertions.Equal("multipart/mixed", mediaType)
			encoded := strings.Join(strings.Fields(message.Header.Get("X-Msgvault-Original-Transport-Headers")), "")
			preserved, err := base64.RawURLEncoding.DecodeString(encoded)
			requirements.NoError(err)
			assertions.Equal([]byte(headers), preserved)
			parsed, err := msgmime.Parse(raw)
			requirements.NoError(err)
			requirements.Len(parsed.From, 1)
			assertions.Equal("sender@example.test", parsed.From[0].Email)
			requirements.Len(parsed.To, 1)
			assertions.Equal("recipient@example.test", parsed.To[0].Email)
			assertions.Contains(parsed.BodyText, "searchablertfmessage")
			want := map[string][]byte{"original-pst-rtf-compressed.bin": rtf, "ordinary.bin": original}
			requirements.Len(parsed.Attachments, len(want))
			for _, attachment := range parsed.Attachments {
				expected, ok := want[attachment.Filename]
				requirements.True(ok)
				assertions.Equal(expected, attachment.Content)
			}

			dir := t.TempDir()
			for range 2 {
				requirements.NoError(pstMessageIngester(nil)(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-malformed-header", "hash", raw, time.Time{}, slog.Default()))
			}
			var id, count int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-malformed-header").Scan(&id))
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-malformed-header").Scan(&count))
			assertions.Equal(int64(1), count)
			stored, err := st.GetMessageRaw(id)
			requirements.NoError(err)
			assertions.Equal(raw, stored)
			results, total, err := st.SearchMessages("searchablertfmessage", 0, 10)
			requirements.NoError(err)
			requirements.Equal(int64(1), total)
			requirements.Len(results, 1)
			assertions.Equal(id, results[0].ID)
			assertions.Equal("sender@example.test", results[0].FromEmail)
			refs, err := st.MessageMIMEAttachmentsContext(t.Context(), id)
			requirements.NoError(err)
			requirements.Len(refs, len(want))
			for _, ref := range refs {
				expected, ok := want[ref.Filename]
				requirements.True(ok)
				content, err := os.ReadFile(filepath.Join(dir, ref.StoragePath))
				requirements.NoError(err)
				assertions.Equal(expected, content)
			}
		})
	}
}

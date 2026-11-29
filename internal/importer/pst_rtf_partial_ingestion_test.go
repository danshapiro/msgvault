package importer

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

// Text omitted from the searchable body must produce a warning while the
// useful text and original RTF remain available through the archive.
func TestPSTPartialRTFRecoverySurvivesIngestion(t *testing.T) {
	for _, tc := range []struct {
		name, body, omitted string
	}{
		{"footnote", `{\rtf1\ansi searchablemain {\footnote unindexedfootnote}}`, "unindexedfootnote"},
		{"shape text", `{\rtf1\ansi searchablemain {\shp{\shptxt unindexedshape}}}`, "unindexedshape"},
		{"header", `{\rtf1\ansi searchablemain {\header unindexedheader}}`, "unindexedheader"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			st := openIntegrationStore(t)
			src, err := st.GetOrCreateSource("pst", "owner@example.test")
			requirements.NoError(err)
			rtf := pstTestMELA([]byte(tc.body))
			entry := pstreader.ExtractMessage(&pstlib.Message{
				Identifier: 123,
				Properties: &properties.Message{},
				PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
					{ID: 0x1009, Type: pstlib.PropertyTypeBinary, Data: rtf},
				}},
			}, "Inbox")
			requirements.NotNil(entry)
			requirements.NoError(entry.BodyError)
			requirements.Error(entry.RTFWarning, "omitted visible content must be reported")
			assertions.Contains(entry.BodyText, "searchablemain")
			assertions.NotContains(entry.BodyText, tc.omitted)
			requirements.NotNil(entry.RawRTFAttachment)
			assertions.Equal(rtf, entry.RawRTFAttachment.Content)

			raw, err := pstreader.BuildRFC5322(entry, nil)
			requirements.NoError(err)
			dir := t.TempDir()
			requirements.NoError(pstMessageIngester(nil)(t.Context(), st, src.ID, src.Identifier, dir, nil,
				"pst-partial-rtf", "hash", raw, time.Time{}, slog.Default()))
			results, total, err := st.SearchMessages("searchablemain", 0, 10)
			requirements.NoError(err)
			requirements.Equal(int64(1), total)
			requirements.Len(results, 1)
			body, err := st.GetMessageBodyText(t.Context(), results[0].ID)
			requirements.NoError(err)
			assertions.Contains(body, "searchablemain")
			assertions.NotContains(body, tc.omitted)
			_, total, err = st.SearchMessages(tc.omitted, 0, 10)
			requirements.NoError(err)
			assertions.Zero(total)
			stored, err := st.GetMessageRaw(results[0].ID)
			requirements.NoError(err)
			parsed, err := msgmime.Parse(stored)
			requirements.NoError(err)
			requirements.Len(parsed.Attachments, 1)
			assertions.Equal("original-pst-rtf-compressed.bin", parsed.Attachments[0].Filename)
			assertions.Equal(rtf, parsed.Attachments[0].Content)
			refs, err := st.MessageMIMEAttachmentsContext(t.Context(), results[0].ID)
			requirements.NoError(err)
			requirements.Len(refs, 1)
			storedRTF, err := os.ReadFile(filepath.Join(dir, refs[0].StoragePath))
			requirements.NoError(err)
			assertions.Equal(rtf, storedRTF)
		})
	}
}

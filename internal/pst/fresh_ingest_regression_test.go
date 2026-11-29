package pst_test

import (
	"bytes"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

func TestFreshPSTPreservesDecodedDate(t *testing.T) {
	want := time.Date(2004, 5, 6, 7, 8, 9, 0, time.UTC)
	decoded := want.UnixNano()
	entry := pstreader.ExtractMessage(&pstlib.Message{Properties: &properties.Message{ClientSubmitTime: &decoded}}, "Inbox")
	require.NotNil(t, entry)
	assert.Equal(t, want, entry.SentAt)
}

func TestFreshPSTMalformedTransportKeepsAttachments(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	attachment := []byte{0, 255, 1, 2, 3}
	raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{
		TransportHeaders: "Malformed preamble\r\nFrom: sender@example.test\r\nSubject: Synthetic preservation\r\n",
		BodyText:         "searchable message",
	}, []pstreader.AttachmentEntry{{Filename: "sample.bin", Content: attachment}})
	requirements.NoError(err)
	parsed, err := msgmime.Parse(raw)
	requirements.NoError(err)
	requirements.Len(parsed.Attachments, 1)
	assertions.True(bytes.Equal(attachment, parsed.Attachments[0].Content))
	assertions.Contains(parsed.BodyText, "searchable message")
}

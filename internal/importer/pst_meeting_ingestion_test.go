package importer

import (
	"database/sql"
	"encoding/binary"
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

// A meeting request is decoded as an Appointment by go-pst even when its
// underlying MAPI properties describe a message. Exercise its real extraction,
// MIME construction, ingest, replay and reply resolution with synthetic data.
func TestPSTMeetingRequestIngestionAndReplay(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	requirements.NoError(err)
	dir := t.TempDir()
	date := time.Date(2024, 1, 2, 15, 4, 5, 0, time.UTC)
	filetime := make([]byte, 8)
	binary.LittleEndian.PutUint64(filetime, uint64(date.Unix()+11644473600)*10000000)
	string8 := func(id uint16, value string) pstlib.Property {
		return pstlib.Property{ID: id, Type: pstlib.PropertyTypeString8, Data: append([]byte(value), 0)}
	}
	calendar := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:meeting@example.test\r\nDTSTART:20240104T150000Z\r\nDTEND:20240104T160000Z\r\nSUMMARY:Synthetic meeting\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	evidence := []byte("synthetic meeting attachment")
	parentID := "<parent@example.test>"
	replyID := "<request@example.test>"
	headers := "From: Organizer <organizer@example.test>\r\nTo: Attendee <attendee@example.test>\r\nCc: observer@example.test\r\nDate: Tue, 02 Jan 2024 15:04:05 +0000\r\nSubject: Synthetic meeting request\r\n"
	msg := &pstlib.Message{Identifier: 123, Properties: &properties.Appointment{}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
		string8(0x001a, "IPM.Schedule.Meeting.Request"),
		string8(0x007d, headers),
		string8(0x1000, "Meeting request body uniquemeetingtext"),
		string8(0x1035, replyID),
		string8(0x1042, parentID),
		{ID: 0x0039, Type: pstlib.PropertyTypeTime, Data: filetime},
	}}}
	entry := pstreader.ExtractMessage(msg, "Inbox")
	requirements.NotNil(entry)
	requirements.NoError(entry.HeaderError)
	requirements.NoError(entry.BodyError)
	requirements.NoError(entry.DateError)
	assertions.Equal(date, entry.SentAt)
	attachments := []pstreader.AttachmentEntry{
		{Filename: "invite.ics", MIMEType: "text/calendar", Content: calendar},
		{Filename: "agenda.txt", MIMEType: "text/plain", Content: evidence},
	}
	raw, err := pstreader.BuildRFC5322(entry, attachments)
	requirements.NoError(err)
	parsed, err := msgmime.Parse(raw)
	requirements.NoError(err)
	requirements.Len(parsed.From, 1)
	assertions.Equal("organizer@example.test", parsed.From[0].Email)
	requirements.Len(parsed.To, 1)
	assertions.Equal("attendee@example.test", parsed.To[0].Email)
	requirements.Len(parsed.Cc, 1)
	assertions.Equal("observer@example.test", parsed.Cc[0].Email)
	assertions.Contains(parsed.BodyText, "uniquemeetingtext")
	assertions.Equal(date, parsed.Date)
	assertions.True(parsed.HasCalendarPart)
	requirements.Len(parsed.Attachments, 2)
	assertions.Equal(calendar, parsed.Attachments[0].Content)
	assertions.Equal(evidence, parsed.Attachments[1].Content)

	ingest := pstMessageIngester(nil)
	sourceID := "pst-synthetic-123"
	for range 2 {
		requirements. // The same source identity cannot create a second message.
				NoError(ingest(t.Context(), st, src.ID, src.Identifier, dir, nil, sourceID, "request-hash", raw, entry.FallbackDate(time.Now()), slog.Default()))
	}
	var messageID, count int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, sourceID).Scan(&messageID))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, sourceID).Scan(&count))
	assertions.Equal(int64(1), count)
	stored, err := st.GetMessageRaw(messageID)
	requirements.NoError(err)
	assertions.Equal(raw, stored)
	body, err := st.GetMessageBodyText(t.Context(), messageID)
	requirements.NoError(err)
	assertions.Contains(body, "uniquemeetingtext")
	results, total, err := st.SearchMessages("uniquemeetingtext", 0, 10)
	requirements.NoError(err)
	requirements.Equal(int64(1), total)
	requirements.Len(results, 1)
	assertions.Equal(messageID, results[0].ID)
	assertions.Equal("organizer@example.test", results[0].FromEmail)
	assertions.Equal(date, results[0].SentAt.UTC())
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), messageID)
	requirements.NoError(err)
	requirements.Len(refs, 2)
	expected := map[string][]byte{"invite.ics": calendar, "agenda.txt": evidence}
	for _, ref := range refs {
		want, ok := expected[ref.Filename]
		requirements.True(ok)
		data, err := os.ReadFile(filepath.Join(dir, ref.StoragePath))
		requirements.NoError(err)
		assertions.Equal(want, data)
	}

	// Insert the referenced parent after the meeting request, then finish the
	// import as the real PST path does and verify reply resolution.
	parentRaw := []byte("From: parent@example.test\r\nMessage-ID: " + parentID + "\r\nSubject: parent\r\n\r\nparent body")
	requirements.NoError(ingest(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-synthetic-parent", "parent-hash", parentRaw, date, slog.Default()))
	var parentDBID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-synthetic-parent").Scan(&parentDBID))
	requirements.NoError(finishPstThreads(t.Context(), st, src.ID))
	var replyTo sql.NullInt64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT reply_to_message_id FROM messages WHERE id = ?`, messageID).Scan(&replyTo))
	requirements.True(replyTo.Valid)
	assertions.Equal(parentDBID, replyTo.Int64)
}

func TestPSTMeetingRequestSynthesizesHeadersFromSourceProperties(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	date := time.Date(2024, 2, 3, 10, 30, 0, 0, time.UTC)
	filetime := make([]byte, 8)
	binary.LittleEndian.PutUint64(filetime, uint64(date.Unix()+11644473600)*10000000)
	string8 := func(id uint16, value string) pstlib.Property {
		return pstlib.Property{ID: id, Type: pstlib.PropertyTypeString8, Data: append([]byte(value), 0)}
	}
	msg := &pstlib.Message{Properties: &properties.Appointment{}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
		string8(0x001a, "IPM.Schedule.Meeting.Request"),
		string8(0x0c1a, "Organizer"),
		string8(0x0c1e, "SMTP"),
		string8(0x0c1f, "organizer@example.test"),
		string8(0x0037, "Meeting subject"),
		string8(0x1000, "Original meeting text"),
		{ID: 0x0039, Type: pstlib.PropertyTypeTime, Data: filetime},
	}}}
	entry := pstreader.ExtractMessage(msg, "Inbox")
	requirements.NotNil(entry)
	requirements.NoError(entry.HeaderError)
	requirements.NoError(entry.BodyError)
	requirements.NoError(entry.DateError)
	raw, err := pstreader.BuildRFC5322(entry, nil)
	requirements.NoError(err)
	parsed, err := msgmime.Parse(raw)
	requirements.NoError(err)
	requirements.Len(parsed.From, 1)
	assertions.Equal("organizer@example.test", parsed.From[0].Email)
	assertions.Equal("Meeting subject", parsed.Subject)
	assertions.Equal(date, parsed.Date)
	assertions.Contains(parsed.BodyText, "Original meeting text")
}

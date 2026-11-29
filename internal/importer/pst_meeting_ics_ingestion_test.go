package importer

import (
	"encoding/binary"
	"encoding/json"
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
	msgmime "go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

func TestPSTGeneratedCalendarSurvivesIngestionAndReplay(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	requirements.NoError(err)
	filetime := func(value time.Time) []byte {
		data := make([]byte, 8)
		binary.LittleEndian.PutUint64(data, uint64(value.Unix()+11644473600)*10000000)
		return data
	}
	str := func(id uint16, value string) pstlib.Property {
		return pstlib.Property{ID: id, Type: pstlib.PropertyTypeString8, Data: append([]byte(value), 0)}
	}
	start := time.Date(2024, time.March, 4, 15, 30, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	sent := start.Add(-time.Hour)
	named := &pstlib.NameToIDMap{NameToID: map[int]int{
		int(pstlib.PropertySetAppointment)<<32 | 0x820d: 0x8001,
		int(pstlib.PropertySetAppointment)<<32 | 0x820e: 0x8002,
		int(pstlib.PropertySetAppointment)<<32 | 0x8208: 0x8003,
	}}
	msg := &pstlib.Message{Identifier: 321, Properties: &properties.Appointment{}, File: &pstlib.File{NameToIDMap: named}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{
		str(0x001a, "IPM.Schedule.Meeting.Request"),
		str(0x0037, "Synthetic meeting"),
		str(0x1000, "Original body searchablemeeting"),
		str(0x007d, "From: Organizer <organizer@example.test>\r\nTo: attendee@example.test\r\nDate: Mon, 04 Mar 2024 14:30:00 +0000\r\n"),
		{ID: 0x0039, Type: pstlib.PropertyTypeTime, Data: filetime(sent)},
		{ID: 0x8001, Type: pstlib.PropertyTypeTime, Data: filetime(start)},
		{ID: 0x8002, Type: pstlib.PropertyTypeTime, Data: filetime(end)},
		str(0x8003, "Conference Room"),
		{ID: 0x8004, Type: pstlib.PropertyTypeBinary, Data: []byte{0, 1, 0xfe, 0xff}},
	}}}
	entry := pstreader.ExtractMessage(msg, "Inbox")
	requirements.NotNil(entry)
	requirements.NoError(entry.HeaderError)
	requirements.NoError(entry.BodyError)
	requirements.NoError(entry.DateError)
	entry.PSTArchiveID = "synthetic-archive"
	ordinary := fixtureMeetingTestAttachment(t)
	ordinaryAttachments := []pstreader.AttachmentEntry{ordinary}
	raw, err := pstreader.BuildRFC5322(entry, ordinaryAttachments)
	requirements.NoError(err)
	before, err := msgmime.Parse(raw)
	requirements.NoError(err)
	requirements.True(before.HasCalendarPart)
	requirements.Len(before.From, 1)
	assertions.Equal("organizer@example.test", before.From[0].Email)
	assertions.Contains(before.BodyText, "Original body searchablemeeting")
	parts := map[string]msgmime.Attachment{}
	for _, a := range before.Attachments {
		parts[a.Filename] = a
	}
	requirements.Contains(parts, ordinary.Filename)
	assertions.Equal(ordinary.Content, parts[ordinary.Filename].Content)
	requirements.Contains(parts, "meeting.ics")
	assertions.Equal("text/calendar", parts["meeting.ics"].ContentType)
	ics := string(parts["meeting.ics"].Content)
	assertions.Contains(ics, "BEGIN:VCALENDAR\r\n")
	assertions.Contains(ics, "BEGIN:VEVENT\r\n")
	assertions.Contains(ics, "DTSTART:20240304T153000Z\r\n")
	assertions.Contains(ics, "DTEND:20240304T163000Z\r\n")
	assertions.Contains(ics, "LOCATION:Conference Room\r\n")
	assertions.Contains(ics, "SUMMARY:Synthetic meeting\r\n")
	assertions.NotContains(ics, "RRULE:")
	assertions.NotContains(ics, "ATTENDEE")
	uid := calendarTestUID(ics)
	requirements.NotEmpty(uid)
	requirements.Contains(parts, "pst-meeting-properties.json")
	var facts struct {
		Properties []struct {
			ID    uint16 `json:"property_id"`
			Value []byte `json:"value_base64"`
		} `json:"named_properties"`
	}
	requirements.NoError(json.Unmarshal(parts["pst-meeting-properties.json"].Content, &facts))
	requirements.Len(facts.Properties, 4)
	assertions.Equal([]byte{0, 1, 0xfe, 0xff}, facts.Properties[3].Value)

	// The same archive and entry must give a stable UID, while an otherwise
	// identical entry from another archive must not collide.
	secondRaw, err := pstreader.BuildRFC5322(entry, ordinaryAttachments)
	requirements.NoError(err)
	second, err := msgmime.Parse(secondRaw)
	requirements.NoError(err)
	assertions.Equal(uid, calendarTestAttachmentUID(second.Attachments))
	entry.PSTArchiveID = "other-synthetic-archive"
	otherRaw, err := pstreader.BuildRFC5322(entry, nil)
	requirements.NoError(err)
	other, err := msgmime.Parse(otherRaw)
	requirements.NoError(err)
	otherUID := calendarTestAttachmentUID(other.Attachments)
	requirements.NotEmpty(otherUID)
	assertions.NotEqual(uid, otherUID)

	// Replay with the original source identity must retain one message and
	// preserve all three attachment contents on disk.
	dir := t.TempDir()
	for range 2 {
		requirements.NoError(pstMessageIngester(nil)(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-synthetic-archive-321", "hash", raw, time.Time{}, slog.Default()))
	}
	var id, count int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-synthetic-archive-321").Scan(&id))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?`, src.ID, "pst-synthetic-archive-321").Scan(&count))
	assertions.Equal(int64(1), count)
	body, err := st.GetMessageBodyText(t.Context(), id)
	requirements.NoError(err)
	assertions.Contains(body, "Original body searchablemeeting")
	results, total, err := st.SearchMessages("searchablemeeting", 0, 10)
	requirements.NoError(err)
	requirements.Equal(int64(1), total)
	requirements.Len(results, 1)
	assertions.Equal(id, results[0].ID)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), id)
	requirements.NoError(err)
	requirements.Len(refs, 3)
	for _, ref := range refs {
		part, ok := parts[ref.Filename]
		requirements.True(ok)
		stored, err := os.ReadFile(filepath.Join(dir, ref.StoragePath))
		requirements.NoError(err)
		assertions.Equal(part.Content, stored)
	}
}

func calendarTestAttachmentUID(attachments []msgmime.Attachment) string {
	for _, item := range attachments {
		if item.Filename == "meeting.ics" {
			return calendarTestUID(string(item.Content))
		}
	}
	return ""
}

func calendarTestUID(body string) string {
	body = strings.ReplaceAll(body, "\r\n ", "")
	for line := range strings.SplitSeq(body, "\r\n") {
		if value, ok := strings.CutPrefix(line, "UID:"); ok {
			return value
		}
	}
	return ""
}

// Use an existing attachment read by the actual PST attachment iterator so
// generated calendar data is exercised alongside a real source attachment.
func fixtureMeetingTestAttachment(t *testing.T) pstreader.AttachmentEntry {
	t.Helper()
	f, err := pstreader.Open(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	stop := errors.New("found fixture attachment")
	var result pstreader.AttachmentEntry
	err = f.WalkFolders(func(_ pstreader.FolderEntry, folder *pstlib.Folder) error {
		if folder.MessageCount == 0 {
			return nil
		}
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return fmt.Errorf("open fixture folder: %w", err)
		}
		for iter.Next() {
			attachments, err := pstreader.ReadAttachments(iter.Value(), 0)
			if err != nil {
				return fmt.Errorf("read fixture attachments: %w", err)
			}
			for _, att := range attachments {
				if att.Filename != "" && !strings.ContainsAny(att.Filename, `/\`) && len(att.Content) > 0 {
					result = att
					return stop
				}
			}
		}
		return iter.Err()
	})
	require.ErrorIs(t, err, stop, "fixture must contain a readable source attachment")
	return result
}

func TestPSTCalendarRequiresRealDatesAndUnambiguousOccurrence(t *testing.T) {
	filetime := func(value time.Time) []byte {
		data := make([]byte, 8)
		binary.LittleEndian.PutUint64(data, uint64(value.Unix()+11644473600)*10000000)
		return data
	}
	str := func(id uint16, value string) pstlib.Property {
		return pstlib.Property{ID: id, Type: pstlib.PropertyTypeString8, Data: append([]byte(value), 0)}
	}
	start := time.Date(2024, time.March, 4, 15, 30, 0, 0, time.UTC)
	named := &pstlib.NameToIDMap{NameToID: map[int]int{
		int(pstlib.PropertySetAppointment)<<32 | 0x820d: 0x8001,
		int(pstlib.PropertySetAppointment)<<32 | 0x820e: 0x8002,
		int(pstlib.PropertySetAppointment)<<32 | 0x8223: 0x8003,
		int(pstlib.PropertySetAppointment)<<32 | 0x8215: 0x8004,
		int(pstlib.PropertySetAppointment)<<32 | 0x8232: 0x8005,
	}}
	base := []pstlib.Property{
		str(0x001a, "IPM.Schedule.Meeting.Request"),
		str(0x1000, "Actual original message body"),
		{ID: 0x0039, Type: pstlib.PropertyTypeTime, Data: filetime(start.Add(-time.Hour))},
		{ID: 0x8001, Type: pstlib.PropertyTypeTime, Data: filetime(start)},
		{ID: 0x8002, Type: pstlib.PropertyTypeTime, Data: filetime(start.Add(time.Hour))},
	}
	for _, tc := range []struct {
		name  string
		skip  uint16
		extra *pstlib.Property
	}{
		{name: "missing start", skip: 0x8001},
		{name: "missing end", skip: 0x8002},
		{name: "missing source timestamp", skip: 0x0039},
		{name: "recurrence not decoded", extra: &pstlib.Property{ID: 0x8003, Type: pstlib.PropertyTypeBoolean, Data: []byte{1, 0, 0, 0}}},
		{name: "all-day timezone not decoded", extra: &pstlib.Property{ID: 0x8004, Type: pstlib.PropertyTypeBoolean, Data: []byte{1, 0, 0, 0}}},
		{name: "recurrence description without rules", extra: &pstlib.Property{ID: 0x8005, Type: pstlib.PropertyTypeString8, Data: []byte("Every Tuesday\x00")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			var props []pstlib.Property
			for _, p := range base {
				if p.ID != tc.skip {
					props = append(props, p)
				}
			}
			if tc.extra != nil {
				props = append(props, *tc.extra)
			}
			msg := &pstlib.Message{Identifier: 500, Properties: &properties.Appointment{}, File: &pstlib.File{NameToIDMap: named}, PropertyContext: &pstlib.PropertyContext{Properties: props}}
			entry := pstreader.ExtractMessage(msg, "Inbox")
			requirements.NotNil(entry)
			requirements.NoError(entry.HeaderError)
			requirements.NoError(entry.BodyError)
			entry.PSTArchiveID = "synthetic-archive"
			raw, err := pstreader.BuildRFC5322(entry, nil)
			requirements.NoError(err)
			parsed, err := msgmime.Parse(raw)
			requirements.NoError(err)
			assertions.Contains(parsed.BodyText, "Actual original message body")
			assertions.False(parsed.HasCalendarPart, "do not invent a timestamp or recurrence")
			for _, part := range parsed.Attachments {
				assertions.NotEqual("meeting.ics", part.Filename)
			}
		})
	}
	other := &pstlib.Message{Properties: &properties.Appointment{}, PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{str(0x001a, "IPM.Appointment")}}}
	assert.Nil(t, pstreader.ExtractMessage(other, "Calendar"))
}

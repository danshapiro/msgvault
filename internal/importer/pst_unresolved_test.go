package importer

import (
	"bytes"
	"encoding/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"log/slog"
	"net/mail"
	"testing"
	"time"
)

func TestUnresolvedPSTRecipientWarningOmitsAddress(t *testing.T) {
	assertions := assert.New(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	entry := &pstreader.MessageEntry{EntryID: "entry-42", Recipients: []pstreader.MessageRecipient{
		{Name: "Private Name", Role: 2, Unresolved: true, AddressType: "EX", RawAddress: "/O=PRIVATE/CN=PERSON"},
		{Name: "Valid", Role: 1, Email: "valid@example.test"},
	}}
	logUnresolvedPSTRecipients(log, entry)
	var record map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record))
	assertions.Equal("WARN", record["level"])
	assertions.Equal("entry-42", record["entry_id"])
	assertions.InDelta(float64(2), record["role"], 0)
	assertions.NotContains(logs.String(), "Private Name")
	assertions.NotContains(logs.String(), "/O=PRIVATE/CN=PERSON")
	assertions.NotContains(logs.String(), "valid@example.test")
}

func TestUnresolvedPSTRecipientSurvivesIngestion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := openIntegrationStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	requirements.NoError(err)
	entry := &pstreader.MessageEntry{
		SenderEmail: "sender@example.test", Subject: "Synthetic message", BodyText: "uniquebodytoken",
		Recipients: []pstreader.MessageRecipient{{Name: "Unresolved Person", Role: 1, Unresolved: true, AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=PERSON"}},
	}
	raw, err := pstreader.BuildRFC5322(entry, nil)
	requirements.NoError(err)
	requirements.NoError(IngestRawMessage(t.Context(), st, src.ID, "owner@example.test", "", nil, "pst-unresolved", "hash", raw, time.Time{}, slog.Default()))
	var messageID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = ?`, "pst-unresolved").Scan(&messageID))
	stored, err := st.GetMessageRaw(messageID)
	requirements.NoError(err)
	parsed, err := mail.ReadMessage(bytes.NewReader(stored))
	requirements.NoError(err)
	assertions.NotEmpty(parsed.Header.Get("X-Msgvault-Unresolved-Recipient"))
	assertions.Empty(parsed.Header.Get("To"), "do not invent an email address")
	assertions.Contains(parsed.Header.Get("X-Msgvault-Unresolved-Recipient-Name"), "Unresolved Person")
	var recipients int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE message_id = ? AND recipient_type IN ('to', 'cc', 'bcc')`, messageID).Scan(&recipients))
	assertions.Zero(recipients, "unresolved display names must not create fabricated participant addresses")
	var matches int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, "uniquebodytoken").Scan(&matches))
	assertions.Equal(1, matches)
}

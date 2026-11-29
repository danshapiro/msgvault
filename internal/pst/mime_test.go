package pst

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"net/mail"
	"strings"
	"testing"
	"testing/quick"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func goPSTIteratorErr(cause error) error {
	err := eris.Wrap(cause, "failed to get attachment table context")
	err = eris.Wrap(err, "failed to get attachment table context")
	return eris.Wrap(err, "failed to get attachment count")
}

func TestNoAttachments(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "empty attachment table",
			err:  goPSTIteratorErr(pstlib.ErrTableContextNoRows),
			want: true,
		},
		{
			name: "empty attachment table rewrapped",
			err:  fmt.Errorf("get attachment iterator: %w", goPSTIteratorErr(pstlib.ErrTableContextNoRows)),
			want: true,
		},
		{
			name: "attachment flag unset",
			err:  pstlib.ErrAttachmentsNotFound,
			want: true,
		},
		{
			name: "same text without sentinel",
			err:  goPSTIteratorErr(errors.New("go-pst: there are no rows in this table context")),
			want: false,
		},
		{
			name: "table without columns",
			err:  goPSTIteratorErr(pstlib.ErrTableContextNoColumns),
			want: false,
		},
		{
			name: "missing local descriptor",
			err:  goPSTIteratorErr(eris.Wrap(pstlib.ErrLocalDescriptorNotFound, "failed to find attachment local descriptor")),
			want: false,
		},
		{
			name: "invalid attachment index",
			err:  goPSTIteratorErr(pstlib.ErrAttachmentIndexInvalid),
			want: false,
		},
		{
			name: "size cap",
			err:  errAttachmentTooLarge,
			want: false,
		},
		{
			name: "nil",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, noAttachments(tt.err))
		})
	}
}

func TestMessageDate(t *testing.T) {
	const propertyID = 0x0039
	tests := []struct {
		name  string
		ticks uint64
		want  time.Time
	}{
		{"zero is absent", 0, time.Time{}},
		{"unix epoch", 116444736000000000, time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"before unix epoch", 116444735990000000, time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC)},
		{"2024 with fraction", 133497882001234567, time.Date(2024, 1, 15, 10, 30, 0, 123456700, time.UTC)},
		{"beyond unix nanoseconds", 2650467744000000000, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make([]byte, 8)
			binary.LittleEndian.PutUint64(data, tt.ticks)
			msg := &pstlib.Message{PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{{ID: propertyID, Type: pstlib.PropertyTypeTime, Data: data}}}}
			got, err := messageDate(msg, propertyID, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("missing", func(t *testing.T) {
		got, err := messageDate(&pstlib.Message{PropertyContext: &pstlib.PropertyContext{}}, propertyID, nil)
		require.NoError(t, err)
		assert.True(t, got.IsZero())
	})
	t.Run("short data reports error", func(t *testing.T) {
		msg := &pstlib.Message{PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{{ID: propertyID, Type: pstlib.PropertyTypeTime, Data: []byte{1}}}}}
		_, err := messageDate(msg, propertyID, nil)
		assert.Error(t, err)
	})
	t.Run("synthetic unix epoch", func(t *testing.T) {
		var value int64
		got, err := messageDate(&pstlib.Message{}, propertyID, &value)
		require.NoError(t, err)
		assert.Equal(t, time.Unix(0, 0).UTC(), got)
	})
}

func TestFallbackDate(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	valid := time.Date(1965, 1, 2, 0, 0, 0, 0, time.UTC)
	entry := &MessageEntry{SentAt: time.Date(1601, 1, 1, 0, 0, 0, 100, time.UTC), ReceivedAt: valid}
	assert.Equal(t, valid, entry.FallbackDate(now))
	entry.SentAt = now.AddDate(1, 0, 0)
	assert.Equal(t, valid, entry.FallbackDate(now))
	entry.ReceivedAt = time.Time{}
	assert.True(t, entry.FallbackDate(now).IsZero())
}

func TestExtractCN(t *testing.T) {
	tests := []struct {
		dn   string
		want string
	}{
		{"/O=CORP/OU=EXCHANGE/CN=RECIPIENTS/CN=JSMITH", "JSMITH"},
		{"/o=Contoso/ou=Exchange/cn=Recipients/cn=jdoe", "jdoe"},
		{"user@example.com", "user@example.com"}, // not a DN
		{"", ""},
	}
	for _, tt := range tests {
		got := extractCN(tt.dn)
		assert.Equal(t, tt.want, got, "extractCN(%q)", tt.dn)
	}
}

func TestIsExchangeDN(t *testing.T) {
	assert.True(t, isExchangeDN("/O=CORP/OU=EXCH/CN=user"), "expected true for /O= DN")
	assert.True(t, isExchangeDN("/o=corp/cn=user"), "expected true for /o= DN")
	assert.False(t, isExchangeDN("user@example.com"), "expected false for SMTP address")
}

func TestBuildRFC5322_SynthesizedHeaders(t *testing.T) {
	assertions := assert.New(t)
	msg := &MessageEntry{
		EntryID:     "12345",
		FolderPath:  "Inbox",
		Subject:     "Hello World",
		BodyText:    "This is a test message.",
		SenderName:  "Alice",
		SenderEmail: "alice@example.com",
		DisplayTo:   "Bob",
		MessageID:   "<abc123@example.com>",
		SentAt:      time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assertions.Contains(s, "From:", "missing From header")
	assertions.Contains(s, "alice@example.com", "missing sender email")
	assertions.Contains(s, "Subject:", "missing Subject header")
	assertions.Contains(s, "Message-Id:", "missing Message-Id header")
	assertions.Contains(s, "X-Msgvault-Synthesized: true", "missing X-Msgvault-Synthesized header")
	assertions.Contains(s, "text/plain", "missing text/plain content type")
	assertions.Contains(s, "This is a test message", "body text not found in output")
}

func TestBuildRFC5322_TransportHeaders(t *testing.T) {
	assertions := assert.New(t)
	transportHeaders := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Test\r\nMessage-ID: <orig@example.com>\r\nDate: Mon, 15 Jan 2024 10:30:00 +0000\r\n"

	msg := &MessageEntry{
		EntryID:          "99",
		TransportHeaders: transportHeaders,
		BodyText:         "Body text here.",
		BodyHTML:         "<p>Body HTML here.</p>",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	// Original headers should be present.
	assertions.Contains(s, "From: alice@example.com", "missing original From header")
	assertions.Contains(s, "Message-ID: <orig@example.com>", "missing original Message-ID header")
	// Should NOT have synthesized header.
	assertions.NotContains(s, "X-Msgvault-Synthesized", "should not have X-Msgvault-Synthesized when transport headers present")
	// Both text and HTML → multipart/alternative.
	assertions.Contains(s, "multipart/alternative", "expected multipart/alternative for text+html body")
}

func TestBuildRFC5322_MergesMAPIHeadersByRole(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	msg := &MessageEntry{
		TransportHeaders: "From: original@example.test\r\nTo: Bob <bob@example.test>\r\nBcc: hidden@example.test\r\n",
		Subject:          "Recovered subject",
		SenderEmail:      "fallback@example.test",
		Recipients: []MessageRecipient{
			{Name: "Duplicate", Email: "BOB@example.test", Role: 1},
			{Name: "Alice", Email: "alice@example.test", Role: 1},
			{Name: "Alice", Email: "alice@example.test", Role: 2},
			{Name: "Secret", Email: "secret@example.test", Role: 3},
		},
		BodyText: "body",
	}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	assertions.Equal("original@example.test", message.Header.Get("From"))
	assertions.Equal("Recovered subject", message.Header.Get("Subject"))
	to, err := message.Header.AddressList("To")
	requirements.NoError(err)
	requirements.Len(to, 2)
	assertions.Equal("bob@example.test", to[0].Address)
	assertions.Equal("alice@example.test", to[1].Address)
	cc, err := message.Header.AddressList("Cc")
	requirements.NoError(err)
	requirements.Len(cc, 1)
	assertions.Equal("alice@example.test", cc[0].Address)
	bcc, err := message.Header.AddressList("Bcc")
	requirements.NoError(err)
	requirements.Len(bcc, 2)
	assertions.Equal("hidden@example.test", bcc[0].Address)
	assertions.Equal("secret@example.test", bcc[1].Address)
}

func TestBuildRFC5322_PreservesUnresolvedRecipient(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	recipient := makeMessageRecipient(1, "José\r\nBcc: injected@example.test", "EX", "/O=EXAMPLE/CN=JOSE", "")
	requirements.NotNil(recipient)
	msg := &MessageEntry{SenderEmail: "sender@example.test", Recipients: []MessageRecipient{*recipient}, BodyText: "body"}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	assertions.NotContains(string(raw), "\r\nBcc:")
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	encoded := message.Header.Get("X-Msgvault-Unresolved-Recipient")
	requirements.NotEmpty(encoded)
	decoded, err := base64.RawURLEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
	requirements.NoError(err)
	var preserved struct {
		Role        int32  `json:"role"`
		Name        string `json:"name"`
		AddressType string `json:"address_type"`
		Address     string `json:"address"`
	}
	requirements.NoError(json.Unmarshal(decoded, &preserved))
	assertions.Equal(int32(1), preserved.Role)
	assertions.Equal("José\r\nBcc: injected@example.test", preserved.Name)
	assertions.Equal("EX", preserved.AddressType)
	assertions.Equal("/O=EXAMPLE/CN=JOSE", preserved.Address)
	assertions.Empty(message.Header.Get("To"), "an unresolved display name must not become an email address")
	assertions.NotEmpty(message.Header.Get("X-Msgvault-Unresolved-Recipient-Name"))
}

func TestBuildRFC5322_ValidAndUnresolvedRecipientsShareRole(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	unresolved := makeMessageRecipient(2, "Unknown person", "SMTP", "malformed address", "also malformed")
	requirements.NotNil(unresolved)
	msg := &MessageEntry{
		TransportHeaders: "From: sender@example.test\r\nCc: existing@example.test\r\n",
		Recipients:       []MessageRecipient{*unresolved, {Name: "New", Email: "new@example.test", Role: 2}},
		BodyText:         "body",
	}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	cc, err := message.Header.AddressList("Cc")
	requirements.NoError(err)
	requirements.Len(cc, 2)
	assertions.Equal("existing@example.test", cc[0].Address)
	assertions.Equal("new@example.test", cc[1].Address)
	assertions.Contains(message.Header.Get("X-Msgvault-Unresolved-Recipient-Name"), "Unknown person")
	encoded := message.Header.Get("X-Msgvault-Unresolved-Recipient")
	decoded, err := base64.RawURLEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
	requirements.NoError(err)
	var preserved struct {
		Role    int32  `json:"role"`
		Address string `json:"address"`
		SMTP    string `json:"smtp"`
	}
	requirements.NoError(json.Unmarshal(decoded, &preserved))
	assertions.Equal(int32(2), preserved.Role)
	assertions.Equal("malformed address", preserved.Address)
	assertions.Equal("also malformed", preserved.SMTP)
}

func TestBuildRFC5322_ExistingNameOnlyDoesNotBecomeAddress(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	msg := &MessageEntry{
		TransportHeaders: "From: sender@example.test\r\nTo: Unresolved Person\r\n",
		Recipients:       []MessageRecipient{{Name: "Unresolved Person", Role: 1, Unresolved: true, AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=PERSON"}},
	}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	assertions.Equal("Unresolved Person", message.Header.Get("X-Msgvault-Original-To"))
	assertions.Empty(message.Header.Get("To"), "the display name is not a verified email address")
	assertions.Contains(message.Header.Get("X-Msgvault-Unresolved-Recipient-Name"), "Unresolved Person")
}

func TestBuildRFC5322_MalformedTransportFallback(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	msg := &MessageEntry{
		TransportHeaders: "From: broken <\r\nTo: invalid <\r\nSubject: \r\n",
		SenderName:       "Sender", SenderEmail: "sender@example.test", Subject: "Recovered",
		Recipients: []MessageRecipient{{Name: "Recipient", Email: "recipient@example.test", Role: 1}},
	}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	from, err := message.Header.AddressList("From")
	requirements.NoError(err)
	assertions.Equal("sender@example.test", from[0].Address)
	to, err := message.Header.AddressList("To")
	requirements.NoError(err)
	assertions.Equal("recipient@example.test", to[0].Address)
	assertions.Equal("Recovered", message.Header.Get("Subject"))
	assertions.Equal("broken <", message.Header.Get("X-Msgvault-Original-From"))
	assertions.Equal("invalid <", message.Header.Get("X-Msgvault-Original-To"))
}

func TestBuildRFC5322_SentOnBehalf(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	msg := &MessageEntry{SenderName: "Assistant", SenderEmail: "assistant@example.test", AuthorName: "Owner", AuthorEmail: "owner@example.test"}
	raw, err := BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	from, err := message.Header.AddressList("From")
	requirements.NoError(err)
	assertions.Equal("owner@example.test", from[0].Address)
	sender, err := message.Header.AddressList("Sender")
	requirements.NoError(err)
	assertions.Equal("assistant@example.test", sender[0].Address)

	msg.TransportHeaders = "From: owner@example.test\r\nSubject: Test\r\n"
	raw, err = BuildRFC5322(msg, nil)
	requirements.NoError(err)
	message, err = mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	sender, err = message.Header.AddressList("Sender")
	requirements.NoError(err)
	assertions.Equal("assistant@example.test", sender[0].Address)
}

func TestBuildRFC5322_WithAttachments(t *testing.T) {
	assertions := assert.New(t)
	msg := &MessageEntry{
		EntryID:     "42",
		Subject:     "With attachment",
		BodyText:    "See attached.",
		SenderEmail: "sender@example.com",
	}
	attachments := []AttachmentEntry{
		{
			Filename: "report.pdf",
			MIMEType: "application/pdf",
			Content:  []byte("%PDF-1.4 test"),
		},
	}

	raw, err := BuildRFC5322(msg, attachments)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assertions.Contains(s, "multipart/mixed", "expected multipart/mixed for message with attachments")
	assertions.Contains(s, "report.pdf", "attachment filename not found")
	assertions.Contains(s, "application/pdf", "attachment content type not found")
}

func TestBuildRFC5322_PreservesOriginalHTMLBytes(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	original := []byte{'<', 'p', '>', 'c', 'a', 'f', 0xff, 0, '<', '/', 'p', '>'}
	entry := &MessageEntry{
		SenderEmail: "sender@example.test",
		BodyHTML:    "<p>caf�</p>",
		RawHTMLAttachment: &AttachmentEntry{
			Filename: "original-pst-html.bin",
			MIMEType: "application/octet-stream",
			Content:  original,
		},
	}
	backing := make([]AttachmentEntry, 2)
	attachments := backing[:1]
	attachments[0] = AttachmentEntry{Filename: "file.txt", MIMEType: "text/plain", Content: []byte("ordinary file")}
	raw, err := BuildRFC5322(entry, attachments)
	requirements.NoError(err)
	parsed, err := msgmime.Parse(raw)
	requirements.NoError(err)
	assertions.Contains(parsed.BodyHTML, "caf�")
	requirements.Len(parsed.Attachments, 2)
	assertions.Equal("file.txt", parsed.Attachments[0].Filename)
	assertions.Equal([]byte("ordinary file"), parsed.Attachments[0].Content)
	assertions.Equal("original-pst-html.bin", parsed.Attachments[1].Filename)
	assertions.Equal("application/octet-stream", parsed.Attachments[1].ContentType)
	assertions.Equal(original, parsed.Attachments[1].Content)
	assertions.Empty(backing[1], "building MIME must not modify the caller's backing array")
}

func TestBuildRFC5322_NormalizesHTMLCharsetWithoutChangingContent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		meta        string
		preserveRaw bool
	}{
		{"charset", `<MeTa id='keep' CHARSET='windows-1252'>`, true},
		{"http equiv", `<meta http-equiv="Content-Type" content="text/html; charset=windows-1252" data-test="keep">`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			original := []byte(tc.meta + `<P data-Custom="Caps">日本語 café</P><script>const sample = '<meta charset="old">';</script>`)
			entry := &MessageEntry{
				SenderEmail: "sender@example.test", BodyHTML: string(original),
			}
			if tc.preserveRaw {
				entry.RawHTMLAttachment = &AttachmentEntry{Filename: "original-pst-html.bin", MIMEType: "application/octet-stream", Content: original}
			}
			raw, err := BuildRFC5322(entry, nil)
			requirements.NoError(err)
			parsed, err := msgmime.Parse(raw)
			requirements.NoError(err)
			assertions.Contains(parsed.BodyHTML, "日本語 café")
			assertions.Contains(parsed.BodyHTML, "utf-8")
			assertions.NotContains(parsed.BodyHTML, "windows-1252")
			assertions.Contains(parsed.BodyHTML, "keep")
			assertions.Contains(parsed.BodyHTML, `<P data-Custom="Caps">`)
			assertions.Contains(parsed.BodyHTML, `const sample = '<meta charset="old">';`)
			if tc.preserveRaw {
				requirements.Len(parsed.Attachments, 1)
				assertions.Equal(original, parsed.Attachments[0].Content)
			} else {
				assertions.Empty(parsed.Attachments)
			}
		})
	}
	t.Run("no charset declaration", func(t *testing.T) {
		body := "<HTML Data-Case='Value'>日本語 &amp; café\r\n<script>const s = '<meta charset=old>';</script></HTML>"
		assert.Equal(t, body, normalizeHTMLCharset(body))
	})
}

func TestBuildRFC5322_EmptyBody(t *testing.T) {
	msg := &MessageEntry{
		EntryID:     "1",
		SenderEmail: "a@b.com",
		Subject:     "No body",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assert.Contains(t, s, "text/plain", "expected text/plain even for empty body")
}

func TestSanitizeHeaderValue(t *testing.T) {
	tests := []struct{ in, want string }{
		{"normal@example.com", "normal@example.com"},
		{"evil@example.com\r\nBcc: victim@evil.com", "evil@example.comBcc: victim@evil.com"},
		{"has\nnewline", "hasnewline"},
		{"has\rreturn", "hasreturn"},
	}
	for _, tt := range tests {
		got := sanitizeHeaderValue(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeHeaderValue(%q)", tt.in)
	}
}

func TestBuildRFC5322_HeaderInjection(t *testing.T) {
	msg := &MessageEntry{
		EntryID:     "1",
		SenderEmail: "evil@example.com\r\nBcc: victim@evil.com",
		Subject:     "Test",
		BodyText:    "body",
	}
	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")
	// Check that "Bcc:" does not appear as a separate header line (the actual
	// injection vector). A sanitized value may still contain "Bcc:" as a
	// substring within the From address, but not as a new header line.
	assert.NotContains(t, string(raw), "\r\nBcc:", "header injection: Bcc header was injected via SenderEmail")
}

func TestBuildRFC5322_SanitizesMAPIHeaderValues(t *testing.T) {
	msg := &MessageEntry{
		SenderName: "Sender\r\nBcc: hidden@example.test", SenderEmail: "sender@example.test",
		Subject: "Subject\r\nBcc: injected@example.test", DisplayTo: "Alice\r\nBcc: injected@example.test",
	}
	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "\r\nBcc:")
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", "passwd"},
		{`C:\Users\evil\payload.exe`, "payload.exe"},
		{"file\x00name.txt", "filename.txt"},
		{"normal.doc", "normal.doc"},
		{"", ""},
	}
	for _, tt := range tests {
		got := sanitizeFilename(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeFilename(%q)", tt.in)
	}
}

func TestSanitizeContentID(t *testing.T) {
	tests := []struct{ in, want string }{
		{"abc123@example.com", "abc123@example.com"},
		{"<injected>header\r\n", "injectedheader"},
	}
	for _, tt := range tests {
		got := sanitizeContentID(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeContentID(%q)", tt.in)
	}
}

func TestWriteQP_TrailingSpace(t *testing.T) {
	var buf bytes.Buffer
	writeQP(&buf, "hello \nworld")
	got := buf.String()
	assert.Contains(t, got, "hello=20\r\n", "trailing space not encoded: got %q", got)
}

func TestBuildRFC5322_TransportHeadersStripMIME(t *testing.T) {
	assertions := assert.New(t)
	// Transport headers that include MIME headers — these should be stripped.
	transportHeaders := "From: alice@example.com\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=us-ascii\r\nContent-Transfer-Encoding: 7bit\r\nSubject: Old MIME\r\n"

	msg := &MessageEntry{
		TransportHeaders: transportHeaders,
		BodyText:         "Hello.",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	// From and Subject should be present.
	assertions.Contains(s, "From: alice@example.com", "From header missing")
	assertions.Contains(s, "Subject: Old MIME", "Subject header missing")
	// The old Content-Type from transport headers should not appear verbatim.
	// (Our rebuilt MIME-Version and Content-Type replaces it.)
	// We expect exactly one Content-Type occurrence (ours, for text/plain).
	count := strings.Count(s, "Content-Type:")
	assertions.Equal(1, count, "expected 1 Content-Type header")
}

func TestBuildRFC5322_MAPIThreadingFallback(t *testing.T) {
	for _, tc := range []struct{ name, headers, wantID, wantParent, wantRefs string }{
		{"partial", "From: sender@example.test\r\nSubject: Thread\r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"conflicts", "mEsSaGe-iD: <original@example.test>\r\nIN-REPLY-TO: <original-parent@example.test>\r\nReferences: <original-root@example.test>\r\n", "<original@example.test>", "<original-parent@example.test>", "<original-root@example.test>"},
		{"empty", "Message-ID: \t\r\nIn-Reply-To:\r\nReferences: \r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"folded", "Message-ID:\r\n\t<folded@example.test>\r\nReferences: <original-root@example.test>\r\n <original-parent@example.test>\r\n", "<folded@example.test>", "<parent@example.test>", "<original-root@example.test> <original-parent@example.test>"},
		{"separator", "From: sender@example.test\r\n\r\nMessage-ID: <body@example.test>\r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"no transport", "", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
	} {
		for _, layout := range []string{"plain", "html", "alternative", "attachment"} {
			t.Run(tc.name+"/"+layout, func(t *testing.T) {
				assertions := assert.New(t)
				requirements := require.New(t)
				entry := &MessageEntry{TransportHeaders: tc.headers, SenderEmail: "sender@example.test", MessageID: " mapi@example.test ", InReplyTo: " parent@example.test ", References: "<root@example.test> <parent@example.test>", BodyText: "Body"}
				var attachments []AttachmentEntry
				if layout == "html" {
					entry.BodyText = ""
					entry.BodyHTML = "<p>Body</p>"
				}
				if layout == "alternative" {
					entry.BodyHTML = "<p>Body</p>"
				}
				if layout == "attachment" {
					attachments = []AttachmentEntry{{Filename: "example.txt", Content: []byte("Attachment")}}
				}
				raw, err := BuildRFC5322(entry, attachments)
				requirements.NoError(err)
				parsed, err := mail.ReadMessage(bytes.NewReader(raw))
				requirements.NoError(err)
				assertions.Equal(tc.wantID, strings.TrimSpace(parsed.Header.Get("Message-ID")))
				assertions.Equal(tc.wantParent, strings.TrimSpace(parsed.Header.Get("In-Reply-To")))
				assertions.Equal(tc.wantRefs, strings.TrimSpace(parsed.Header.Get("References")))
				for _, field := range []string{"Message-Id", "In-Reply-To", "References"} {
					assertions.Len(parsed.Header[field], 1, field)
				}
				full, err := msgmime.Parse(raw)
				requirements.NoError(err)
				assertions.Equal("Body", strings.TrimSpace(full.GetBodyText()))
			})
		}
	}
}

func TestBuildRFC5322_ThreadingHeaderPrecedenceProperty(t *testing.T) {
	err := quick.Check(func(mapiBytes, originalBytes []byte, useOriginal bool) bool {
		mapiID := "mapi-" + hex.EncodeToString(mapiBytes) + "@example.test"
		originalID := "original-" + hex.EncodeToString(originalBytes) + "@example.test"
		headers := "From: sender@example.test\r\n"
		want := "<" + mapiID + ">"
		if useOriginal {
			headers += "mEsSaGe-ID:\r\n\t<" + originalID + ">\r\n"
			want = "<" + originalID + ">"
		}
		raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: headers, MessageID: mapiID, BodyText: "Body"}, nil)
		if err != nil {
			return false
		}
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		return err == nil && strings.TrimSpace(parsed.Header.Get("Message-ID")) == want && len(parsed.Header["Message-Id"]) == 1
	}, nil)
	require.NoError(t, err)
}

func TestBuildRFC5322_ThreadingFallbackRejectsHeaderInjection(t *testing.T) {
	for _, headers := range []string{"", "From: sender@example.test\r\n"} {
		raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: headers, MessageID: "id@example.test\r\nBcc: injected@example.test", InReplyTo: "parent@example.test\nBcc: injected@example.test", References: "<root@example.test>\r\nBcc: injected@example.test", BodyText: "Body"}, nil)
		require.NoError(t, err)
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		require.NoError(t, err)
		assert.Empty(t, parsed.Header.Get("Bcc"))
	}
}

func TestBuildRFC5322_PreservesUnresolvedIdentities(t *testing.T) {
	longName := strings.Repeat("郵便", 300) + "\r\nBcc: injected@example.test"
	sender := &UnresolvedIdentity{Name: longName, AddressType: "EX\r\nX-Injected: type", RawAddress: "/O=EXAMPLE/CN=SENDER\nX-Injected: address", RawSMTP: "bad\r\nX-Injected: smtp"}
	author := &UnresolvedIdentity{Name: "Author\nX-Injected: name", AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=AUTHOR"}
	for _, tc := range []struct {
		name, transport, from string
		sender, author        *UnresolvedIdentity
	}{
		{"sender synthesized", "", "", sender, nil},
		{"author synthesized", "", "", nil, author},
		{"both synthesized", "", "", sender, author},
		{"both transport", "From: valid@example.test\r\n", "valid@example.test", sender, author},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			entry := &MessageEntry{TransportHeaders: tc.transport, SenderName: longName, UnresolvedSender: tc.sender, UnresolvedAuthor: tc.author, BodyText: "body"}
			raw, err := BuildRFC5322(entry, nil)
			requirements.NoError(err)
			parsed, err := mail.ReadMessage(bytes.NewReader(raw))
			requirements.NoError(err)
			assertions.Equal(tc.from, parsed.Header.Get("From"))
			assertions.Empty(parsed.Header.Get("Bcc"))
			assertions.Empty(parsed.Header.Get("X-Injected"))
			for _, identity := range []struct {
				field string
				want  *UnresolvedIdentity
			}{
				{"X-Msgvault-Unresolved-Sender", tc.sender}, {"X-Msgvault-Unresolved-Author", tc.author},
			} {
				encoded := parsed.Header.Get(identity.field)
				if identity.want == nil {
					assertions.Empty(encoded)
					continue
				}
				requirements.NotEmpty(encoded)
				decoded, err := base64.RawURLEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
				requirements.NoError(err)
				var got struct {
					Name        string `json:"name"`
					AddressType string `json:"address_type"`
					Address     string `json:"address"`
					SMTP        string `json:"smtp"`
				}
				requirements.NoError(json.Unmarshal(decoded, &got))
				assertions.Equal(identity.want.Name, got.Name)
				assertions.Equal(identity.want.AddressType, got.AddressType)
				assertions.Equal(identity.want.RawAddress, got.Address)
				assertions.Equal(identity.want.RawSMTP, got.SMTP)
			}
			for line := range strings.SplitSeq(string(raw), "\r\n") {
				assertions.LessOrEqual(len(line), 998, "header line length")
			}
		})
	}
}

func TestBuildRFC5322_UnresolvedIdentityPreservesInvalidTransportFrom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	entry := &MessageEntry{
		TransportHeaders: "From: exchange-only\r\nSubject: hello\r\n",
		UnresolvedSender: &UnresolvedIdentity{Name: "Sender Name", AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=SENDER"},
		BodyText:         "body",
	}
	raw, err := BuildRFC5322(entry, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	assertions.Empty(message.Header.Get("From"))
	assertions.Equal("exchange-only", message.Header.Get("X-Msgvault-Original-From"))
	assertions.NotEmpty(message.Header.Get("X-Msgvault-Unresolved-Sender"))
}

func TestBuildRFC5322_UsableMAPIFromPrecedesUnresolvedIdentity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	entry := &MessageEntry{
		TransportHeaders: "From: exchange-only\r\n",
		SenderName:       "Sender Name",
		SenderEmail:      "sender@example.test",
		UnresolvedAuthor: &UnresolvedIdentity{Name: "Author Name", AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=AUTHOR"},
	}
	raw, err := BuildRFC5322(entry, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	from, err := mail.ParseAddress(message.Header.Get("From"))
	requirements.NoError(err)
	assertions.Equal("sender@example.test", from.Address)
	assertions.Equal("Sender Name", from.Name)
	assertions.Equal("exchange-only", message.Header.Get("X-Msgvault-Original-From"))
	assertions.NotEmpty(message.Header.Get("X-Msgvault-Unresolved-Author"))
}

func TestBuildRFC5322_TransportCannotForgeUnresolvedIdentities(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	entry := &MessageEntry{
		TransportHeaders: "From: valid@example.test\r\nX-Msgvault-Unresolved-Sender: forged\r\n\tcontinued\r\nx-msgvault-unresolved-author: forged-author\r\n",
		UnresolvedSender: &UnresolvedIdentity{Name: "Real Sender", AddressType: "EX", RawAddress: "/O=EXAMPLE/CN=SENDER"},
	}
	raw, err := BuildRFC5322(entry, nil)
	requirements.NoError(err)
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	requirements.NoError(err)
	assertions.Equal("valid@example.test", message.Header.Get("From"))
	assertions.Equal("forged continued", message.Header.Get("X-Msgvault-Original-Unresolved-Sender"))
	assertions.Equal("forged-author", message.Header.Get("X-Msgvault-Original-Unresolved-Author"))
	assertions.Empty(message.Header.Get("X-Msgvault-Unresolved-Author"))
	requirements.Len(message.Header["X-Msgvault-Unresolved-Sender"], 1)
	encoded := strings.Join(strings.Fields(message.Header.Get("X-Msgvault-Unresolved-Sender")), "")
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	requirements.NoError(err)
	var got struct {
		Name string `json:"name"`
	}
	requirements.NoError(json.Unmarshal(decoded, &got))
	assertions.Equal("Real Sender", got.Name)
}

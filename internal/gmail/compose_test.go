package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"

	gmail "google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// The account of the tests: a primary address and a verified alias, the alias
// the default; a third address still waits for verification.
var testSendAs = []*gmail.SendAs{
	{SendAsEmail: "primary@example.com", DisplayName: "Primary", IsPrimary: true, Signature: "sig-primary"},
	{SendAsEmail: "alias@example.com", DisplayName: "Alias", IsDefault: true, VerificationStatus: "accepted", Signature: "sig-alias"},
	{SendAsEmail: "pending@example.com", VerificationStatus: "pending"},
}

func TestPickSender(t *testing.T) {
	tests := []struct {
		name          string
		sendAs        []*gmail.SendAs
		from          string
		writtenTo     []string
		wantHeader    string
		wantSignature string
		wantErr       string
	}{
		{
			name:          "explicit alias",
			sendAs:        testSendAs,
			from:          "Alias@Example.com",
			wantHeader:    `"Alias" <alias@example.com>`,
			wantSignature: "sig-alias",
		},
		{
			name:          "explicit primary overrides the default",
			sendAs:        testSendAs,
			from:          "primary@example.com",
			wantHeader:    `"Primary" <primary@example.com>`,
			wantSignature: "sig-primary",
		},
		{
			name:       "display name given with the address",
			sendAs:     testSendAs,
			from:       "Firma GmbH <alias@example.com>",
			wantHeader: `"Firma GmbH" <alias@example.com>`,
		},
		{
			name:    "not a send-as address",
			sendAs:  testSendAs,
			from:    "someone@example.com",
			wantErr: "someone@example.com is not a send-as address of this account (available: alias@example.com, primary@example.com)",
		},
		{
			name:    "unverified address",
			sendAs:  testSendAs,
			from:    "pending@example.com",
			wantErr: "is not a send-as address",
		},
		{
			name:    "invalid address",
			sendAs:  testSendAs,
			from:    "not an address",
			wantErr: "invalid from address",
		},
		{
			name:          "reply from the address written to",
			sendAs:        testSendAs,
			writtenTo:     []string{"other@example.org", "PRIMARY@example.com"},
			wantHeader:    `"Primary" <primary@example.com>`,
			wantSignature: "sig-primary",
		},
		{
			name:       "written to an unverified address falls back to the default",
			sendAs:     testSendAs,
			writtenTo:  []string{"pending@example.com"},
			wantHeader: `"Alias" <alias@example.com>`,
		},
		{
			name:       "default send-as",
			sendAs:     testSendAs,
			wantHeader: `"Alias" <alias@example.com>`,
		},
		{
			name:       "no default and no match leaves the sender to Gmail",
			sendAs:     []*gmail.SendAs{{SendAsEmail: "primary@example.com"}},
			wantHeader: "",
		},
		{
			name:       "non-ASCII display name is encoded",
			sendAs:     []*gmail.SendAs{{SendAsEmail: "ug@example.com", DisplayName: "Jürgen", IsDefault: true}},
			wantHeader: "=?utf-8?q?J=C3=BCrgen?= <ug@example.com>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pickSender(tt.sendAs, tt.from, tt.writtenTo)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("pickSender() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("pickSender() error = %v", err)
			}
			if got.header != tt.wantHeader {
				t.Errorf("header = %q, want %q", got.header, tt.wantHeader)
			}
			if tt.wantSignature != "" && got.signature != tt.wantSignature {
				t.Errorf("signature = %q, want %q", got.signature, tt.wantSignature)
			}
		})
	}
}

func TestRecipients(t *testing.T) {
	m := &gmail.Message{Payload: &gmail.MessagePart{Headers: []*gmail.MessagePartHeader{
		{Name: "To", Value: `"Timo" <timo@example.com>, other@example.org`},
		{Name: "Cc", Value: `=?koi8-r?q?=F4=C5=D3=D4?= <cc@example.com>`},
	}}}
	got := strings.Join(recipients(m, "To", "Cc", "Bcc"), " ")
	want := "timo@example.com other@example.org cc@example.com"
	if got != want {
		t.Errorf("recipients() = %q, want %q", got, want)
	}
}

func TestBuildRawKeepsInputInItsHeader(t *testing.T) {
	raw := buildRaw([]headerLine{
		{"To", "a@example.com"},
		{"Cc", ""},
		{"Subject", "Hi\r\nBcc: victim@example.com"},
	}, "Body", false)
	msg := decodeRaw(t, raw)
	if got := msg.Header.Get("Bcc"); got != "" {
		t.Errorf("subject injected a Bcc header: %q", got)
	}
	if got := msg.Header.Get("Subject"); got != "Hi  Bcc: victim@example.com" {
		t.Errorf("Subject = %q", got)
	}
	if _, ok := msg.Header["Cc"]; ok {
		t.Error("empty Cc header was written")
	}
}

// fakeGmail serves the parts of the Gmail API the composer uses and records
// what was sent or drafted.
type fakeGmail struct {
	t           *testing.T
	sendAs      []*gmail.SendAs
	sendAsFails bool
	messages    map[string]*gmail.Message

	sent    *gmail.Message
	drafted *gmail.Message
}

func (f *fakeGmail) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/gmail/v1/users/me/"
	path := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == http.MethodGet && path == "settings/sendAs":
		if f.sendAsFails {
			http.Error(w, `{"error":{"code":403,"message":"insufficient scope"}}`, http.StatusForbidden)
			return
		}
		f.reply(w, &gmail.ListSendAsResponse{SendAs: f.sendAs})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "messages/"):
		m, ok := f.messages[strings.TrimPrefix(path, "messages/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.reply(w, m)
	case r.Method == http.MethodPost && path == "messages/send":
		f.sent = f.decode(r)
		f.reply(w, &gmail.Message{Id: "sent-1", ThreadId: orDefault(f.sent.ThreadId, "thread-new")})
	case r.Method == http.MethodPost && path == "drafts":
		var d gmail.Draft
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			f.t.Fatalf("decode draft: %v", err)
		}
		f.drafted = d.Message
		f.reply(w, &gmail.Draft{Id: "draft-1", Message: &gmail.Message{Id: "m-1", ThreadId: orDefault(d.Message.ThreadId, "thread-new")}})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func (f *fakeGmail) decode(r *http.Request) *gmail.Message {
	var m gmail.Message
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		f.t.Fatalf("decode message: %v", err)
	}
	return &m
}

func (f *fakeGmail) reply(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		f.t.Fatalf("encode response: %v", err)
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func newFakeClient(t *testing.T, f *fakeGmail) *Client {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	svc, err := gmail.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"), option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("gmail.NewService: %v", err)
	}
	return &Client{svc: svc.Users}
}

func decodeRaw(t *testing.T, raw string) *mail.Message {
	t.Helper()
	b, err := base64.URLEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	return msg
}

func body(t *testing.T, msg *mail.Message) string {
	t.Helper()
	b, err := io.ReadAll(msg.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestDraftEmailFromAlias(t *testing.T) {
	f := &fakeGmail{sendAs: testSendAs}
	c := newFakeClient(t, f)

	got, err := c.DraftEmail(&EmailMessage{
		From:    "alias@example.com",
		To:      []string{"to@example.org"},
		Subject: "Jahresabschluss",
		Body:    "Hallo",
	})
	if err != nil {
		t.Fatalf("DraftEmail() error = %v", err)
	}
	if f.sent != nil {
		t.Fatal("a draft was sent")
	}
	if got.ID != "draft-1" || got.ThreadID != "thread-new" || got.From != `"Alias" <alias@example.com>` {
		t.Errorf("DraftEmail() = %+v", got)
	}

	msg := decodeRaw(t, f.drafted.Raw)
	if from := msg.Header.Get("From"); from != `"Alias" <alias@example.com>` {
		t.Errorf("From = %q", from)
	}
	if b := body(t, msg); b != "Hallo\n\n-- \nsig-alias" {
		t.Errorf("body = %q", b)
	}
}

func TestSendEmailDefaultSender(t *testing.T) {
	f := &fakeGmail{sendAs: testSendAs}
	c := newFakeClient(t, f)

	got, err := c.SendEmail(&EmailMessage{To: []string{"to@example.org"}, Subject: "S", Body: "B"})
	if err != nil {
		t.Fatalf("SendEmail() error = %v", err)
	}
	if got.ID != "sent-1" {
		t.Errorf("SendEmail() = %+v", got)
	}
	if from := decodeRaw(t, f.sent.Raw).Header.Get("From"); from != `"Alias" <alias@example.com>` {
		t.Errorf("From = %q, want the default send-as address", from)
	}
}

func TestSendEmailWithoutSendAsList(t *testing.T) {
	f := &fakeGmail{sendAsFails: true}
	c := newFakeClient(t, f)

	got, err := c.SendEmail(&EmailMessage{To: []string{"to@example.org"}, Subject: "S", Body: "B"})
	if err != nil {
		t.Fatalf("SendEmail() error = %v", err)
	}
	if got.From != "" {
		t.Errorf("From = %q, want Gmail to pick it", got.From)
	}
	if _, ok := decodeRaw(t, f.sent.Raw).Header["From"]; ok {
		t.Error("a From header was written without the send-as list")
	}

	f.sent = nil
	_, err = c.SendEmail(&EmailMessage{From: "alias@example.com", To: []string{"to@example.org"}, Subject: "S", Body: "B"})
	if err == nil || !strings.Contains(err.Error(), "send-as addresses") {
		t.Fatalf("SendEmail() with from error = %v, want the send-as lookup to fail", err)
	}
	if f.sent != nil {
		t.Error("sent although the from address could not be checked")
	}
}

func TestDraftReplyFromAddressWrittenTo(t *testing.T) {
	f := &fakeGmail{
		sendAs: testSendAs,
		messages: map[string]*gmail.Message{"orig": {
			Id:       "orig",
			ThreadId: "thread-orig",
			Payload: &gmail.MessagePart{Headers: []*gmail.MessagePartHeader{
				{Name: "From", Value: "Kanzlei <kanzlei@example.org>"},
				{Name: "Reply-To", Value: "postfach@example.org"},
				{Name: "To", Value: "Timo <primary@example.com>"},
				{Name: "Subject", Value: "Unterlagen"},
				{Name: "Message-ID", Value: "<orig@example.org>"},
				{Name: "References", Value: "<first@example.org>"},
			}},
		}},
	}
	c := newFakeClient(t, f)

	got, err := c.DraftReply(&Reply{MessageID: "orig", Body: "Anbei"})
	if err != nil {
		t.Fatalf("DraftReply() error = %v", err)
	}
	if f.drafted.ThreadId != "thread-orig" || got.ThreadID != "thread-orig" {
		t.Errorf("thread = %q / %q, want the original's", f.drafted.ThreadId, got.ThreadID)
	}

	msg := decodeRaw(t, f.drafted.Raw)
	for name, want := range map[string]string{
		"From":        `"Primary" <primary@example.com>`,
		"To":          "postfach@example.org",
		"Subject":     "Re: Unterlagen",
		"In-Reply-To": "<orig@example.org>",
		"References":  "<first@example.org> <orig@example.org>",
	} {
		if got := msg.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestForwardEmailExplicitFrom(t *testing.T) {
	f := &fakeGmail{
		sendAs: testSendAs,
		messages: map[string]*gmail.Message{"orig": {
			Id: "orig",
			Payload: &gmail.MessagePart{
				MimeType: "text/plain",
				Headers: []*gmail.MessagePartHeader{
					{Name: "From", Value: "a@example.org"},
					{Name: "To", Value: "alias@example.com"},
					{Name: "Subject", Value: "Fw: Rechnung"},
				},
				Body: &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte("original text"))},
			},
		}},
	}
	c := newFakeClient(t, f)

	_, err := c.ForwardEmail(&Forward{MessageID: "orig", From: "primary@example.com", To: []string{"b@example.org"}, AdditionalBody: "FYI"})
	if err != nil {
		t.Fatalf("ForwardEmail() error = %v", err)
	}
	msg := decodeRaw(t, f.sent.Raw)
	if from := msg.Header.Get("From"); from != `"Primary" <primary@example.com>` {
		t.Errorf("From = %q, want the explicit address over the one written to", from)
	}
	if subject := msg.Header.Get("Subject"); subject != "Fw: Rechnung" {
		t.Errorf("Subject = %q", subject)
	}
	if b := body(t, msg); !strings.HasPrefix(b, "FYI\n\n-- \nsig-primary\n\n---------- Forwarded message ---------\n") {
		t.Errorf("body = %q", b)
	}
}

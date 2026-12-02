package gmail

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/mail"
	"regexp"
	"sort"
	"strings"

	gmail "google.golang.org/api/gmail/v1"
)

// EmailMessage is a new email to send or to save as a draft.
type EmailMessage struct {
	// From is one of the account's send-as addresses, "addr" or "Name <addr>".
	// Empty: the account's default send-as address, as Gmail does.
	From    string
	To      []string
	Cc      []string
	Bcc     []string
	Subject string
	Body    string
	IsHTML  bool
}

// Reply answers an existing message in its thread. The recipient is the
// original's Reply-To, else its From; the subject is the original's with "Re: ".
type Reply struct {
	MessageID string
	// ThreadID of the original message; taken from the message when empty.
	ThreadID string
	// From is one of the account's send-as addresses. Empty: the send-as
	// address the original was written to (To or Cc), else the account's
	// default, as Gmail's "reply from the same address the message was sent to".
	From   string
	Body   string
	Cc     []string
	Bcc    []string
	IsHTML bool
}

// Forward sends an existing message on to new recipients.
type Forward struct {
	MessageID string
	// From is chosen as for a Reply.
	From           string
	To             []string
	Cc             []string
	Bcc            []string
	AdditionalBody string
	IsHTML         bool
}

// OutgoingResult names a message that was sent or saved as a draft.
type OutgoingResult struct {
	// ID is the sent message's ID, or the draft's ID for a draft.
	ID       string
	ThreadID string
	// From is the From header the message carries; empty when the account's
	// send-as addresses could not be read and Gmail picked the sender.
	From string
}

// SendEmail sends a new email.
func (c *Client) SendEmail(msg *EmailMessage) (*OutgoingResult, error) {
	m, err := c.composeEmail(msg)
	if err != nil {
		return nil, err
	}
	return c.send(m)
}

// DraftEmail saves a new email as a draft; nothing is sent.
func (c *Client) DraftEmail(msg *EmailMessage) (*OutgoingResult, error) {
	m, err := c.composeEmail(msg)
	if err != nil {
		return nil, err
	}
	return c.saveDraft(m)
}

// ReplyToEmail sends a reply to an existing message.
func (c *Client) ReplyToEmail(r *Reply) (*OutgoingResult, error) {
	m, err := c.composeReply(r)
	if err != nil {
		return nil, err
	}
	return c.send(m)
}

// DraftReply saves a reply to an existing message as a draft in its thread;
// nothing is sent.
func (c *Client) DraftReply(r *Reply) (*OutgoingResult, error) {
	m, err := c.composeReply(r)
	if err != nil {
		return nil, err
	}
	return c.saveDraft(m)
}

// ForwardEmail forwards an existing message to new recipients.
func (c *Client) ForwardEmail(f *Forward) (*OutgoingResult, error) {
	m, err := c.composeForward(f)
	if err != nil {
		return nil, err
	}
	return c.send(m)
}

// composed is a message ready to be sent or saved as a draft.
type composed struct {
	msg  *gmail.Message
	from string
}

func (c *Client) send(m *composed) (*OutgoingResult, error) {
	sent, err := c.svc.Messages.Send("me", m.msg).Do()
	if err != nil {
		return nil, fmt.Errorf("failed to send: %w", err)
	}
	return &OutgoingResult{ID: sent.Id, ThreadID: sent.ThreadId, From: m.from}, nil
}

func (c *Client) saveDraft(m *composed) (*OutgoingResult, error) {
	draft, err := c.svc.Drafts.Create("me", &gmail.Draft{Message: m.msg}).Do()
	if err != nil {
		return nil, fmt.Errorf("failed to save draft: %w", err)
	}
	result := &OutgoingResult{ID: draft.Id, From: m.from}
	if draft.Message != nil {
		result.ThreadID = draft.Message.ThreadId
	}
	return result, nil
}

func (c *Client) composeEmail(msg *EmailMessage) (*composed, error) {
	if len(msg.To) == 0 {
		return nil, fmt.Errorf("at least one recipient is required")
	}
	if msg.Subject == "" {
		return nil, fmt.Errorf("subject is required")
	}
	if msg.Body == "" {
		return nil, fmt.Errorf("body is required")
	}

	s, err := c.resolveSender(msg.From, nil)
	if err != nil {
		return nil, err
	}

	raw := buildRaw([]headerLine{
		{"From", s.header},
		{"To", strings.Join(msg.To, ", ")},
		{"Cc", strings.Join(msg.Cc, ", ")},
		{"Bcc", strings.Join(msg.Bcc, ", ")},
		{"Subject", encodeRFC2047(msg.Subject)},
	}, appendSignature(msg.Body, s.signature, msg.IsHTML), msg.IsHTML)

	return &composed{msg: &gmail.Message{Raw: raw}, from: s.header}, nil
}

func (c *Client) composeReply(r *Reply) (*composed, error) {
	if r.MessageID == "" {
		return nil, fmt.Errorf("messageID is required")
	}
	if r.Body == "" {
		return nil, fmt.Errorf("body is required")
	}

	orig, err := c.GetMessage(r.MessageID)
	if err != nil {
		return nil, fmt.Errorf("failed to get original message: %w", err)
	}

	to := HeaderValue(orig, "Reply-To")
	if to == "" {
		to = HeaderValue(orig, "From")
	}
	if to == "" {
		return nil, fmt.Errorf("original message has no From header")
	}

	threadID := r.ThreadID
	if threadID == "" {
		threadID = orig.ThreadId
	}

	subject := HeaderValue(orig, "Subject")
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}

	// Threading headers (RFC 5322 3.6.4)
	messageID := HeaderValue(orig, "Message-ID")
	references := strings.TrimSpace(HeaderValue(orig, "References") + " " + messageID)

	s, err := c.resolveSender(r.From, recipients(orig, "To", "Cc"))
	if err != nil {
		return nil, err
	}

	raw := buildRaw([]headerLine{
		{"From", s.header},
		{"To", to},
		{"Cc", strings.Join(r.Cc, ", ")},
		{"Bcc", strings.Join(r.Bcc, ", ")},
		{"Subject", encodeRFC2047(subject)},
		{"In-Reply-To", messageID},
		{"References", references},
	}, appendSignature(r.Body, s.signature, r.IsHTML), r.IsHTML)

	return &composed{msg: &gmail.Message{Raw: raw, ThreadId: threadID}, from: s.header}, nil
}

func (c *Client) composeForward(f *Forward) (*composed, error) {
	if f.MessageID == "" {
		return nil, fmt.Errorf("messageID is required")
	}
	if len(f.To) == 0 {
		return nil, fmt.Errorf("at least one recipient is required")
	}

	orig, err := c.GetMessage(f.MessageID)
	if err != nil {
		return nil, fmt.Errorf("failed to get original message: %w", err)
	}

	originalFrom := HeaderValue(orig, "From")
	originalTo := HeaderValue(orig, "To")
	originalSubject := HeaderValue(orig, "Subject")
	originalDate := HeaderValue(orig, "Date")

	subject := originalSubject
	lower := strings.ToLower(subject)
	if !strings.HasPrefix(lower, "fwd:") && !strings.HasPrefix(lower, "fw:") {
		subject = "Fwd: " + subject
	}

	// The original body: HTML when forwarding as HTML and it has one, else text
	var originalBody string
	if f.IsHTML {
		originalBody, _ = c.GetMessageBody(f.MessageID, "html")
	}
	if originalBody == "" {
		originalBody, _ = c.GetMessageBody(f.MessageID, "text")
	}

	s, err := c.resolveSender(f.From, recipients(orig, "To", "Cc"))
	if err != nil {
		return nil, err
	}

	// The signature goes after the additional text, before the forwarded part
	body := forwardedBody(appendSignature(f.AdditionalBody, s.signature, f.IsHTML),
		originalFrom, originalDate, originalSubject, originalTo, originalBody, f.IsHTML)

	raw := buildRaw([]headerLine{
		{"From", s.header},
		{"To", strings.Join(f.To, ", ")},
		{"Cc", strings.Join(f.Cc, ", ")},
		{"Bcc", strings.Join(f.Bcc, ", ")},
		{"Subject", encodeRFC2047(subject)},
	}, body, f.IsHTML)

	return &composed{msg: &gmail.Message{Raw: raw}, from: s.header}, nil
}

// forwardedBody puts the additional text above Gmail's forwarded-message block.
func forwardedBody(additional, from, date, subject, to, original string, isHTML bool) string {
	nl := "\n"
	if isHTML {
		nl = "<br>"
	}
	var b strings.Builder
	b.WriteString(additional + nl + nl)
	b.WriteString("---------- Forwarded message ---------" + nl)
	b.WriteString("From: " + from + nl)
	b.WriteString("Date: " + date + nl)
	b.WriteString("Subject: " + subject + nl)
	b.WriteString("To: " + to + nl + nl)
	b.WriteString(original)
	return b.String()
}

// headerLine is one header line of an outgoing message; empty values are left out.
type headerLine struct {
	name, value string
}

// headerBreaks keeps tool input from starting a header line of its own.
var headerBreaks = strings.NewReplacer("\r", " ", "\n", " ")

// buildRaw renders an RFC 2822 message, base64url-encoded for the Gmail API.
func buildRaw(headers []headerLine, body string, isHTML bool) string {
	var b strings.Builder
	for _, h := range headers {
		if h.value == "" {
			continue
		}
		b.WriteString(h.name + ": " + headerBreaks.Replace(h.value) + "\r\n")
	}
	contentType := "text/plain"
	if isHTML {
		contentType = "text/html"
	}
	b.WriteString("Content-Type: " + contentType + "; charset=\"UTF-8\"\r\n")
	b.WriteString("MIME-Version: 1.0\r\n\r\n")
	b.WriteString(body)
	return base64.URLEncoding.EncodeToString([]byte(b.String()))
}

// sender is the From header of an outgoing message and its signature.
type sender struct {
	// header is empty when the account's send-as addresses could not be read:
	// then Gmail picks the sender.
	header    string
	signature string
}

// resolveSender reads the account's send-as addresses for every message: the
// client lives as long as the server, so a cached list would miss a default
// or a signature changed in Gmail's settings.
func (c *Client) resolveSender(from string, writtenTo []string) (sender, error) {
	resp, err := c.svc.Settings.SendAs.List("me").Do()
	if err != nil {
		if from != "" {
			return sender{}, fmt.Errorf("failed to read the account's send-as addresses for from %q: %w", from, err)
		}
		// Without the list, Gmail picks the sender and the message goes unsigned
		return sender{}, nil
	}
	return pickSender(resp.SendAs, from, writtenTo)
}

// pickSender chooses one of the account's send-as addresses: from when given,
// which must be one of them; else the first of writtenTo that is one; else the
// default. Only verified addresses count (the primary address has no status).
func pickSender(sendAs []*gmail.SendAs, from string, writtenTo []string) (sender, error) {
	usable := make(map[string]*gmail.SendAs, len(sendAs))
	var available []string
	var def *gmail.SendAs
	for _, sa := range sendAs {
		if sa.VerificationStatus != "" && sa.VerificationStatus != "accepted" {
			continue
		}
		usable[strings.ToLower(sa.SendAsEmail)] = sa
		available = append(available, sa.SendAsEmail)
		if sa.IsDefault {
			def = sa
		}
	}

	if from != "" {
		addr, err := mail.ParseAddress(from)
		if err != nil {
			return sender{}, fmt.Errorf("invalid from address %q: %w", from, err)
		}
		sa, ok := usable[strings.ToLower(addr.Address)]
		if !ok {
			sort.Strings(available)
			return sender{}, fmt.Errorf("%s is not a send-as address of this account (available: %s)",
				addr.Address, strings.Join(available, ", "))
		}
		name := addr.Name
		if name == "" {
			name = sa.DisplayName
		}
		return newSender(sa, name), nil
	}

	for _, a := range writtenTo {
		if sa, ok := usable[strings.ToLower(a)]; ok {
			return newSender(sa, sa.DisplayName), nil
		}
	}
	if def != nil {
		return newSender(def, def.DisplayName), nil
	}
	return sender{}, nil
}

func newSender(sa *gmail.SendAs, name string) sender {
	// mail.Address encodes a non-ASCII display name (RFC 2047)
	return sender{
		header:    (&mail.Address{Name: name, Address: sa.SendAsEmail}).String(),
		signature: sa.Signature,
	}
}

// looseAddress finds addresses in a header net/mail cannot parse, such as a
// display name in a charset it does not decode.
var looseAddress = regexp.MustCompile(`[^\s<>,;:"'()]+@[^\s<>,;:"'()]+`)

// recipients returns the addresses in the given headers of m.
func recipients(m *gmail.Message, headers ...string) []string {
	var out []string
	for _, h := range headers {
		v := HeaderValue(m, h)
		if v == "" {
			continue
		}
		list, err := mail.ParseAddressList(v)
		if err != nil {
			out = append(out, looseAddress.FindAllString(v, -1)...)
			continue
		}
		for _, a := range list {
			out = append(out, a.Address)
		}
	}
	return out
}

// appendSignature adds a send-as signature below the body.
func appendSignature(body, signature string, isHTML bool) string {
	if signature == "" {
		return body
	}
	if isHTML {
		return body + "<br><br>-- <br>" + signature
	}
	return body + "\n\n-- \n" + signature
}

// encodeRFC2047 encodes a header value for non-ASCII characters such as
// German umlauts (RFC 2047); ASCII stays as it is.
func encodeRFC2047(s string) string {
	for _, r := range s {
		if r > 127 {
			return mime.BEncoding.Encode("UTF-8", s)
		}
	}
	return s
}

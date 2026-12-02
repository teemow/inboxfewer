package gmail_tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/teemow/inboxfewer/internal/gmail"
	"github.com/teemow/inboxfewer/internal/google"
	"github.com/teemow/inboxfewer/internal/server"
	"github.com/teemow/inboxfewer/internal/tools/common"
)

const (
	accountDescription = "Account name (default: 'default'). Used to manage multiple Google accounts."
	ccDescription      = "CC email address(es), comma-separated for multiple recipients"
	bccDescription     = "BCC email address(es), comma-separated for multiple recipients"
	isHTMLDescription  = "Whether the body is HTML (default: false for plain text)"

	fromNewDescription = "Send-as address to send from, such as an alias: 'addr' or 'Name <addr>'. " +
		"It must be one of the account's send-as addresses (default: the account's default send-as address)."
	fromReplyDescription = "Send-as address to send from, such as an alias: 'addr' or 'Name <addr>'. " +
		"It must be one of the account's send-as addresses (default: the send-as address the original " +
		"message was sent to, else the account's default send-as address)."
)

// RegisterEmailTools registers email-related tools with the MCP server.
// Drafts send nothing and are always available; sending needs !readOnly.
func RegisterEmailTools(s *mcpserver.MCPServer, sc *server.ServerContext, readOnly bool) error {
	createDraftTool := mcp.NewTool("gmail_create_draft",
		mcp.WithDescription("Save an email as a Gmail draft without sending it: a new email, or with "+
			"replyToMessageId a reply in that message's thread. The draft appears in Gmail's Drafts, "+
			"where it can be reviewed, edited and sent."),
		mcp.WithString("account", mcp.Description(accountDescription)),
		mcp.WithString("from", mcp.Description(fromReplyDescription)),
		mcp.WithString("to",
			mcp.Description("Recipient email address(es), comma-separated for multiple recipients. "+
				"Required for a new email; a reply goes to the original's Reply-To or sender."),
		),
		mcp.WithString("subject",
			mcp.Description("Email subject. Required for a new email; a reply takes the original's with 'Re: '."),
		),
		mcp.WithString("body",
			mcp.Required(),
			mcp.Description("Email body content"),
		),
		mcp.WithString("replyToMessageId",
			mcp.Description("The ID of a message to reply to: the draft becomes a reply in its thread"),
		),
		mcp.WithString("cc", mcp.Description(ccDescription)),
		mcp.WithString("bcc", mcp.Description(bccDescription)),
		mcp.WithBoolean("isHTML", mcp.Description(isHTMLDescription)),
	)

	s.AddTool(createDraftTool, common.InstrumentedToolHandlerWithService(
		"gmail_create_draft", "gmail", "create", sc,
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleCreateDraft(ctx, request, sc)
		}))

	// Only register sending tools if not in read-only mode
	if readOnly {
		return nil
	}

	sendEmailTool := mcp.NewTool("gmail_send_email",
		mcp.WithDescription("Send an email through Gmail"),
		mcp.WithString("account", mcp.Description(accountDescription)),
		mcp.WithString("from", mcp.Description(fromNewDescription)),
		mcp.WithString("to",
			mcp.Required(),
			mcp.Description("Recipient email address(es), comma-separated for multiple recipients"),
		),
		mcp.WithString("subject",
			mcp.Required(),
			mcp.Description("Email subject"),
		),
		mcp.WithString("body",
			mcp.Required(),
			mcp.Description("Email body content"),
		),
		mcp.WithString("cc", mcp.Description(ccDescription)),
		mcp.WithString("bcc", mcp.Description(bccDescription)),
		mcp.WithBoolean("isHTML", mcp.Description(isHTMLDescription)),
	)

	s.AddTool(sendEmailTool, common.InstrumentedToolHandlerWithService(
		"gmail_send_email", "gmail", "send", sc,
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleSendEmail(ctx, request, sc)
		}))

	replyToEmailTool := mcp.NewTool("gmail_reply_to_email",
		mcp.WithDescription("Reply to an existing email message in a thread"),
		mcp.WithString("account", mcp.Description(accountDescription)),
		mcp.WithString("from", mcp.Description(fromReplyDescription)),
		mcp.WithString("messageId",
			mcp.Required(),
			mcp.Description("The ID of the message to reply to"),
		),
		mcp.WithString("threadId",
			mcp.Description("The ID of the email thread (default: the thread of messageId)"),
		),
		mcp.WithString("body",
			mcp.Required(),
			mcp.Description("Reply body content"),
		),
		mcp.WithString("cc", mcp.Description(ccDescription)),
		mcp.WithString("bcc", mcp.Description(bccDescription)),
		mcp.WithBoolean("isHTML", mcp.Description(isHTMLDescription)),
	)

	s.AddTool(replyToEmailTool, common.InstrumentedToolHandlerWithService(
		"gmail_reply_to_email", "gmail", "send", sc,
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleReplyToEmail(ctx, request, sc)
		}))

	forwardEmailTool := mcp.NewTool("gmail_forward_email",
		mcp.WithDescription("Forward an existing email message to new recipients"),
		mcp.WithString("account", mcp.Description(accountDescription)),
		mcp.WithString("from", mcp.Description(fromReplyDescription)),
		mcp.WithString("messageId",
			mcp.Required(),
			mcp.Description("The ID of the message to forward"),
		),
		mcp.WithString("to",
			mcp.Required(),
			mcp.Description("Recipient email address(es), comma-separated for multiple recipients"),
		),
		mcp.WithString("additionalBody",
			mcp.Description("Additional message to add before the forwarded content"),
		),
		mcp.WithString("cc", mcp.Description(ccDescription)),
		mcp.WithString("bcc", mcp.Description(bccDescription)),
		mcp.WithBoolean("isHTML", mcp.Description(isHTMLDescription)),
	)

	s.AddTool(forwardEmailTool, common.InstrumentedToolHandlerWithService(
		"gmail_forward_email", "gmail", "send", sc,
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleForwardEmail(ctx, request, sc)
		}))

	return nil
}

func handleCreateDraft(ctx context.Context, request mcp.CallToolRequest, sc *server.ServerContext) (*mcp.CallToolResult, error) {
	args := request.GetArguments()

	body := stringArg(args, "body")
	if body == "" {
		return mcp.NewToolResultError("'body' field is required"), nil
	}
	replyTo := stringArg(args, "replyToMessageId")
	to := splitEmailAddresses(stringArg(args, "to"))
	subject := stringArg(args, "subject")
	if replyTo != "" && (len(to) > 0 || subject != "") {
		return mcp.NewToolResultError("a reply draft takes 'to' and 'subject' from the original message; " +
			"leave them out, or add recipients with 'cc'"), nil
	}
	if replyTo == "" && (len(to) == 0 || subject == "") {
		return mcp.NewToolResultError("'to' and 'subject' are required for a new email " +
			"(or give 'replyToMessageId' for a reply)"), nil
	}

	client, errResult := gmailClient(ctx, sc, args)
	if errResult != nil {
		return errResult, nil
	}

	from := stringArg(args, "from")
	cc := splitEmailAddresses(stringArg(args, "cc"))
	bcc := splitEmailAddresses(stringArg(args, "bcc"))
	isHTML := boolArg(args, "isHTML")

	var draft *gmail.OutgoingResult
	var err error
	if replyTo != "" {
		draft, err = client.DraftReply(&gmail.Reply{
			MessageID: replyTo, From: from, Body: body, Cc: cc, Bcc: bcc, IsHTML: isHTML,
		})
	} else {
		draft, err = client.DraftEmail(&gmail.EmailMessage{
			From: from, To: to, Cc: cc, Bcc: bcc, Subject: subject, Body: body, IsHTML: isHTML,
		})
	}
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to save draft: %v", err)), nil
	}

	result := fmt.Sprintf("Draft saved, not sent.\nDraft ID: %s\nThread ID: %s\nFrom: %s",
		draft.ID, draft.ThreadID, fromOrDefault(draft.From))
	if replyTo != "" {
		result += fmt.Sprintf("\nIn reply to: %s", replyTo)
	} else {
		result += fmt.Sprintf("\nTo: %s\nSubject: %s", strings.Join(to, ", "), subject)
	}
	return mcp.NewToolResultText(result + copyLines(cc, bcc)), nil
}

func handleSendEmail(ctx context.Context, request mcp.CallToolRequest, sc *server.ServerContext) (*mcp.CallToolResult, error) {
	args := request.GetArguments()

	to := splitEmailAddresses(stringArg(args, "to"))
	if len(to) == 0 {
		return mcp.NewToolResultError("'to' field is required"), nil
	}
	subject := stringArg(args, "subject")
	if subject == "" {
		return mcp.NewToolResultError("'subject' field is required"), nil
	}
	body := stringArg(args, "body")
	if body == "" {
		return mcp.NewToolResultError("'body' field is required"), nil
	}

	client, errResult := gmailClient(ctx, sc, args)
	if errResult != nil {
		return errResult, nil
	}

	cc := splitEmailAddresses(stringArg(args, "cc"))
	bcc := splitEmailAddresses(stringArg(args, "bcc"))
	sent, err := client.SendEmail(&gmail.EmailMessage{
		From:    stringArg(args, "from"),
		To:      to,
		Cc:      cc,
		Bcc:     bcc,
		Subject: subject,
		Body:    body,
		IsHTML:  boolArg(args, "isHTML"),
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to send email: %v", err)), nil
	}

	result := fmt.Sprintf("Email sent successfully!\nMessage ID: %s\nFrom: %s\nTo: %s\nSubject: %s",
		sent.ID, fromOrDefault(sent.From), strings.Join(to, ", "), subject)
	return mcp.NewToolResultText(result + copyLines(cc, bcc)), nil
}

func handleReplyToEmail(ctx context.Context, request mcp.CallToolRequest, sc *server.ServerContext) (*mcp.CallToolResult, error) {
	args := request.GetArguments()

	messageID := stringArg(args, "messageId")
	if messageID == "" {
		return mcp.NewToolResultError("'messageId' field is required"), nil
	}
	body := stringArg(args, "body")
	if body == "" {
		return mcp.NewToolResultError("'body' field is required"), nil
	}

	client, errResult := gmailClient(ctx, sc, args)
	if errResult != nil {
		return errResult, nil
	}

	cc := splitEmailAddresses(stringArg(args, "cc"))
	bcc := splitEmailAddresses(stringArg(args, "bcc"))
	sent, err := client.ReplyToEmail(&gmail.Reply{
		MessageID: messageID,
		ThreadID:  stringArg(args, "threadId"),
		From:      stringArg(args, "from"),
		Body:      body,
		Cc:        cc,
		Bcc:       bcc,
		IsHTML:    boolArg(args, "isHTML"),
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to send reply: %v", err)), nil
	}

	result := fmt.Sprintf("Reply sent successfully!\nMessage ID: %s\nThread ID: %s\nFrom: %s",
		sent.ID, sent.ThreadID, fromOrDefault(sent.From))
	return mcp.NewToolResultText(result + copyLines(cc, bcc)), nil
}

func handleForwardEmail(ctx context.Context, request mcp.CallToolRequest, sc *server.ServerContext) (*mcp.CallToolResult, error) {
	args := request.GetArguments()

	messageID := stringArg(args, "messageId")
	if messageID == "" {
		return mcp.NewToolResultError("'messageId' field is required"), nil
	}
	to := splitEmailAddresses(stringArg(args, "to"))
	if len(to) == 0 {
		return mcp.NewToolResultError("'to' field is required"), nil
	}

	client, errResult := gmailClient(ctx, sc, args)
	if errResult != nil {
		return errResult, nil
	}

	cc := splitEmailAddresses(stringArg(args, "cc"))
	bcc := splitEmailAddresses(stringArg(args, "bcc"))
	sent, err := client.ForwardEmail(&gmail.Forward{
		MessageID:      messageID,
		From:           stringArg(args, "from"),
		To:             to,
		Cc:             cc,
		Bcc:            bcc,
		AdditionalBody: stringArg(args, "additionalBody"),
		IsHTML:         boolArg(args, "isHTML"),
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to forward email: %v", err)), nil
	}

	result := fmt.Sprintf("Email forwarded successfully!\nMessage ID: %s\nFrom: %s\nTo: %s",
		sent.ID, fromOrDefault(sent.From), strings.Join(to, ", "))
	return mcp.NewToolResultText(result + copyLines(cc, bcc)), nil
}

// gmailClient returns the Gmail client for the call's account, or the tool
// error to answer with.
func gmailClient(ctx context.Context, sc *server.ServerContext, args map[string]interface{}) (*gmail.Client, *mcp.CallToolResult) {
	account := common.GetAccountFromArgs(ctx, args)
	if client := sc.GmailClientForAccount(account); client != nil {
		return client, nil
	}
	if !gmail.HasTokenForAccount(account) {
		return nil, mcp.NewToolResultError(google.GetAuthenticationErrorMessage(account))
	}
	client, err := gmail.NewClientForAccount(ctx, account)
	if err != nil {
		return nil, mcp.NewToolResultError(fmt.Sprintf("Failed to create Gmail client for account %s: %v", account, err))
	}
	sc.SetGmailClientForAccount(account, client)
	return client, nil
}

func stringArg(args map[string]interface{}, key string) string {
	v, _ := args[key].(string)
	return v
}

func boolArg(args map[string]interface{}, key string) bool {
	v, _ := args[key].(bool)
	return v
}

// fromOrDefault names the sender for a tool result.
func fromOrDefault(from string) string {
	if from == "" {
		return "(Gmail's default: the account's send-as addresses could not be read)"
	}
	return from
}

func copyLines(cc, bcc []string) string {
	var s string
	if len(cc) > 0 {
		s += "\nCC: " + strings.Join(cc, ", ")
	}
	if len(bcc) > 0 {
		s += "\nBCC: " + strings.Join(bcc, ", ")
	}
	return s
}

// splitEmailAddresses splits a comma-separated string of email addresses
func splitEmailAddresses(addresses string) []string {
	if addresses == "" {
		return nil
	}

	parts := strings.Split(addresses, ",")
	result := make([]string, 0, len(parts))
	for _, addr := range parts {
		trimmed := strings.TrimSpace(addr)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

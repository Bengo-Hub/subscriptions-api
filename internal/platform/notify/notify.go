// Package notify sends emails through notifications-api as the platform, and reads where the
// platform's own alerts go. Tenant emails that belong to an event go out by the outbox instead.
package notify

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
)

// AlertChannels is where platform alerts go: auth-api's platform_alert_channels.
type AlertChannels struct {
	SlackWebhook string // a secret; empty when none is set
	Emails       []string
}

// LoadAlertChannels reads the channels the platform admins set in auth-api.
func LoadAlertChannels(ctx context.Context, auth *serviceclient.Client, internalKey string) (AlertChannels, error) {
	resp, err := auth.Get(ctx, "/api/v1/s2s/platform-alert-settings", map[string]string{"X-API-Key": internalKey})
	if err != nil {
		return AlertChannels{}, fmt.Errorf("platform alert settings: %w", err)
	}
	if !resp.IsSuccess() {
		return AlertChannels{}, fmt.Errorf("platform alert settings: status %d", resp.StatusCode)
	}
	var ch struct {
		Slack string `json:"slack_webhook_url"`
		Email string `json:"alert_email_to"`
	}
	if err := resp.DecodeJSON(&ch); err != nil {
		return AlertChannels{}, fmt.Errorf("platform alert settings: %w", err)
	}
	out := AlertChannels{Emails: splitAddresses(ch.Email)}
	if strings.HasPrefix(ch.Slack, "https://") {
		out.SlackWebhook = ch.Slack
	}
	return out, nil
}

func splitAddresses(list string) []string {
	var out []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// Email is one message on the shared generic template.
type Email struct {
	To      []string
	Subject string
	// Name is who is greeted, Title the heading and Message the text.
	Name, Title, Message string
	// ActionLink adds a button; ActionText is its label.
	ActionLink, ActionText string
	Attachments            []Attachment
	// Key makes a repeated send of the same message harmless for a day.
	Key string
}

// Attachment is a file sent with an email.
type Attachment struct {
	Filename, ContentType string
	Content               []byte
}

// SendEmail queues e. nil means notifications-api accepted it.
func SendEmail(ctx context.Context, notifications *serviceclient.Client, internalKey string, e Email) error {
	data := map[string]any{"name": e.Name, "title": e.Title, "message": e.Message}
	if e.ActionLink != "" {
		data["action_link"], data["action_text"] = e.ActionLink, e.ActionText
	}
	body := map[string]any{
		"channel": "email", "tenant": "codevertex", "template": "shared/generic_notification", "to": e.To,
		"data": data, "metadata": map[string]any{"subject": e.Subject},
	}
	if len(e.Attachments) > 0 {
		files := make([]map[string]string, 0, len(e.Attachments))
		for _, a := range e.Attachments {
			files = append(files, map[string]string{
				"filename": a.Filename, "contentType": a.ContentType, "content": base64.StdEncoding.EncodeToString(a.Content),
			})
		}
		body["attachments"] = files
	}
	resp, err := notifications.Post(ctx, "/api/v1/notifications/messages", body,
		map[string]string{"X-API-Key": internalKey, "Idempotency-Key": e.Key})
	if err != nil {
		return err
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

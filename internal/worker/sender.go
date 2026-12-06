package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"time"

	"airletter/internal/campaign"
	"airletter/internal/config"
	"airletter/internal/google/gmail"
	"airletter/internal/mailer"
	"airletter/internal/queue"
	"airletter/internal/redis"
	"airletter/internal/token"
	"airletter/internal/user"

	"github.com/hibiken/asynq"
)

// Sender handles email:send tasks: one task sends one email to one recipient
type Sender struct {
	campaigns *campaign.Repository
	users     *user.Service
	tokens    *token.Service
	gmail     *gmail.Service
	redis     *redis.Client
	cfg       *config.Config
	// public site address for the footer links
	siteURL string
	// signs unsubscribe links
	unsubKey []byte
}

func NewSender(campaigns *campaign.Repository, users *user.Service, tokens *token.Service, gm *gmail.Service, rdb *redis.Client, cfg *config.Config) *Sender {
	return &Sender{campaigns: campaigns, users: users, tokens: tokens, gmail: gm, redis: rdb, cfg: cfg, siteURL: cfg.FrontendURL, unsubKey: cfg.UnsubscribeKey()}
}

func (s *Sender) Handle(ctx context.Context, t *asynq.Task) error {
	var p queue.SendEmailPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("sender: bad payload: %v: %w", err, asynq.SkipRetry)
	}

	rec, err := s.campaigns.FindRecipient(ctx, p.RecipientID)
	if errors.Is(err, campaign.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sender: find recipient: %w", err)
	}
	if rec.Status != campaign.RecipientQueued && rec.Status != campaign.RecipientSending {
		return nil
	}

	// Delayed and retried tasks can become ready together. Apply the pause
	// here too so they cannot send back-to-back when the queue catches up.
	lease := queue.SendTaskTimeout + time.Duration(config.MaxSendIntervalSeconds)*time.Second
	release, err := s.redis.AcquireSendSlot(ctx, rec.UserID, lease)
	if err != nil {
		return fmt.Errorf("sender: acquire send slot: %w", err)
	}
	var pause time.Duration
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := release(releaseCtx, pause); err != nil {
			slog.Error("sender: release send slot", "err", err, "user_id", rec.UserID)
		}
	}()

	// Recheck after waiting: the recipient could have been cancelled or sent.
	ok, err := s.campaigns.StartSending(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("sender: start: %w", err)
	}
	if !ok {
		return nil
	}

	c, err := s.campaigns.FindWithAttachments(ctx, rec.CampaignID)
	if err != nil {
		return fmt.Errorf("sender: find campaign: %w", err)
	}

	switch c.Status {
	case campaign.StatusCancelled:
		return s.campaigns.SetRecipientStatus(ctx, rec.ID, campaign.RecipientCancelled)
	case campaign.StatusPaused:
		return s.campaigns.SetRecipientStatus(ctx, rec.ID, campaign.RecipientPending)
	}

	// the address may have unsubscribed after the campaign was created
	unsubscribed, err := s.campaigns.IsUnsubscribed(ctx, rec.UserID, rec.Email)
	if err != nil {
		return fmt.Errorf("sender: check unsubscribe: %w", err)
	}
	if unsubscribed {
		return s.campaigns.SetRecipientStatus(ctx, rec.ID, campaign.RecipientUnsubscribed)
	}

	u, err := s.users.FindByID(c.UserID)
	if err != nil || u == nil {
		return fmt.Errorf("sender: find user %d: %v", c.UserID, err)
	}

	// From must be the connected Gmail address: Gmail rewrites any other one
	acc, err := s.tokens.GoogleAccount(u.ID)
	if err != nil {
		return fmt.Errorf("sender: google account: %w", err)
	}
	from := acc.Email
	if from == "" {
		from = u.Email
	}

	raw, err := mailer.Build(buildMessage(c, from, rec.Email, s.siteURL, campaign.UnsubscribeToken(s.unsubKey, rec.ID)))
	if err != nil {
		_ = s.campaigns.MarkFailed(ctx, rec.ID, "build message: "+err.Error())
		return fmt.Errorf("sender: build message: %v: %w", err, asynq.SkipRetry)
	}

	pause = s.cfg.SendPause(c.SendIntervalSeconds)
	msg, err := s.gmail.Send(ctx, u.ID, raw)
	if err == nil {
		if err := s.campaigns.MarkSent(ctx, rec.ID, msg.Id, msg.ThreadId); err != nil {
			// the email is already sent; don't retry, just log
			slog.Error("sender: mark sent", "err", err, "recipient_id", rec.ID)
		}
		if err := s.redis.IncrDailySentCount(ctx, u.ID); err != nil {
			slog.Error("sender: incr daily count", "err", err, "user_id", u.ID)
		}
		return nil
	}

	return s.handleSendError(ctx, err, u.ID, rec.ID)
}

func (s *Sender) handleSendError(ctx context.Context, sendErr error, userID, recipientID uint) error {
	switch classify(sendErr) {
	case errReauth:
		slog.Warn("sender: google access revoked, pausing campaigns", "user_id", userID, "err", sendErr)
		if err := s.tokens.Invalidate(userID); err != nil {
			slog.Error("sender: invalidate token", "err", err, "user_id", userID)
		}
		if err := s.campaigns.PauseUser(ctx, userID, campaign.PauseReauthRequired); err != nil {
			return fmt.Errorf("sender: pause user: %w", err)
		}
		return fmt.Errorf("sender: reauth required: %v: %w", sendErr, asynq.SkipRetry)

	case errPermanent:
		if err := s.campaigns.MarkFailed(ctx, recipientID, sendErr.Error()); err != nil {
			return fmt.Errorf("sender: mark failed: %w", err)
		}
		return fmt.Errorf("sender: permanent error: %v: %w", sendErr, asynq.SkipRetry)

	default:
		retried, _ := asynq.GetRetryCount(ctx)
		maxRetry, _ := asynq.GetMaxRetry(ctx)
		if retried >= maxRetry {
			if err := s.campaigns.MarkFailed(ctx, recipientID, "retries exhausted: "+sendErr.Error()); err != nil {
				return fmt.Errorf("sender: mark failed: %w", err)
			}
		}
		return fmt.Errorf("sender: send: %w", sendErr)
	}
}

// buildMessage renders the campaign for one recipient. Every email carries an
// unsubscribe link and List-Unsubscribe headers; unsubToken identifies the recipient.
func buildMessage(c *campaign.Campaign, from, to, siteURL, unsubToken string) mailer.Message {
	m := mailer.Message{
		From:           mail.Address{Name: c.SenderName, Address: from},
		To:             to,
		Subject:        c.Subject,
		UnsubscribeURL: siteURL + "/api/unsubscribe/" + unsubToken,
	}
	if c.BodyFormat == campaign.FormatText {
		m.Text = c.Body
	} else {
		m.HTML = c.Body
	}

	for _, a := range c.Attachments {
		if a.ContentID != "" && m.HTML != "" {
			m.Inline = append(m.Inline, mailer.Inline{ContentID: a.ContentID, Filename: a.Filename, MimeType: a.MimeType, Content: a.Content})
			continue
		}
		m.Attachments = append(m.Attachments, mailer.Attachment{Filename: a.Filename, MimeType: a.MimeType, Content: a.Content})
	}
	addFooter(&m, c.Locale, siteURL, unsubToken, c.Branded)
	return m
}

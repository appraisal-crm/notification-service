package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/appraisal-crm/notification-service/internal/domain"
	"github.com/appraisal-crm/notification-service/internal/repository"
	"github.com/appraisal-crm/notification-service/internal/sender"
	"github.com/appraisal-crm/notification-service/internal/templates"
	"github.com/google/uuid"
)

type Service interface {
	DispatchEvent(ctx context.Context, env domain.EventEnvelope) error
	ListUserNotifications(ctx context.Context, recipientID uuid.UUID) ([]*domain.Notification, error)
	MarkAsRead(ctx context.Context, id uuid.UUID, recipientID uuid.UUID) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Notification, error)
}

type notificationService struct {
	repo            repository.NotificationRepository
	sender          sender.Sender
	renderer        *templates.Renderer
	clientPortalURL string
	officePortalURL string
	defaultLocale   templates.Locale
	appraiserEmails []string
}

func NewNotificationService(
	repo repository.NotificationRepository,
	sender sender.Sender,
	renderer *templates.Renderer,
	clientPortalURL string,
	officePortalURL string,
	appraiserEmails ...string,
) Service {
	return &notificationService{
		repo:            repo,
		sender:          sender,
		renderer:        renderer,
		clientPortalURL: clientPortalURL,
		officePortalURL: officePortalURL,
		defaultLocale:   templates.LocaleRU,
		appraiserEmails: appraiserEmails,
	}
}

// DispatchEvent routes an incoming Kafka domain event to the appropriate notification handler.
func (s *notificationService) DispatchEvent(ctx context.Context, env domain.EventEnvelope) error {
	switch env.EventType {
	case domain.EventTypeRequestCreated:
		return s.handleRequestCreated(ctx, env)
	case domain.EventTypeRequestStatusChanged:
		return s.handleRequestStatusChanged(ctx, env)
	default:
		slog.InfoContext(ctx, "ignoring unhandled event type", "event_type", env.EventType, "event_id", env.EventID)
		return nil
	}
}

func (s *notificationService) handleRequestCreated(ctx context.Context, env domain.EventEnvelope) error {
	var data domain.RequestCreatedData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		slog.WarnContext(ctx, "skipping invalid request.created payload", "event_id", env.EventID, "error", err)
		return nil
	}

	if data.ClientID == uuid.Nil {
		slog.WarnContext(ctx, "request.created missing client_id", "event_id", env.EventID)
		return nil
	}

	reqID := env.RequestID.String()
	var deliveryErrors []error
	if data.Email != "" {
		subject, body, err := s.renderer.RenderRequestCreatedClient(s.defaultLocale, reqID, data.Email,
			data.PhoneNumber, data.ObjectType, data.Address, s.clientPortalURL)
		if err != nil {
			return err
		}
		deliveryErrors = append(deliveryErrors, s.sendAndRecord(ctx,
			newNotification(env, "client:"+data.ClientID.String(), &data.ClientID, &data.Email, subject, body)))
	}

	subject, body, err := s.renderer.RenderRequestCreatedStaff(s.defaultLocale, reqID, data.Email,
		data.PhoneNumber, data.ObjectType, data.Address, s.officePortalURL)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, address := range s.appraiserEmails {
		address = strings.TrimSpace(address)
		key := strings.ToLower(address)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		deliveryErrors = append(deliveryErrors, s.sendAndRecord(ctx,
			newNotification(env, "appraiser:"+key, nil, &address, subject, body)))
	}
	return errors.Join(deliveryErrors...)
}

func (s *notificationService) handleRequestStatusChanged(ctx context.Context, env domain.EventEnvelope) error {
	var data domain.RequestStatusChangedData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		slog.WarnContext(ctx, "skipping invalid request.status_changed payload", "event_id", env.EventID, "error", err)
		return nil
	}
	// Older envelopes cannot identify a recipient. Ignore them instead of writing
	// an in-app notification that can never be delivered.
	if data.ClientID == uuid.Nil {
		return nil
	}

	reqID := env.RequestID.String()
	var subject, body string
	var err error
	switch data.NewStatus {
	case "inspection_scheduled":
		subject, body, err = s.renderer.RenderInspectionScheduledClient(s.defaultLocale, reqID, s.clientPortalURL)
	case "appraisal":
		subject, body, err = s.renderer.RenderAppraisalStarted(s.defaultLocale, reqID, s.clientPortalURL)
	case "report_sent":
		subject, body, err = s.renderer.RenderReportReadyClient(s.defaultLocale, reqID, s.clientPortalURL)
	case "closed":
		subject, body, err = s.renderer.RenderRequestClosed(s.defaultLocale, reqID, s.clientPortalURL)
	default:
		return nil
	}
	if err != nil {
		return err
	}

	clientKey := "client:" + data.ClientID.String()
	inAppErr := s.sendAndRecord(ctx, newNotification(env, clientKey, &data.ClientID, nil, subject, body))
	if data.NewStatus != "report_sent" || data.ClientEmail == "" {
		return inAppErr
	}
	emailErr := s.sendAndRecord(ctx, newNotification(env, clientKey+":report-email", &data.ClientID, &data.ClientEmail, subject, body))
	return errors.Join(inAppErr, emailErr)
}

func newNotification(env domain.EventEnvelope, recipientKey string, recipientID *uuid.UUID, address *string, subject, body string) *domain.Notification {
	channel := domain.ChannelInApp
	if address != nil {
		channel = domain.ChannelEmail
	}
	now := time.Now().UTC()
	return &domain.Notification{
		ID: uuid.NewSHA1(env.EventID, []byte(recipientKey)), RecipientID: recipientID,
		Channel: channel, RecipientAddress: address, EventType: env.EventType, RequestID: &env.RequestID,
		Subject: &subject, Body: body, Status: domain.StatusPending, CreatedAt: now, UpdatedAt: now,
	}
}

// A Kafka retry resumes failed recipients. A recipient marked sent is skipped.
func (s *notificationService) sendAndRecord(ctx context.Context, n *domain.Notification) error {
	if err := s.repo.Create(ctx, n); err != nil {
		return fmt.Errorf("create notification in db: %w", err)
	}
	saved, err := s.repo.GetByID(ctx, n.ID)
	if err != nil {
		return err
	}
	if saved.Status == domain.StatusSent {
		return nil
	}
	if saved.Channel == domain.ChannelEmail {
		if err := s.sender.Send(ctx, saved); err != nil {
			return errors.Join(err, s.repo.MarkFailed(ctx, n.ID, time.Now().UTC()))
		}
	}
	now := time.Now().UTC()
	return s.repo.MarkSent(ctx, n.ID, now, now)
}

func (s *notificationService) ListUserNotifications(ctx context.Context, recipientID uuid.UUID) ([]*domain.Notification, error) {
	return s.repo.ListByRecipient(ctx, recipientID)
}

func (s *notificationService) MarkAsRead(ctx context.Context, id uuid.UUID, recipientID uuid.UUID) error {
	n, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}

	if n.RecipientID == nil || *n.RecipientID != recipientID {
		return domain.ErrForbidden
	}

	now := time.Now().UTC()
	return s.repo.MarkRead(ctx, id, now, now)
}

func (s *notificationService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Notification, error) {
	return s.repo.GetByID(ctx, id)
}

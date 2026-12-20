package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/tenants"
	"tripwireserver/internal/util"
)

// QueueNotifier implements monitor.Mailer by persisting a notification job
// instead of sending inline. Evaluation never waits on SMTP — the worker
// delivers asynchronously with retries. Enqueue is idempotent via DedupeKey
// so repeated evaluations can't double-email.
type QueueNotifier struct {
	store Store
}

// NewQueueNotifier wires the enqueue-only notifier.
func NewQueueNotifier(store Store) *QueueNotifier {
	return &QueueNotifier{store: store}
}

// notificationType maps monitor's event kind to the stored type label.
func notificationType(kind string) string {
	switch kind {
	case "created":
		return TypeNewFinding
	case "escalated":
		return TypeSeverityUp
	case "resolved":
		return TypeResolution
	default:
		return kind
	}
}

// eventVersion distinguishes repeat events of the same type on one finding:
// each severity level is a new escalation; resolution is keyed by ResolvedAt
// so a re-resolve can't double-send; creation is a single v1 event.
func eventVersion(kind string, f *decisions.Finding) string {
	switch kind {
	case "escalated":
		return "sev-" + strings.ToLower(f.Severity)
	case "resolved":
		if f.ResolvedAt != "" {
			return "at-" + f.ResolvedAt
		}
		return "v1"
	default:
		return "v1"
	}
}

// dedupeKey is the idempotency anchor: tenant + finding + event type +
// event version. Two evaluations of the same unresolved finding produce the
// same key → the unique index drops the duplicate.
func dedupeKey(tenantID, findingID, kind, version string) string {
	sum := sha256.Sum256([]byte(tenantID + "|" + findingID + "|" + kind + "|" + version))
	return hex.EncodeToString(sum[:])
}

// SendAlert enqueues the alert. It returns nil even when the insert is a
// duplicate — "already queued" is success from the caller's perspective.
func (q *QueueNotifier) SendAlert(ctx context.Context, tenantID, to string, f *decisions.Finding, decisionTitle, tripwireName, kind string) error {
	if to == "" || f == nil {
		return fmt.Errorf("notification missing recipient or finding")
	}
	if tenantID == "" {
		if tid := tenants.FromContext(ctx); tid != "" {
			tenantID = tid
		}
	}
	subject, body := AlertContent(kind, f, decisionTitle, tripwireName)
	now := time.Now().UTC()
	inserted, err := q.store.Enqueue(ctx, &Job{
		TenantID:         tenantID,
		Recipient:        to,
		Subject:          subject,
		Body:             body,
		NotificationType: notificationType(kind),
		FindingID:        f.ID,
		DedupeKey:        dedupeKey(tenantID, f.ID, kind, eventVersion(kind, f)),
		Status:           JobPending,
		NextAttemptAt:    now,
		CreatedAt:        now,
	})
	if err != nil {
		return fmt.Errorf("enqueue notification: %w", err)
	}
	if !inserted {
		util.Debug("duplicate notification suppressed", "finding", f.ID, "kind", kind)
	}
	return nil
}

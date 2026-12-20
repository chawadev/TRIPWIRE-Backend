// Package notify delivers tripwire alert emails over SMTP. Credentials come
// exclusively from environment variables — nothing is hardcoded. When SMTP
// isn't configured the mailer is nil and alerts are simply skipped (the
// evaluation pipeline must never depend on email delivery).
package notify

import (
	"context"
	"crypto/tls"
	"fmt"
	"html"
	"net"
	"net/smtp"
	"os"
	"strings"
	"time"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

// Config is resolved from the environment once at startup.
type Config struct {
	Host     string // SMTP_HOST
	Port     string // SMTP_PORT (default 587)
	Username string // SMTP_USERNAME
	Password string // SMTP_PASSWORD
	From     string // SMTP_FROM — falls back to username
	FromName string // SMTP_FROM_NAME (default "Tripwire")
}

// LoadConfig reads SMTP settings from env. Configured() reports whether
// enough is present to actually send.
func LoadConfig() Config {
	return Config{
		Host:     os.Getenv("SMTP_HOST"),
		Port:     envOr("SMTP_PORT", "587"),
		Username: os.Getenv("SMTP_USERNAME"),
		Password: os.Getenv("SMTP_PASSWORD"),
		From:     envOr("SMTP_FROM", os.Getenv("SMTP_USERNAME")),
		FromName: envOr("SMTP_FROM_NAME", "Tripwire"),
	}
}

// Configured reports whether SMTP can send: host + from address required;
// username/password only when the server demands auth (most do).
func (c Config) Configured() bool {
	return c.Host != "" && c.From != ""
}

func envOr(k, fb string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fb
}

// Mailer implements monitor.Mailer over SMTP.
type Mailer struct {
	cfg Config
}

// New returns a Mailer, or nil when SMTP isn't configured — callers should
// treat nil as "email disabled".
func New(cfg Config) *Mailer {
	if !cfg.Configured() {
		return nil
	}
	return &Mailer{cfg: cfg}
}

// SendAlert emails a finding lifecycle event. kind is one of
// "created" | "escalated" | "resolved" — it drives the subject line.
// Kept for direct sends; the durable queue uses AlertContent + SendEmail.
func (m *Mailer) SendAlert(ctx context.Context, to string, f *decisions.Finding, decisionTitle, tripwireName, kind string) error {
	subject, body := AlertContent(kind, f, decisionTitle, tripwireName)
	return m.SendEmail(ctx, to, subject, body)
}

// AlertContent renders the subject + HTML body for a finding lifecycle
// event — shared by the direct mailer and the durable queue so queued and
// direct emails are identical.
func AlertContent(kind string, f *decisions.Finding, decisionTitle, tripwireName string) (subject, body string) {
	subject = fmt.Sprintf("[Tripwire] %s — %s", strings.ToUpper(kind), f.Title)
	return subject, buildHTML(kind, f, decisionTitle, tripwireName)
}

// SendEmail delivers one pre-rendered email over SMTP.
func (m *Mailer) SendEmail(ctx context.Context, to, subject, body string) error {
	if to == "" {
		return fmt.Errorf("no recipient")
	}
	addr := net.JoinHostPort(m.cfg.Host, m.cfg.Port)
	msg := strings.Join([]string{
		"From: " + fmt.Sprintf("%s <%s>", m.cfg.FromName, m.cfg.From),
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/html; charset=UTF-8",
		"",
		body,
	}, "\r\n")

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: m.cfg.Host}); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if m.cfg.Username != "" {
		auth := smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := client.Mail(m.cfg.From); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	if err := client.Quit(); err != nil {
		util.Warn("smtp quit failed", "error", err)
	}
	util.Info("alert email sent", "to", to, "subject", subject)
	return nil
}

// severityColor maps finding severity to a badge color (email-safe hex).
func severityColor(sev string) string {
	switch sev {
	case "Critical":
		return "#dc2626"
	case "High":
		return "#ea580c"
	case "Medium":
		return "#d97706"
	case "Low":
		return "#2563eb"
	}
	return "#64748b"
}

// kindStyle drives the header accent + badge for each lifecycle event.
func kindStyle(kind string) (accent, label string) {
	switch kind {
	case "created":
		return "#236afc", "NEW FINDING"
	case "escalated":
		return "#ea580c", "SEVERITY INCREASED"
	case "resolved":
		return "#059669", "RESOLVED"
	}
	return "#643cbb", "TRIPWIRE ALERT"
}

// esc HTML-escapes user/AI-derived content before it enters the template.
func esc(s string) string { return html.EscapeString(s) }

// row renders a label/value line in the details card.
func row(label, value string) string {
	return `<tr>
		<td style="padding:7px 0;font-size:12px;color:#64748b;width:110px;vertical-align:top;">` + esc(label) + `</td>
		<td style="padding:7px 0;font-size:13px;color:#17232b;font-weight:600;">` + esc(value) + `</td>
	</tr>`
}

// para renders a titled prose section.
func para(title, text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return `<div style="margin-top:18px;">
		<div style="font-size:11px;font-weight:700;letter-spacing:0.08em;text-transform:uppercase;color:#643cbb;margin-bottom:6px;">` + esc(title) + `</div>
		<div style="font-size:13.5px;line-height:1.55;color:#334155;">` + esc(text) + `</div>
	</div>`
}

// buildHTML renders a branded HTML alert email. Table-free div layout with
// inline styles only — the subset every mail client renders reliably.
func buildHTML(kind string, f *decisions.Finding, decisionTitle, tripwireName string) string {
	accent, badge := kindStyle(kind)
	sevColor := severityColor(f.Severity)

	var b strings.Builder
	// Preheader: the hidden inbox-preview line, then the document.
	preheader := fmt.Sprintf("%s: %s — severity %s", strings.ToUpper(kind), f.Title, f.Severity)
	b.WriteString(`<!DOCTYPE html><html><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width,initial-scale=1.0"><title>Tripwire alert</title></head><body style="margin:0;padding:0;background:#f1f5f9;">
<div style="display:none;max-height:0;overflow:hidden;mso-hide:all;">` + esc(preheader) + `</div>
<div style="max-width:600px;margin:0 auto;padding:24px 16px;font-family:-apple-system,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <div style="background:#ffffff;border-radius:14px;overflow:hidden;border:1px solid #e2e8f0;box-shadow:0 4px 16px rgba(15,23,42,0.06);">`)

	// Header band — wordmark + event badge
	fmt.Fprintf(&b, `<div style="background:%s;padding:22px 24px 20px;">
		<table role="presentation" width="100%%" cellpadding="0" cellspacing="0"><tr>
			<td style="font-size:17px;font-weight:800;color:#ffffff;letter-spacing:0.02em;">TRIPWIRE</td>
			<td align="right"><span style="display:inline-block;padding:4px 11px;border-radius:999px;background:rgba(255,255,255,0.18);font-size:10.5px;font-weight:700;letter-spacing:0.09em;color:#ffffff;">%s</span></td>
		</tr></table>
	</div>`, accent, badge)

	// Body
	b.WriteString(`<div style="padding:22px 24px;">`)

	// Title + severity chip
	fmt.Fprintf(&b, `<div style="font-size:18px;font-weight:700;color:#17232b;line-height:1.35;margin-bottom:14px;">%s</div>`, esc(f.Title))
	if f.Severity != "" {
		fmt.Fprintf(&b, `<span style="display:inline-block;padding:4px 11px;border-radius:999px;background:%s;color:#ffffff;font-size:11.5px;font-weight:700;letter-spacing:0.04em;">%s</span>`, sevColor, esc(strings.ToUpper(f.Severity)))
	}
	if f.Status != "" {
		fmt.Fprintf(&b, `<span style="display:inline-block;margin-left:6px;padding:4px 11px;border-radius:999px;background:#f1f5f9;color:#475569;font-size:11.5px;font-weight:600;">%s</span>`, esc(f.Status))
	}

	// Details card
	b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="margin-top:18px;background:#f8fafc;border:1px solid #e2e8f0;border-radius:10px;padding:6px 14px;">`)
	b.WriteString(row("Decision", decisionTitle))
	b.WriteString(row("Tripwire", tripwireName))
	b.WriteString(row("Detected", f.DetectedAt))
	b.WriteString(`</table>`)

	// Prose sections
	b.WriteString(para("What happened", f.WhatHappened))
	b.WriteString(para("Why it matters", f.WhyItMatters))
	b.WriteString(para("Recommendation", f.Recommendation))

	// Evidence quotes
	if len(f.Evidence) > 0 {
		b.WriteString(`<div style="margin-top:18px;">
			<div style="font-size:11px;font-weight:700;letter-spacing:0.08em;text-transform:uppercase;color:#643cbb;margin-bottom:6px;">Evidence</div>`)
		for _, e := range f.Evidence {
			fmt.Fprintf(&b, `<div style="margin-bottom:8px;padding:10px 14px;background:#fffbeb;border-left:3px solid #f59e0b;border-radius:0 8px 8px 0;">
				<div style="font-size:12px;font-weight:700;color:#92400e;margin-bottom:3px;">%s</div>
				<div style="font-size:13px;line-height:1.5;color:#44403c;font-style:italic;">&ldquo;%s&rdquo;</div>
			</div>`, esc(e.Label), esc(e.Detail))
		}
		b.WriteString(`</div>`)
	}

	// Footer CTA + note
	fmt.Fprintf(&b, `<div style="margin-top:24px;padding:16px 24px 22px;">
		<div style="padding-top:16px;border-top:1px solid #e2e8f0;">
			<div style="font-size:13px;color:#475569;line-height:1.5;">Open <strong>Tripwire &rarr; Findings</strong> in Jira to review this finding — acknowledge it, snooze it, or resolve the underlying issue.</div>
			<div style="margin-top:10px;font-size:11.5px;color:#94a3b8;line-height:1.5;">You're receiving this because alert emails are enabled in <strong>Settings &rarr; Notifications</strong>. Turn them off anytime — healthy evaluations never send mail.</div>
		</div>
	</div>`)
	b.WriteString(`</div></div></div></body></html>`)
	return b.String()
}

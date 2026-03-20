package notifier

import (
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/smtp"
	"strings"
	"sync"
	"time"

	"rent-aggregator/models"
)

// Email отправляет уведомления по SMTP.
// Буферизует объявления и отправляет дайджестом через Flush().
type Email struct {
	host     string
	port     string
	from     string
	password string
	to       string

	mu     sync.Mutex
	client *smtp.Client
	buffer []models.Listing
}

const smtpTimeout = 30 * time.Second

func NewEmail(smtpAddr, from, password, to string) (*Email, error) {
	parts := strings.SplitN(smtpAddr, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("email: invalid smtp address %q (expected host:port)", smtpAddr)
	}

	log.Printf("Email нотификатор: %s → %s (дайджест)", from, to)
	return &Email{
		host:     parts[0],
		port:     parts[1],
		from:     from,
		password: password,
		to:       to,
	}, nil
}

func (e *Email) Name() string { return "email" }

// Send буферизует объявление. Реальная отправка — через Flush().
func (e *Email) Send(l models.Listing) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.buffer = append(e.buffer, l)
	return nil
}

// Flush отправляет все накопленные объявления одним письмом-дайджестом.
func (e *Email) Flush() error {
	e.mu.Lock()
	listings := e.buffer
	e.buffer = nil
	e.mu.Unlock()

	if len(listings) == 0 {
		return nil
	}

	log.Printf("[email] sending digest: %d listings", len(listings))

	subject := encodeSubject(fmt.Sprintf("[Аренда] %d новых объявлений", len(listings)))
	if len(listings) == 1 {
		subject = encodeSubject(formatEmailSubject(listings[0]))
	}

	body := buildDigestHTML(listings)

	if err := e.ensureConnected(); err != nil {
		return fmt.Errorf("email connect: %w", err)
	}

	if err := e.sendRaw(subject, body); err != nil {
		// Переподключение и повтор.
		_ = e.client.Close()
		e.client = nil
		if err2 := e.ensureConnected(); err2 != nil {
			return fmt.Errorf("email reconnect: %w", err2)
		}
		if err2 := e.sendRaw(subject, body); err2 != nil {
			_ = e.client.Close()
			e.client = nil
			return fmt.Errorf("email send retry: %w", err2)
		}
	}

	return nil
}

// Close закрывает SMTP-соединение.
func (e *Email) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client != nil {
		_ = e.client.Quit()
		e.client = nil
	}
}

func (e *Email) ensureConnected() error {
	if e.client != nil {
		// Проверим что соединение живо.
		if err := e.client.Noop(); err == nil {
			return nil
		}
		_ = e.client.Close()
		e.client = nil
	}
	return e.connect()
}

func (e *Email) connect() error {
	addr := e.host + ":" + e.port
	conn, err := net.DialTimeout("tcp", addr, smtpTimeout)
	if err != nil {
		return err
	}

	c, err := smtp.NewClient(conn, e.host)
	if err != nil {
		_ = conn.Close()
		return err
	}

	if err := c.StartTLS(&tls.Config{ServerName: e.host}); err != nil {
		_ = c.Close()
		return fmt.Errorf("STARTTLS: %w", err)
	}

	auth := smtp.PlainAuth("", e.from, e.password, e.host)
	if err := c.Auth(auth); err != nil {
		_ = c.Close()
		return fmt.Errorf("auth: %w", err)
	}

	e.client = c
	return nil
}

func (e *Email) sendRaw(subject, body string) error {
	var msg strings.Builder
	msg.WriteString("From: " + e.from + "\r\n")
	msg.WriteString("To: " + e.to + "\r\n")
	msg.WriteString("Subject: " + subject + "\r\n")
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/html; charset=utf-8\r\n")
	msg.WriteString("\r\n")
	msg.WriteString(body)

	if err := e.client.Mail(e.from); err != nil {
		return err
	}
	if err := e.client.Rcpt(e.to); err != nil {
		return err
	}
	w, err := e.client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg.String())); err != nil {
		return err
	}
	return w.Close()
}

// --- Formatting ---

func formatEmailSubject(l models.Listing) string {
	rooms := "Студия"
	if l.Rooms > 0 {
		rooms = fmt.Sprintf("%d-комн.", l.Rooms)
	}
	price := ""
	if l.Price > 0 {
		price = fmt.Sprintf(" %s р.", formatNumber(l.Price))
	}
	source := map[models.Source]string{
		models.SourceCian:  "Циан",
		models.SourceAvito: "Авито",
	}[l.Source]
	return fmt.Sprintf("[Аренда] %s%s — %s", rooms, price, source)
}

func buildDigestHTML(listings []models.Listing) string {
	var cards strings.Builder
	for _, l := range listings {
		cards.WriteString(buildListingCard(l))
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html><head><meta charset="utf-8"></head>
<body style="margin:0;padding:0;background:#f0f2f5;font-family:Arial,Helvetica,sans-serif;">
<table width="100%%" cellpadding="0" cellspacing="0" style="background:#f0f2f5;padding:16px 0;">
<tr><td align="center">
<table width="620" cellpadding="0" cellspacing="0">

	<!-- Header -->
	<tr><td style="padding:16px 24px;text-align:center;">
		<span style="font-size:22px;font-weight:bold;color:#333;">Новые объявления — %d шт.</span>
	</td></tr>

	<!-- Cards -->
	%s

</table>
</td></tr>
</table>
</body></html>`, len(listings), cards.String())
}

func buildListingCard(l models.Listing) string {
	source := map[models.Source]string{
		models.SourceCian:  "Циан",
		models.SourceAvito: "Авито",
	}[l.Source]
	sourceColor := map[models.Source]string{
		models.SourceCian:  "#0468ff",
		models.SourceAvito: "#00aaff",
	}[l.Source]

	rooms := "Студия"
	if l.Rooms > 0 {
		rooms = fmt.Sprintf("%d-комн.", l.Rooms)
	}

	// Фото
	imageBlock := ""
	if l.ImageURL != "" {
		imageBlock = fmt.Sprintf(`<td width="140" style="padding:0;">
			<img src="%s" alt="" style="width:140px;height:105px;object-fit:cover;border-radius:6px;display:block;" />
		</td>`, l.ImageURL)
	}

	// Детали
	var details strings.Builder
	if l.Price > 0 {
		fmt.Fprintf(&details, `<div style="font-size:16px;font-weight:bold;color:#222;">%s ₽/мес</div>`, formatNumber(l.Price))
	}
	fmt.Fprintf(&details, `<div style="font-size:14px;color:#555;margin-top:2px;">%s`, rooms)
	if l.Area > 0 {
		fmt.Fprintf(&details, ` · %.0f м²`, l.Area)
	}
	if l.Floor > 0 && l.TotalFloors > 0 {
		fmt.Fprintf(&details, ` · %d/%d эт.`, l.Floor, l.TotalFloors)
	}
	details.WriteString(`</div>`)
	if l.Address != "" {
		fmt.Fprintf(&details, `<div style="font-size:13px;color:#777;margin-top:2px;">%s</div>`, l.Address)
	}
	if l.Metro != "" {
		metroText := l.Metro
		if l.MetroDistance != "" {
			metroText += " · " + l.MetroDistance
		}
		fmt.Fprintf(&details, `<div style="font-size:13px;color:#777;">🚇 %s</div>`, metroText)
	}

	return fmt.Sprintf(`<tr><td style="padding:6px 0;">
<table width="100%%" cellpadding="0" cellspacing="0" style="background:#fff;border-radius:10px;overflow:hidden;box-shadow:0 1px 4px rgba(0,0,0,0.06);">
<tr>
	%s
	<td style="padding:12px 16px;vertical-align:top;">
		<div style="display:inline-block;background:%s;color:#fff;font-size:11px;font-weight:bold;padding:2px 8px;border-radius:3px;margin-bottom:4px;">%s</div>
		%s
		<div style="margin-top:6px;">
			<a href="%s" style="color:%s;font-size:13px;text-decoration:none;font-weight:bold;">Открыть →</a>
		</div>
	</td>
</tr>
</table>
</td></tr>`,
		imageBlock,
		sourceColor, source,
		details.String(),
		l.URL, sourceColor,
	)
}

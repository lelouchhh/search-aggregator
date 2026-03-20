package notifier

import (
	"fmt"
	"log"
	"net/http"
	"strings"

	"rent-aggregator/models"
)

// Ntfy отправляет push-уведомления через ntfy.sh.
// Бесплатно, без регистрации. Приложение: https://ntfy.sh
type Ntfy struct {
	topic string
	url   string
}

// NewNtfy создаёт ntfy-нотификатор. topic — имя канала (например "rent-spb-alerts").
func NewNtfy(topic string) *Ntfy {
	log.Printf("Ntfy нотификатор: https://ntfy.sh/%s", topic)
	return &Ntfy{
		topic: topic,
		url:   "https://ntfy.sh/" + topic,
	}
}

func (n *Ntfy) Name() string { return "ntfy" }

func (n *Ntfy) Send(l models.Listing) error {
	title := formatNtfyTitle(l)
	body := formatNtfyBody(l)

	req, err := http.NewRequest(http.MethodPost, n.url, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Title", title)
	req.Header.Set("Click", l.URL)
	req.Header.Set("Tags", "house")
	if l.ImageURL != "" {
		req.Header.Set("Attach", l.ImageURL)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ntfy: HTTP %d", resp.StatusCode)
	}
	return nil
}

func formatNtfyTitle(l models.Listing) string {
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

	return fmt.Sprintf("%s%s — %s", rooms, price, source)
}

func formatNtfyBody(l models.Listing) string {
	var parts []string

	if l.Address != "" {
		parts = append(parts, l.Address)
	}
	if l.Metro != "" {
		metro := "м. " + l.Metro
		if l.MetroDistance != "" {
			metro += " · " + l.MetroDistance
		}
		parts = append(parts, metro)
	}
	if l.Area > 0 {
		parts = append(parts, fmt.Sprintf("%.0f м²", l.Area))
	}
	if l.Floor > 0 && l.TotalFloors > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d эт.", l.Floor, l.TotalFloors))
	}

	parts = append(parts, l.URL)
	return strings.Join(parts, "\n")
}

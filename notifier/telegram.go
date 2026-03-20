package notifier

import (
	"fmt"
	"log"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"rent-aggregator/models"
)

type Telegram struct {
	bot    *tgbotapi.BotAPI
	chatID int64
}

func NewTelegram(token string, chatID int64) (*Telegram, error) {
	if token == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN не задан")
	}
	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		return nil, fmt.Errorf("tgbotapi.NewBotAPI: %w", err)
	}
	log.Printf("Telegram бот авторизован: @%s", bot.Self.UserName)
	return &Telegram{bot: bot, chatID: chatID}, nil
}

func (t *Telegram) Name() string { return "telegram" }

func (t *Telegram) Send(l models.Listing) error {
	caption := formatTgCaption(l)

	// Если есть картинка — отправляем фото с подписью.
	if l.ImageURL != "" {
		photo := tgbotapi.NewPhoto(t.chatID, tgbotapi.FileURL(l.ImageURL))
		photo.Caption = caption
		photo.ParseMode = tgbotapi.ModeHTML
		_, err := t.bot.Send(photo)
		return err
	}

	// Без картинки — обычное сообщение.
	msg := tgbotapi.NewMessage(t.chatID, caption)
	msg.ParseMode = tgbotapi.ModeHTML
	msg.DisableWebPagePreview = false
	_, err := t.bot.Send(msg)
	return err
}

func formatTgCaption(l models.Listing) string {
	source := map[models.Source]string{
		models.SourceCian:  "Циан",
		models.SourceAvito: "Авито",
	}[l.Source]

	rooms := "Студия"
	if l.Rooms > 0 {
		rooms = fmt.Sprintf("%d-комн. кв.", l.Rooms)
	}

	// Заголовок
	caption := fmt.Sprintf("🏠 <b>%s</b>", rooms)

	if l.Area > 0 {
		caption += fmt.Sprintf(" · %.0f м²", l.Area)
	}
	if l.Floor > 0 && l.TotalFloors > 0 {
		caption += fmt.Sprintf(" · %d/%d эт.", l.Floor, l.TotalFloors)
	}

	// Цена
	if l.Price > 0 {
		caption += fmt.Sprintf("\n💰 <b>%s ₽/мес</b>", formatNumber(l.Price))
	}

	// Адрес и метро
	if l.Address != "" {
		caption += fmt.Sprintf("\n📍 %s", l.Address)
	}
	if l.Metro != "" {
		metroLine := "🚇 " + l.Metro
		if l.MetroDistance != "" {
			metroLine += " · " + l.MetroDistance
		}
		caption += "\n" + metroLine
	}

	// Ссылка
	caption += fmt.Sprintf("\n\n🔗 <a href=\"%s\">Открыть на %s</a>", l.URL, source)

	return caption
}

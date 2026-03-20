package notifier

import "rent-aggregator/models"

// Notifier отправляет уведомление о новом объявлении.
type Notifier interface {
	Name() string
	Send(l models.Listing) error
}

// Flusher — нотификатор, который буферизует сообщения и отправляет
// их батчем (дайджестом). Вызывать Flush() после цикла обработки.
type Flusher interface {
	Flush() error
}

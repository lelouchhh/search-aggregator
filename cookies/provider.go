package cookies

// Provider отвечает за получение, обновление и разблокировку cookies для Avito.
type Provider interface {
	// Get возвращает текущие cookies (map[name]value). Если cookies нет — покупает новые.
	Get() (map[string]string, error)

	// HandleBlock вызывается при получении 403/429 от Avito.
	// Пытается разблокировать текущие cookies или купить новые.
	HandleBlock() error

	// RecordStatus запоминает HTTP-код ответа для принятия решений о покупке/разблокировке.
	RecordStatus(statusCode int)
}

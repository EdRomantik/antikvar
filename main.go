package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// =============================================================================
// 1. КОНФИГУРАЦИЯ ПРОЕКТА
// Секретные ключи НЕ хранятся в коде:
// - Локально на ПК они автоматически читаются из файла .env (который в .gitignore)
// - На сервере (Render / VPS) задаются в разделе Environment Variables
// =============================================================================

type Config struct {
	ServerAddr         string // Адрес HTTP-сервера (например, ":8080")
	TelegramBotToken   string // Токен бота от @BotFather (используется только для отправки заявок оценщику)
	TelegramProxyURL   string // Прокси для локального запуска из РФ (на зарубежном сервере не нужен)
	TelegramAPIBaseURL string // Адрес Telegram API (по умолчанию https://api.telegram.org)
	AdminChatID        int64  // Числовой Telegram Chat ID оценщика

	// Публичные контакты оценщика (опционально переопределяют CONFIG в index.html через /api/config)
	AppraiserPhoneDisplay string
	AppraiserPhoneRaw     string
	AppraiserTelegram     string
	AppraiserWhatsApp     string
	AppraiserVK           string
	AppraiserMax          string
}

// loadDotEnv аккуратно считывает локальный файл .env (если он существует).
// Переменные окружения хостинга всегда имеют приоритет над файлом .env.
func loadDotEnv(filename string) {
	raw, err := os.ReadFile(filename)
	if err != nil {
		log.Printf("[config] файл %s не найден (используются переменные окружения системы)", filename)
		return
	}

	// Убираем скрытый UTF-8 BOM, который часто добавляют редакторы в Windows
	content := strings.TrimPrefix(string(raw), "\ufeff")

	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		// Убираем обрамляющие кавычки, если они есть ("..." или '...')
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}

		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
	log.Printf("[config] локальный файл %s загружен", filename)
}

func loadConfig() Config {
	loadDotEnv(".env")

	adminID, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("ADMIN_CHAT_ID")), 10, 64)

	addr := strings.TrimSpace(os.Getenv("SERVER_ADDR"))
	if addr == "" {
		if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
			addr = ":" + port
		} else {
			addr = ":8080"
		}
	}

	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("TELEGRAM_API_BASE_URL")), "/")
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}

	return Config{
		ServerAddr:            addr,
		TelegramBotToken:      strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TelegramProxyURL:      strings.TrimSpace(os.Getenv("TELEGRAM_PROXY_URL")),
		TelegramAPIBaseURL:    apiBase,
		AdminChatID:           adminID,
		AppraiserPhoneDisplay: strings.TrimSpace(os.Getenv("APPRAISER_PHONE_DISPLAY")),
		AppraiserPhoneRaw:     strings.TrimSpace(os.Getenv("APPRAISER_PHONE_RAW")),
		AppraiserTelegram:     strings.TrimPrefix(strings.TrimSpace(os.Getenv("APPRAISER_TELEGRAM")), "@"),
		AppraiserWhatsApp:     strings.TrimSpace(os.Getenv("APPRAISER_WHATSAPP")),
		AppraiserVK:           strings.TrimSpace(os.Getenv("APPRAISER_VK")),
		AppraiserMax:          strings.TrimSpace(os.Getenv("APPRAISER_MAX")),
	}
}

// =============================================================================
// 2. МОДЕЛИ ЗАЯВКИ И ВАЛИДАЦИЯ ПОЛЕЙ
// =============================================================================

// UploadedPhoto представляет загруженную с сайта фотографию.
type UploadedPhoto struct {
	Filename string
	Data     []byte
}

// Lead описывает заявку на оценку антиквариата с сайта.
type Lead struct {
	ID          string
	Category    string
	Phone       string
	Comment     string
	Messenger   string
	PhotosCount int
	CreatedAt   time.Time
}

// normalizeAndValidatePhone проверяет обязательность и корректность номера телефона.
// Приводит российские номера (10–11 цифр) к единому формату +7 (XXX) XXX-XX-XX.
func normalizeAndValidatePhone(raw string) (string, error) {
	var digitsBuilder strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digitsBuilder.WriteRune(r)
		}
	}
	digits := digitsBuilder.String()

	if digits == "" {
		return "", errors.New("укажите номер телефона для связи")
	}

	// Российские номера: 8XXXXXXXXXX -> 7XXXXXXXXXX, 9XXXXXXXXX -> 79XXXXXXXXX
	if len(digits) == 11 && digits[0] == '8' {
		digits = "7" + digits[1:]
	} else if len(digits) == 10 && digits[0] == '9' {
		digits = "7" + digits
	}

	if len(digits) == 11 && digits[0] == '7' {
		return fmt.Sprintf("+7 (%s) %s-%s-%s", digits[1:4], digits[4:7], digits[7:9], digits[9:11]), nil
	}

	// Разрешаем международные номера (от 10 до 15 цифр)
	if len(digits) >= 10 && len(digits) <= 15 {
		return "+" + digits, nil
	}

	return "", errors.New("введите корректный номер телефона (например, +7 (999) 000-00-00)")
}

func normalizeMessengerCode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "telegram", "tg":
		return "telegram"
	case "whatsapp", "wa":
		return "whatsapp"
	case "vk", "vkontakte":
		return "vk"
	case "max":
		return "max"
	case "phone", "call", "site", "":
		return "phone"
	default:
		return "phone"
	}
}

func formatMessengerLabel(code string) string {
	switch code {
	case "telegram":
		return "Telegram"
	case "whatsapp":
		return "WhatsApp"
	case "vk":
		return "ВКонтакте"
	case "max":
		return "MAX"
	default:
		return "Звонок / SMS по телефону"
	}
}

// truncateRunes безопасно обрезает строку по количеству символов (лимит caption в Telegram = 1024).
func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// =============================================================================
// 3. ОТПРАВКА ЗАЯВОК ОЦЕНЩИКУ В TELEGRAM (ТОЛЬКО ИСХОДЯЩАЯ ДОСТАВКА)
// Без Long Polling и хранения чатов — можно свободно запускать локально и на
// Render одновременно без ошибки 409 Conflict.
// =============================================================================

type TelegramNotifier struct {
	token       string
	apiBaseURL  string
	adminChatID int64
	httpClient  *http.Client
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

func NewTelegramNotifier(cfg Config) *TelegramNotifier {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment

	if cfg.TelegramProxyURL != "" {
		proxyRaw := cfg.TelegramProxyURL
		if !strings.Contains(proxyRaw, "://") {
			proxyRaw = "http://" + proxyRaw
		}
		if parsed, err := url.Parse(proxyRaw); err != nil || parsed.Host == "" {
			log.Printf("[telegram] некорректный TELEGRAM_PROXY_URL: %q (%v)", cfg.TelegramProxyURL, err)
		} else {
			transport.Proxy = http.ProxyURL(parsed)
			log.Printf("[telegram] используется прокси: %s://%s", parsed.Scheme, parsed.Host)
		}
	}

	return &TelegramNotifier{
		token:       cfg.TelegramBotToken,
		apiBaseURL:  cfg.TelegramAPIBaseURL,
		adminChatID: cfg.AdminChatID,
		httpClient: &http.Client{
			Timeout:   40 * time.Second,
			Transport: transport,
		},
	}
}

func (t *TelegramNotifier) IsConfigured() bool {
	return t.token != "" && t.adminChatID != 0
}

func (t *TelegramNotifier) apiURL(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", t.apiBaseURL, t.token, method)
}

func (t *TelegramNotifier) sanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	if t.token == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), t.token, "***")
}

// SendLead отправляет заявку с сайта (текст и до 10 фото) напрямую оценщику.
func (t *TelegramNotifier) SendLead(ctx context.Context, lead *Lead, photos []UploadedPhoto) error {
	if !t.IsConfigured() {
		return errors.New("TELEGRAM_BOT_TOKEN или ADMIN_CHAT_ID не настроены")
	}

	commentText := lead.Comment
	if commentText == "" {
		commentText = "—"
	}

	caption := fmt.Sprintf(
		"🖼 Новая заявка с сайта #%s\n"+
			"Категория: %s\n"+
			"Телефон: %s\n"+
			"Удобный способ связи: %s\n"+
			"Фотографий: %d шт.\n"+
			"Комментарий: %s\n\n"+
			"📞 Свяжитесь с клиентом по указанному телефону удобным для него способом.",
		lead.ID, lead.Category, lead.Phone, formatMessengerLabel(lead.Messenger), len(photos), commentText,
	)

	// Вариант 1: заявка без фотографий
	if len(photos) == 0 {
		if err := t.sendMessage(ctx, truncateRunes(caption, 4000)); err != nil {
			return errors.New(t.sanitizeErr(err))
		}
		return nil
	}

	// Для фото и альбомов Telegram ограничивает длину подписи в 1024 символа
	safeCaption := truncateRunes(caption, 1000)

	// Вариант 2: одно фото (с резервной отправкой как файл, если формат вроде HEIC не принят sendPhoto)
	if len(photos) == 1 {
		if err := t.sendSinglePhoto(ctx, photos[0], safeCaption); err != nil {
			log.Printf("[telegram] sendPhoto не прошёл (%s), пробуем отправить как файл (sendDocument)...", t.sanitizeErr(err))
			if docErr := t.sendDocument(ctx, photos[0], safeCaption); docErr != nil {
				return errors.New(t.sanitizeErr(err))
			}
		}
		return nil
	}

	// Вариант 3: альбом из нескольких фото (sendMediaGroup, макс. 10) с резервом через sendDocument
	if err := t.sendMediaGroup(ctx, photos, safeCaption); err != nil {
		log.Printf("[telegram] sendMediaGroup не прошёл (%s), отправляем фото по одному как файлы...", t.sanitizeErr(err))
		for i, p := range photos {
			docCaption := ""
			if i == 0 {
				docCaption = safeCaption
			}
			if docErr := t.sendDocument(ctx, p, docCaption); docErr != nil {
				return errors.New(t.sanitizeErr(err))
			}
		}
	}
	return nil
}

func (t *TelegramNotifier) sendMessage(ctx context.Context, text string) error {
	body, err := json.Marshal(map[string]any{
		"chat_id": t.adminChatID,
		"text":    text,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL("sendMessage"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	return t.doTelegramRequest(req, "sendMessage")
}

func (t *TelegramNotifier) sendSinglePhoto(ctx context.Context, photo UploadedPhoto, caption string) error {
	return t.sendFile(ctx, "sendPhoto", "photo", photo, caption)
}

func (t *TelegramNotifier) sendDocument(ctx context.Context, photo UploadedPhoto, caption string) error {
	return t.sendFile(ctx, "sendDocument", "document", photo, caption)
}

func (t *TelegramNotifier) sendFile(ctx context.Context, method, fieldName string, photo UploadedPhoto, caption string) error {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	_ = writer.WriteField("chat_id", strconv.FormatInt(t.adminChatID, 10))
	if caption != "" {
		_ = writer.WriteField("caption", caption)
	}

	part, err := writer.CreateFormFile(fieldName, photo.Filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(photo.Data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL(method), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	return t.doTelegramRequest(req, method)
}

func (t *TelegramNotifier) sendMediaGroup(ctx context.Context, photos []UploadedPhoto, caption string) error {
	if len(photos) > 10 {
		photos = photos[:10]
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	_ = writer.WriteField("chat_id", strconv.FormatInt(t.adminChatID, 10))

	type mediaItem struct {
		Type    string `json:"type"`
		Media   string `json:"media"`
		Caption string `json:"caption,omitempty"`
	}

	items := make([]mediaItem, 0, len(photos))
	for i, p := range photos {
		fieldName := fmt.Sprintf("photo%d", i)
		part, err := writer.CreateFormFile(fieldName, p.Filename)
		if err != nil {
			return err
		}
		if _, err := part.Write(p.Data); err != nil {
			return err
		}
		item := mediaItem{
			Type:  "photo",
			Media: "attach://" + fieldName,
		}
		if i == 0 {
			item.Caption = caption
		}
		items = append(items, item)
	}

	mediaJSON, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_ = writer.WriteField("media", string(mediaJSON))
	if err := writer.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL("sendMediaGroup"), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	return t.doTelegramRequest(req, "sendMediaGroup")
}

func (t *TelegramNotifier) doTelegramRequest(req *http.Request, method string) error {
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var tgResp tgResponse
	if err := json.NewDecoder(resp.Body).Decode(&tgResp); err != nil {
		return err
	}
	if !tgResp.OK {
		return fmt.Errorf("telegram %s: %s", method, tgResp.Description)
	}
	return nil
}

// =============================================================================
// 4. HTTP-СЕРВЕР (РАЗДАЧА САЙТА index.html И ПРИЁМ ЗАЯВОК POST /api/lead)
// =============================================================================

func generateLeadID() string {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().Unix()%1000000, 10)
	}
	return strings.ToUpper(hex.EncodeToString(b))
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// saveUploadedPhotosBackup сохраняет копии загруженных фото в uploads/<leadID>/,
// чтобы снимки не потерялись при временном сетевом сбое.
func saveUploadedPhotosBackup(leadID string, photos []UploadedPhoto) {
	if len(photos) == 0 {
		return
	}
	dir := filepath.Join("uploads", leadID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		log.Printf("[uploads] не удалось создать папку %s: %v", dir, err)
		return
	}
	for i, p := range photos {
		ext := strings.ToLower(filepath.Ext(p.Filename))
		if ext == "" || len(ext) > 8 {
			ext = ".jpg"
		}
		outPath := filepath.Join(dir, fmt.Sprintf("photo_%02d%s", i+1, ext))
		if err := os.WriteFile(outPath, p.Data, 0600); err != nil {
			log.Printf("[uploads] ошибка сохранения %s: %v", outPath, err)
		}
	}
}

func handleLeadEndpoint(notifier *TelegramNotifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "метод не поддерживается"})
			return
		}

		// Ограничиваем размер запроса до 35 МБ для защиты сервера
		r.Body = http.MaxBytesReader(w, r.Body, 35<<20)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "некорректные данные формы или слишком большие файлы (лимит 30 МБ)",
			})
			return
		}

		// Обязательная серверная валидация номера телефона
		phone, err := normalizeAndValidatePhone(r.FormValue("phone"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}

		category := strings.TrimSpace(r.FormValue("category"))
		if category == "" {
			category = "Антиквариат"
		}
		comment := strings.TrimSpace(r.FormValue("comment"))
		messenger := normalizeMessengerCode(r.FormValue("messenger"))

		// Считываем до 10 прикреплённых фотографий (до 10 МБ каждая)
		var photos []UploadedPhoto
		if r.MultipartForm != nil && r.MultipartForm.File != nil {
			for _, fh := range r.MultipartForm.File["photos"] {
				if len(photos) >= 10 {
					break
				}
				file, err := fh.Open()
				if err != nil {
					continue
				}
				data, err := io.ReadAll(io.LimitReader(file, 10<<20))
				_ = file.Close()
				if err != nil || len(data) == 0 {
					continue
				}
				safeName := filepath.Base(strings.TrimSpace(fh.Filename))
				if safeName == "" || safeName == "." || safeName == string(filepath.Separator) {
					safeName = fmt.Sprintf("photo_%d.jpg", len(photos)+1)
				}
				photos = append(photos, UploadedPhoto{
					Filename: safeName,
					Data:     data,
				})
			}
		}

		lead := &Lead{
			ID:          generateLeadID(),
			Category:    category,
			Phone:       phone,
			Comment:     comment,
			Messenger:   messenger,
			PhotosCount: len(photos),
			CreatedAt:   time.Now(),
		}

		// Локальный бэкап присланных фото
		saveUploadedPhotosBackup(lead.ID, photos)

		if !notifier.IsConfigured() {
			log.Printf("[api] заявка #%s не отправлена: TELEGRAM_BOT_TOKEN или ADMIN_CHAT_ID не настроены", lead.ID)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":    false,
				"error": "доставка заявок временно не настроена на сервере",
			})
			return
		}

		if err := notifier.SendLead(r.Context(), lead, photos); err != nil {
			log.Printf("[api] ошибка отправки заявки #%s (%s) оценщику: %v", lead.ID, lead.Phone, err)
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok":    false,
				"error": "не удалось доставить заявку оценщику, попробуйте ещё раз или позвоните по телефону",
			})
			return
		}

		log.Printf("[api] заявка #%s доставлена оценщику (тел=%s, категория=%s, фото=%d, связь=%s)",
			lead.ID, lead.Phone, lead.Category, lead.PhotosCount, lead.Messenger)

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"lead_id": lead.ID,
		})
	}
}

// handleConfigEndpoint отдаёт фронтенду только публичные контакты (без секретных токенов)
// и подходит для пинга cron-job.org / UptimeRobot.
func handleConfigEndpoint(cfg Config, notifier *TelegramNotifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"bot_enabled":   notifier.IsConfigured(),
			"phone_display": cfg.AppraiserPhoneDisplay,
			"phone_raw":     cfg.AppraiserPhoneRaw,
			"telegram":      cfg.AppraiserTelegram,
			"whatsapp":      cfg.AppraiserWhatsApp,
			"vk":            cfg.AppraiserVK,
			"max":           cfg.AppraiserMax,
		})
	}
}

// handleHealthEndpoint — лёгкий эндпоинт для внешнего пинга.
func handleHealthEndpoint() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// =============================================================================
// 5. БЕЗОПАСНАЯ РАЗДАЧА СТАТИКИ (index.html, favicon И КАРТИНКИ)
// =============================================================================

func isAllowedImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".svg", ".avif", ".ico":
		return true
	default:
		return false
	}
}

func serveFirstExistingFile(w http.ResponseWriter, r *http.Request, candidates ...string) bool {
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			http.ServeFile(w, r, p)
			return true
		}
	}
	return false
}

// safeStaticHandler раздаёт index.html, favicon и изображения из папок images/ и image/,
// строго блокируя доступ к .env, main.go и uploads/.
func safeStaticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if strings.Contains(cleanPath, "..") {
			http.NotFound(w, r)
			return
		}

		// Главная страница без агрессивного кэширования, чтобы правки сразу отображались
		if cleanPath == "" || cleanPath == "." || cleanPath == "index.html" {
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			http.ServeFile(w, r, "index.html")
			return
		}

		// Автоматическая отдача логотипа при запросе /favicon.ico
		if cleanPath == "favicon.ico" {
			if serveFirstExistingFile(w, r,
				filepath.Join("images", "logo1.png"),
				filepath.Join("image", "logo1.png"),
				"logo1.png",
				filepath.Join("images", "logo.png"),
			) {
				return
			}
			http.NotFound(w, r)
			return
		}

		// Картинки из папок /images/... и /image/...
		if strings.HasPrefix(cleanPath, "images/") || strings.HasPrefix(cleanPath, "image/") {
			base := path.Base(cleanPath)
			if isAllowedImageExt(base) {
				if serveFirstExistingFile(w, r,
					filepath.Join("images", base),
					filepath.Join("image", base),
					base,
				) {
					return
				}
			}
			http.NotFound(w, r)
			return
		}

		// Картинки напрямую из корня (без доступа к служебным файлам)
		if !strings.Contains(cleanPath, "/") && isAllowedImageExt(cleanPath) {
			if serveFirstExistingFile(w, r,
				cleanPath,
				filepath.Join("images", cleanPath),
				filepath.Join("image", cleanPath),
			) {
				return
			}
		}

		http.NotFound(w, r)
	})
}

// =============================================================================
// 6. ТОЧКА ВХОДА
// =============================================================================

func main() {
	cfg := loadConfig()
	if cfg.TelegramBotToken == "" {
		log.Println("[ВНИМАНИЕ] TELEGRAM_BOT_TOKEN пустой! Задайте его в .env или Environment Variables.")
	}
	if cfg.AdminChatID == 0 {
		log.Println("[ВНИМАНИЕ] ADMIN_CHAT_ID не задан! Укажите числовой ID оценщика.")
	}

	notifier := NewTelegramNotifier(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/lead", handleLeadEndpoint(notifier))
	mux.HandleFunc("/api/config", handleConfigEndpoint(cfg, notifier))
	mux.HandleFunc("/healthz", handleHealthEndpoint())
	mux.Handle("/", safeStaticHandler())

	srv := &http.Server{
		Addr:              cfg.ServerAddr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[http] сервер запущен — http://localhost%s (доставка в Telegram: %v)", cfg.ServerAddr, notifier.IsConfigured())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[http] критическая ошибка: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Завершение работы сервера...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
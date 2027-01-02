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
	"sync"
	"syscall"
	"time"
)

// =============================================================================
// 1. КОНФИГУРАЦИЯ ПРОЕКТА
// Секретные ключи НЕ хранятся в коде:
// - Локально на ПК они автоматически читаются из файла .env (который в .gitignore)
// - На сервере (хостинге) задаются в разделе Environment Variables
// =============================================================================

type Config struct {
	ServerAddr          string // Адрес HTTP-сервера (например, ":8080")
	TelegramBotToken    string // Токен бота от @BotFather
	TelegramBotUsername string // Резервный @username бота (без @), если getMe временно недоступен
	TelegramProxyURL    string // Прокси для доступа к Telegram API (http://... или socks5://...)
	TelegramAPIBaseURL  string // Кастомный адрес API (по умолчанию https://api.telegram.org)
	AdminChatID         int64  // Telegram Chat ID оценщика (узнаётся командой /id у бота)
	StateFile           string // Файл для сохранения заявок и связок чатов между перезапусками

	// Публичные контакты оценщика (опционально задаются в .env, чтобы не править HTML)
	AppraiserPhoneDisplay string
	AppraiserPhoneRaw     string
	AppraiserTelegram     string
	AppraiserWhatsApp     string
	AppraiserVK           string
	AppraiserMax          string

	// Задел на будущее для единой архитектуры мессенджеров (доставка заявок эксперту в VK / MAX)
	VKToken  string
	MaxToken string
}

// loadDotEnv аккуратно считывает локальный файл .env (если он существует).
// Реальные переменные окружения сервера всегда имеют приоритет над файлом .env.
func loadDotEnv(filename string) {
	raw, err := os.ReadFile(filename)
	if err != nil {
		log.Printf("[config] файл %s не найден (используются переменные окружения системы)", filename)
		return
	}

	// Убираем скрытый UTF-8 BOM, который часто добавляют Блокнот и PowerShell в Windows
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

		// Убираем кавычки вокруг значения, если они есть ("..." или '...')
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

	stateFile := strings.TrimSpace(os.Getenv("STATE_FILE"))
	if stateFile == "" {
		stateFile = "bot_state.json"
	}

	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("TELEGRAM_API_BASE_URL")), "/")
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}

	return Config{
		ServerAddr:            addr,
		TelegramBotToken:      strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TelegramBotUsername:   strings.TrimPrefix(strings.TrimSpace(os.Getenv("TELEGRAM_BOT_USERNAME")), "@"),
		TelegramProxyURL:      strings.TrimSpace(os.Getenv("TELEGRAM_PROXY_URL")),
		TelegramAPIBaseURL:    apiBase,
		AdminChatID:           adminID,
		StateFile:             stateFile,
		AppraiserPhoneDisplay: strings.TrimSpace(os.Getenv("APPRAISER_PHONE_DISPLAY")),
		AppraiserPhoneRaw:     strings.TrimSpace(os.Getenv("APPRAISER_PHONE_RAW")),
		AppraiserTelegram:     strings.TrimPrefix(strings.TrimSpace(os.Getenv("APPRAISER_TELEGRAM")), "@"),
		AppraiserWhatsApp:     strings.TrimSpace(os.Getenv("APPRAISER_WHATSAPP")),
		AppraiserVK:           strings.TrimSpace(os.Getenv("APPRAISER_VK")),
		AppraiserMax:          strings.TrimSpace(os.Getenv("APPRAISER_MAX")),
		VKToken:               strings.TrimSpace(os.Getenv("VK_TOKEN")),
		MaxToken:              strings.TrimSpace(os.Getenv("MAX_TOKEN")),
	}
}

// =============================================================================
// 2. ОБЩИЕ МОДЕЛИ И ЕДИНЫЙ ИНТЕРФЕЙС МЕССЕНДЖЕРОВ (ЗАДЕЛ ПОД VK И MAX)
// =============================================================================

// UploadedPhoto представляет загруженную с сайта фотографию.
type UploadedPhoto struct {
	Filename string
	Data     []byte
}

// Lead описывает заявку на оценку антиквариата с сайта.
type Lead struct {
	ID              string    `json:"id"`
	Category        string    `json:"category"`
	Phone           string    `json:"phone"`
	Comment         string    `json:"comment"`
	Messenger       string    `json:"messenger"`
	PhotosCount     int       `json:"photos_count"`
	Delivered       bool      `json:"delivered"`
	ClientChatID    int64     `json:"client_chat_id,omitempty"`
	AdminMessageIDs []int64   `json:"admin_message_ids,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// MessengerProvider — общий интерфейс для всех ботов (Telegram, VK, MAX).
// Позволяет добавлять новые мессенджеры доставки без переписывания HTTP-сервера.
type MessengerProvider interface {
	Name() string
	IsEnabled() bool
	BotStartURL(leadID string) string
	SendLeadToAdmin(ctx context.Context, lead *Lead, photos []UploadedPhoto) ([]int64, error)
	Start(ctx context.Context) error
}

// MessengerHub объединяет все подключённые провайдеры мессенджеров.
type MessengerHub struct {
	providers map[string]MessengerProvider
}

func NewMessengerHub(providers ...MessengerProvider) *MessengerHub {
	m := make(map[string]MessengerProvider, len(providers))
	for _, p := range providers {
		m[p.Name()] = p
	}
	return &MessengerHub{providers: m}
}

func (h *MessengerHub) Get(name string) (MessengerProvider, bool) {
	p, ok := h.providers[name]
	return p, ok
}

func (h *MessengerHub) StartAll(ctx context.Context) {
	for _, p := range h.providers {
		if !p.IsEnabled() {
			log.Printf("[%s] провайдер пока не настроен (пропуск запуска)", p.Name())
			continue
		}
		provider := p
		go func() {
			if err := provider.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("[%s] ошибка работы провайдера: %v", provider.Name(), err)
			}
		}()
	}
}

// =============================================================================
// 3. ПОТОКОБЕЗОПАСНОЕ ХРАНИЛИЩЕ ЗАЯВОК И СВЯЗОК (КЛИЕНТ <-> СООБЩЕНИЯ ЭКСПЕРТА)
// =============================================================================

type StoreData struct {
	Leads            map[string]*Lead `json:"leads"`
	AdminMsgToClient map[int64]int64  `json:"admin_msg_to_client"`
	AdminMsgToLead   map[int64]string `json:"admin_msg_to_lead"`
	ClientLastLead   map[int64]string `json:"client_last_lead"`
}

type Store struct {
	mu       sync.RWMutex
	filePath string
	data     StoreData
}

func NewStore(filePath string) *Store {
	s := &Store{
		filePath: filePath,
		data: StoreData{
			Leads:            make(map[string]*Lead),
			AdminMsgToClient: make(map[int64]int64),
			AdminMsgToLead:   make(map[int64]string),
			ClientLastLead:   make(map[int64]string),
		},
	}
	s.loadFromDisk()
	return s
}

func (s *Store) loadFromDisk() {
	raw, err := os.ReadFile(s.filePath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var loaded StoreData
	if err := json.Unmarshal(raw, &loaded); err != nil {
		log.Printf("[store] не удалось прочитать %s: %v", s.filePath, err)
		return
	}
	if loaded.Leads != nil {
		s.data.Leads = loaded.Leads
	}
	if loaded.AdminMsgToClient != nil {
		s.data.AdminMsgToClient = loaded.AdminMsgToClient
	}
	if loaded.AdminMsgToLead != nil {
		s.data.AdminMsgToLead = loaded.AdminMsgToLead
	}
	if loaded.ClientLastLead != nil {
		s.data.ClientLastLead = loaded.ClientLastLead
	}
}

func (s *Store) saveLocked() {
	if s.filePath == "" {
		return
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		log.Printf("[store] ошибка сериализации: %v", err)
		return
	}
	if err := os.WriteFile(s.filePath, raw, 0600); err != nil {
		log.Printf("[store] ошибка записи на диск: %v", err)
	}
}

func (s *Store) SaveLead(lead *Lead) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Leads[lead.ID] = lead
	for _, msgID := range lead.AdminMessageIDs {
		s.data.AdminMsgToLead[msgID] = lead.ID
	}
	s.saveLocked()
}

func (s *Store) BindLeadToClient(leadID string, clientChatID int64) (*Lead, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lead, ok := s.data.Leads[leadID]
	if !ok {
		return nil, false
	}
	lead.ClientChatID = clientChatID
	s.data.ClientLastLead[clientChatID] = leadID

	for _, msgID := range lead.AdminMessageIDs {
		s.data.AdminMsgToClient[msgID] = clientChatID
	}
	s.saveLocked()
	return lead, true
}

func (s *Store) MapAdminMsgToClient(adminMsgID, clientChatID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.AdminMsgToClient[adminMsgID] = clientChatID
	s.saveLocked()
}

func (s *Store) ResolveClientByAdminMsg(adminMsgID int64) (clientChatID int64, leadID string, found bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cid, ok := s.data.AdminMsgToClient[adminMsgID]; ok && cid != 0 {
		return cid, s.data.AdminMsgToLead[adminMsgID], true
	}
	if lid, ok := s.data.AdminMsgToLead[adminMsgID]; ok {
		if lead, exists := s.data.Leads[lid]; exists && lead.ClientChatID != 0 {
			return lead.ClientChatID, lid, true
		}
		return 0, lid, false
	}
	return 0, "", false
}

func (s *Store) GetClientLastLead(clientChatID int64) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.ClientLastLead[clientChatID]
}

// =============================================================================
// 4. ВАЛИДАЦИЯ ТЕЛЕФОНА И ФОРМАТИРОВАНИЕ ПОЛЕЙ ЗАЯВКИ
// =============================================================================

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

	// Разрешаем международные номера (от 10 до 15 цифр), если клиент пишет не с РФ-симки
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
		return "Звонок / SMS (заявка с сайта)"
	}
}

// truncateRunes безопасно обрезает текст по количеству символов (лимит caption в Telegram = 1024).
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
// 5. РЕАЛИЗАЦИЯ TELEGRAM-БОТА (ДОСТАВКА ЗАЯВОК ЭКСПЕРТУ И ОТВЕТЫ ОТ ЛИЦА БОТА)
// =============================================================================

type TelegramProvider struct {
	token       string
	apiBaseURL  string
	adminChatID int64
	mu          sync.RWMutex
	botUsername string
	store       *Store
	httpClient  *http.Client
}

func NewTelegramProvider(cfg Config, store *Store) *TelegramProvider {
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

	return &TelegramProvider{
		token:       cfg.TelegramBotToken,
		apiBaseURL:  cfg.TelegramAPIBaseURL,
		adminChatID: cfg.AdminChatID,
		botUsername: cfg.TelegramBotUsername,
		store:       store,
		httpClient: &http.Client{
			Timeout:   40 * time.Second,
			Transport: transport,
		},
	}
}

func (t *TelegramProvider) Name() string    { return "telegram" }
func (t *TelegramProvider) IsEnabled() bool { return t.token != "" }

func (t *TelegramProvider) BotUsername() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.botUsername
}

func (t *TelegramProvider) BotStartURL(leadID string) string {
	username := t.BotUsername()
	if username == "" {
		return ""
	}
	if leadID != "" {
		return fmt.Sprintf("https://t.me/%s?start=lead_%s", username, leadID)
	}
	return fmt.Sprintf("https://t.me/%s?start=site", username)
}

func (t *TelegramProvider) apiURL(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", t.apiBaseURL, t.token, method)
}

func (t *TelegramProvider) sanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	if t.token == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), t.token, "***")
}

// Структуры Telegram Bot API
type tgResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

type tgUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgMessage struct {
	MessageID      int64      `json:"message_id"`
	From           *tgUser    `json:"from"`
	Chat           tgChat     `json:"chat"`
	Text           string     `json:"text"`
	Caption        string     `json:"caption"`
	ReplyToMessage *tgMessage `json:"reply_to_message"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

func (t *TelegramProvider) InitMe(ctx context.Context) error {
	if !t.IsEnabled() {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.apiURL("getMe"), nil)
	if err != nil {
		return err
	}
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
		return fmt.Errorf("telegram getMe: %s", tgResp.Description)
	}

	var me tgUser
	if err := json.Unmarshal(tgResp.Result, &me); err != nil {
		return err
	}
	t.mu.Lock()
	t.botUsername = me.Username
	t.mu.Unlock()
	log.Printf("[telegram] бот авторизован: @%s", me.Username)
	return nil
}

func (t *TelegramProvider) callJSON(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL(method), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var tgResp tgResponse
	if err := json.NewDecoder(resp.Body).Decode(&tgResp); err != nil {
		return nil, err
	}
	if !tgResp.OK {
		return nil, fmt.Errorf("telegram %s: %s", method, tgResp.Description)
	}
	return tgResp.Result, nil
}

func (t *TelegramProvider) sendMessage(ctx context.Context, chatID int64, text string) (int64, error) {
	res, err := t.callJSON(ctx, "sendMessage", map[string]any{
		"chat_id": chatID,
		"text":    text,
	})
	if err != nil {
		return 0, err
	}
	var msg tgMessage
	if err := json.Unmarshal(res, &msg); err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (t *TelegramProvider) copyMessage(ctx context.Context, toChatID, fromChatID, messageID int64) (int64, error) {
	res, err := t.callJSON(ctx, "copyMessage", map[string]any{
		"chat_id":      toChatID,
		"from_chat_id": fromChatID,
		"message_id":   messageID,
	})
	if err != nil {
		return 0, err
	}
	var out struct {
		MessageID int64 `json:"message_id"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return 0, err
	}
	return out.MessageID, nil
}

// SendLeadToAdmin отправляет новую заявку и фото с сайта напрямую эксперту в Telegram.
func (t *TelegramProvider) SendLeadToAdmin(ctx context.Context, lead *Lead, photos []UploadedPhoto) ([]int64, error) {
	if !t.IsEnabled() || t.adminChatID == 0 {
		return nil, errors.New("TELEGRAM_BOT_TOKEN или ADMIN_CHAT_ID не настроены")
	}

	commentText := lead.Comment
	if commentText == "" {
		commentText = "—"
	}

	messengerLabel := formatMessengerLabel(lead.Messenger)

	footerHint := "📞 Свяжитесь с клиентом по указанному телефону удобным для него способом."
	if lead.Messenger == "telegram" {
		footerHint = "ℹ️ Свяжитесь с клиентом по номеру выше, либо ответьте через Reply на это сообщение, если клиент откроет чат в боте."
	}

	caption := fmt.Sprintf(
		"🖼 Новая заявка с сайта #%s\n"+
			"Категория: %s\n"+
			"Телефон: %s\n"+
			"Удобный способ связи: %s\n"+
			"Фотографий: %d шт.\n"+
			"Комментарий: %s\n\n%s",
		lead.ID, lead.Category, lead.Phone, messengerLabel, len(photos), commentText, footerHint,
	)

	// Вариант 1: без фотографий
	if len(photos) == 0 {
		msgID, err := t.sendMessage(ctx, t.adminChatID, truncateRunes(caption, 4000))
		if err != nil {
			return nil, errors.New(t.sanitizeErr(err))
		}
		return []int64{msgID}, nil
	}

	// Для фото/альбомов Telegram строго ограничивает caption в 1024 символа
	safeCaption := truncateRunes(caption, 1000)

	// Вариант 2: одно фото (с резервной отправкой как документ, если формат вроде HEIC не принят sendPhoto)
	if len(photos) == 1 {
		msgID, err := t.sendSinglePhoto(ctx, t.adminChatID, photos[0], safeCaption)
		if err != nil {
			log.Printf("[telegram] sendPhoto не прошёл (%s), пробуем отправить как файл (sendDocument)...", t.sanitizeErr(err))
			docID, docErr := t.sendDocument(ctx, t.adminChatID, photos[0], safeCaption)
			if docErr != nil {
				return nil, errors.New(t.sanitizeErr(err))
			}
			return []int64{docID}, nil
		}
		return []int64{msgID}, nil
	}

	// Вариант 3: альбом из нескольких фото (sendMediaGroup, макс. 10) с резервом через sendDocument
	ids, err := t.sendMediaGroup(ctx, t.adminChatID, photos, safeCaption)
	if err != nil {
		log.Printf("[telegram] sendMediaGroup не прошёл (%s), отправляем фото оценщику по одному как файлы...", t.sanitizeErr(err))
		fallbackIDs := make([]int64, 0, len(photos))
		for i, p := range photos {
			docCaption := ""
			if i == 0 {
				docCaption = safeCaption
			}
			docID, docErr := t.sendDocument(ctx, t.adminChatID, p, docCaption)
			if docErr != nil {
				return nil, errors.New(t.sanitizeErr(err))
			}
			fallbackIDs = append(fallbackIDs, docID)
		}
		return fallbackIDs, nil
	}
	return ids, nil
}

func (t *TelegramProvider) sendDocument(ctx context.Context, chatID int64, photo UploadedPhoto, caption string) (int64, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if caption != "" {
		_ = writer.WriteField("caption", caption)
	}

	part, err := writer.CreateFormFile("document", photo.Filename)
	if err != nil {
		return 0, err
	}
	if _, err := part.Write(photo.Data); err != nil {
		return 0, err
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL("sendDocument"), &buf)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var tgResp tgResponse
	if err := json.NewDecoder(resp.Body).Decode(&tgResp); err != nil {
		return 0, err
	}
	if !tgResp.OK {
		return 0, fmt.Errorf("telegram sendDocument: %s", tgResp.Description)
	}
	var msg tgMessage
	if err := json.Unmarshal(tgResp.Result, &msg); err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (t *TelegramProvider) sendSinglePhoto(ctx context.Context, chatID int64, photo UploadedPhoto, caption string) (int64, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	_ = writer.WriteField("caption", caption)

	part, err := writer.CreateFormFile("photo", photo.Filename)
	if err != nil {
		return 0, err
	}
	if _, err := part.Write(photo.Data); err != nil {
		return 0, err
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL("sendPhoto"), &buf)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var tgResp tgResponse
	if err := json.NewDecoder(resp.Body).Decode(&tgResp); err != nil {
		return 0, err
	}
	if !tgResp.OK {
		return 0, fmt.Errorf("telegram sendPhoto: %s", tgResp.Description)
	}
	var msg tgMessage
	if err := json.Unmarshal(tgResp.Result, &msg); err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (t *TelegramProvider) sendMediaGroup(ctx context.Context, chatID int64, photos []UploadedPhoto, caption string) ([]int64, error) {
	if len(photos) > 10 {
		photos = photos[:10]
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))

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
			return nil, err
		}
		if _, err := part.Write(p.Data); err != nil {
			return nil, err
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
		return nil, err
	}
	_ = writer.WriteField("media", string(mediaJSON))
	if err := writer.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL("sendMediaGroup"), &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var tgResp tgResponse
	if err := json.NewDecoder(resp.Body).Decode(&tgResp); err != nil {
		return nil, err
	}
	if !tgResp.OK {
		return nil, fmt.Errorf("telegram sendMediaGroup: %s", tgResp.Description)
	}

	var msgs []tgMessage
	if err := json.Unmarshal(tgResp.Result, &msgs); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.MessageID)
	}
	return ids, nil
}

// Start запускает Long Polling для приёма сообщений от клиентов и ответов эксперта.
func (t *TelegramProvider) Start(ctx context.Context) error {
	for t.BotUsername() == "" {
		if err := t.InitMe(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return ctx.Err()
			}
			log.Printf("[telegram] нет связи с Telegram API (%s), повтор через 5 сек...", t.sanitizeErr(err))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
			continue
		}
		break
	}
	log.Printf("[telegram] Long Polling запущен (ADMIN_CHAT_ID=%d)", t.adminChatID)

	var offset int64 = 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		updates, err := t.getUpdates(ctx, offset)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return ctx.Err()
			}
			log.Printf("[telegram] ошибка getUpdates: %s (повтор через 3 сек)", t.sanitizeErr(err))
			time.Sleep(3 * time.Second)
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message != nil {
				t.handleMessage(ctx, u.Message)
			}
		}
	}
}

func (t *TelegramProvider) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	res, err := t.callJSON(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         25,
		"allowed_updates": []string{"message"},
	})
	if err != nil {
		return nil, err
	}
	var updates []tgUpdate
	if err := json.Unmarshal(res, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

func formatUserLabel(u *tgUser) string {
	if u == nil {
		return "Клиент"
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = "Клиент"
	}
	if u.Username != "" {
		return fmt.Sprintf("%s (@%s)", name, u.Username)
	}
	return fmt.Sprintf("%s (ID: %d)", name, u.ID)
}

func (t *TelegramProvider) handleMessage(ctx context.Context, msg *tgMessage) {
	if strings.TrimSpace(msg.Text) == "/id" {
		_, _ = t.sendMessage(ctx, msg.Chat.ID, fmt.Sprintf("Ваш Chat ID: %d", msg.Chat.ID))
		return
	}

	if t.adminChatID != 0 && msg.Chat.ID == t.adminChatID {
		t.handleAdminMessage(ctx, msg)
		return
	}

	t.handleClientMessage(ctx, msg)
}

func (t *TelegramProvider) handleAdminMessage(ctx context.Context, msg *tgMessage) {
	if strings.HasPrefix(strings.TrimSpace(msg.Text), "/start") {
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"Вы авторизованы как эксперт (администратор).\n\n"+
				"Сюда будут приходить все заявки с сайта с обязательным номером телефона и фотографиями.\n"+
				"Если клиент дополнительно открыл чат в боте — просто нажмите «Ответить» (Reply) на его сообщение или заявку.")
		return
	}

	if msg.ReplyToMessage == nil {
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"ℹ️ Чтобы отправить ответ клиенту от лица бота, нажмите «Ответить» (Reply) на конкретное сообщение или заявку клиента.")
		return
	}

	clientChatID, leadID, found := t.store.ResolveClientByAdminMsg(msg.ReplyToMessage.MessageID)
	if !found {
		if leadID != "" {
			_, _ = t.sendMessage(ctx, t.adminChatID,
				fmt.Sprintf("⚠️ Клиент по заявке #%s не открывал чат в боте — свяжитесь с ним напрямую по номеру телефона из заявки.", leadID))
			return
		}
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"⚠️ Не удалось определить клиента для этого сообщения. Нажмите «Ответить» (Reply) на сообщение клиента или привязанную заявку.")
		return
	}

	if _, err := t.copyMessage(ctx, clientChatID, t.adminChatID, msg.MessageID); err != nil {
		log.Printf("[telegram] ошибка отправки ответа клиенту %d: %v", clientChatID, err)
		_, _ = t.sendMessage(ctx, t.adminChatID, "❌ Не удалось доставить ответ клиенту (возможно, он заблокировал бота).")
		return
	}

	_, _ = t.sendMessage(ctx, t.adminChatID, "✅ Ответ отправлен клиенту от лица бота.")
}

func (t *TelegramProvider) handleClientMessage(ctx context.Context, msg *tgMessage) {
	clientChatID := msg.Chat.ID
	userLabel := formatUserLabel(msg.From)

	if strings.HasPrefix(msg.Text, "/start") {
		fields := strings.Fields(msg.Text)
		if len(fields) > 1 && strings.HasPrefix(fields[1], "lead_") {
			leadID := strings.TrimPrefix(fields[1], "lead_")
			if lead, ok := t.store.BindLeadToClient(leadID, clientChatID); ok {
				_, _ = t.sendMessage(ctx, clientChatID,
					fmt.Sprintf("Здравствуйте! Ваша заявка #%s (%s) получена.\n\n"+
						"Эксперт уже изучает её и ответит прямо здесь в течение 5–10 минут. "+
						"Вы можете дослать дополнительные фотографии или уточнить детали.", lead.ID, lead.Category))

				if t.adminChatID != 0 {
					adminNotice := fmt.Sprintf(
						"🔗 Клиент %s подключился к боту по заявке #%s (тел.: %s).\n"+
							"Нажмите «Ответить» (Reply) на это сообщение или на фото заявки, чтобы написать ему от лица бота.",
						userLabel, lead.ID, lead.Phone,
					)
					if noticeID, err := t.sendMessage(ctx, t.adminChatID, adminNotice); err == nil {
						t.store.MapAdminMsgToClient(noticeID, clientChatID)
					}
				}
				return
			}
		}

		_, _ = t.sendMessage(ctx, clientChatID,
			"Здравствуйте! Это официальный бот частного эксперта по оценке и скупке антиквариата.\n\n"+
				"Отправьте сюда 2–3 фотографии предмета (общий вид, оборот, клейма) и ваш телефон — эксперт назовёт честную цену выкупа за 5–10 минут.")

		if t.adminChatID != 0 {
			if noticeID, err := t.sendMessage(ctx, t.adminChatID,
				fmt.Sprintf("👤 Новый клиент зашёл в бота: %s\nОтветьте (Reply) на это сообщение, чтобы начать диалог от лица бота.", userLabel)); err == nil {
				t.store.MapAdminMsgToClient(noticeID, clientChatID)
			}
		}
		return
	}

	if t.adminChatID == 0 {
		_, _ = t.sendMessage(ctx, clientChatID, "Спасибо! Ваше сообщение принято, эксперт скоро свяжется с вами.")
		return
	}

	leadTag := ""
	if lid := t.store.GetClientLastLead(clientChatID); lid != "" {
		leadTag = fmt.Sprintf(" | Заявка #%s", lid)
	}

	if msg.Text != "" {
		forwardedText := fmt.Sprintf("📩 Сообщение от клиента %s%s:\n\n%s", userLabel, leadTag, msg.Text)
		if adminMsgID, err := t.sendMessage(ctx, t.adminChatID, forwardedText); err == nil {
			t.store.MapAdminMsgToClient(adminMsgID, clientChatID)
		}
		return
	}

	headerText := fmt.Sprintf("📎 Вложение от клиента %s%s (нажмите Reply на это или следующее сообщение):", userLabel, leadTag)
	if headerID, err := t.sendMessage(ctx, t.adminChatID, headerText); err == nil {
		t.store.MapAdminMsgToClient(headerID, clientChatID)
	}
	if copiedID, err := t.copyMessage(ctx, t.adminChatID, clientChatID, msg.MessageID); err == nil {
		t.store.MapAdminMsgToClient(copiedID, clientChatID)
	}
}

// =============================================================================
// 6. ЗАГОТОВКИ ПОД ВКОНТАКТЕ И MAX (ЕДИНЫЙ ИНТЕРФЕЙС MessengerProvider)
// =============================================================================

type VKProvider struct {
	token string
}

func NewVKProvider(token string) *VKProvider { return &VKProvider{token: token} }
func (v *VKProvider) Name() string           { return "vk" }
func (v *VKProvider) IsEnabled() bool        { return v.token != "" }
func (v *VKProvider) BotStartURL(string) string {
	return ""
}
func (v *VKProvider) SendLeadToAdmin(context.Context, *Lead, []UploadedPhoto) ([]int64, error) {
	return nil, nil
}
func (v *VKProvider) Start(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

type MaxProvider struct {
	token string
}

func NewMaxProvider(token string) *MaxProvider { return &MaxProvider{token: token} }
func (m *MaxProvider) Name() string            { return "max" }
func (m *MaxProvider) IsEnabled() bool         { return m.token != "" }
func (m *MaxProvider) BotStartURL(string) string {
	return ""
}
func (m *MaxProvider) SendLeadToAdmin(context.Context, *Lead, []UploadedPhoto) ([]int64, error) {
	return nil, nil
}
func (m *MaxProvider) Start(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// =============================================================================
// 7. HTTP-СЕРВЕР (РАЗДАЧА САЙТА index.html И ПРИЁМ ЗАЯВОК POST /api/lead)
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

// saveUploadedPhotosBackup сохраняет копии загруженных фото в папку uploads/<leadID>/,
// чтобы снимки не потерялись даже при временном сбое Telegram/прокси.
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

func handleLeadEndpoint(hub *MessengerHub, store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "метод не поддерживается"})
			return
		}

		// Ограничиваем размер запроса до 35 МБ для защиты сервера
		r.Body = http.MaxBytesReader(w, r.Body, 35<<20)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "некорректные данные формы или слишком большие файлы (лимит 30 МБ)"})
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
			Delivered:   false,
			CreatedAt:   time.Now(),
		}

		// Сохраняем резервную копию присланных фото на сервере
		saveUploadedPhotosBackup(lead.ID, photos)

		// Все веб-заявки отправляем напрямую оценщику (ADMIN_CHAT_ID)
		var botStartURL string
		tg, ok := hub.Get("telegram")
		if !ok || !tg.IsEnabled() {
			store.SaveLead(lead)
			log.Printf("[api] заявка #%s сохранена, но TELEGRAM_BOT_TOKEN не настроен в .env", lead.ID)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":    false,
				"error": "бот доставки заявок не настроен на сервере (проверьте TELEGRAM_BOT_TOKEN и ADMIN_CHAT_ID в .env)",
			})
			return
		}

		msgIDs, err := tg.SendLeadToAdmin(r.Context(), lead, photos)
		if err != nil {
			// Сохраняем заявку локально даже при сбое доставки, чтобы контакт клиента не пропал
			store.SaveLead(lead)
			log.Printf("[api] ошибка отправки заявки #%s (%s) оценщику: %v", lead.ID, lead.Phone, err)
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok":    false,
				"error": "не удалось доставить заявку оценщику в Telegram (проверьте прокси TELEGRAM_PROXY_URL и ADMIN_CHAT_ID в .env)",
			})
			return
		}

		lead.AdminMessageIDs = msgIDs
		lead.Delivered = true
		botStartURL = tg.BotStartURL(lead.ID)

		store.SaveLead(lead)
		log.Printf("[api] заявка #%s доставлена оценщику (тел=%s, категория=%s, фото=%d, связь=%s)",
			lead.ID, lead.Phone, lead.Category, lead.PhotosCount, lead.Messenger)

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"lead_id":       lead.ID,
			"bot_start_url": botStartURL,
		})
	}
}

// =============================================================================
// 8. ТОЧКА ВХОДА
// =============================================================================

// handleConfigEndpoint отдаёт фронтенду только публичные настройки (без секретных токенов!)
func handleConfigEndpoint(cfg Config, tg *TelegramProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"bot_username":  tg.BotUsername(),
			"bot_enabled":   tg.IsEnabled() && cfg.AdminChatID != 0,
			"phone_display": cfg.AppraiserPhoneDisplay,
			"phone_raw":     cfg.AppraiserPhoneRaw,
			"telegram":      cfg.AppraiserTelegram,
			"whatsapp":      cfg.AppraiserWhatsApp,
			"vk":            cfg.AppraiserVK,
			"max":           cfg.AppraiserMax,
		})
	}
}

// handleHealthEndpoint — лёгкий эндпоинт для внешнего пинга (cron-job.org / UptimeRobot).
func handleHealthEndpoint() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// isAllowedImageExt разрешает отдавать только безопасные форматы изображений.
func isAllowedImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".svg", ".avif", ".ico":
		return true
	default:
		return false
	}
}

// serveFirstExistingFile отдаёт первый найденный файл из списка кандидатов.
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
// но строго блокирует доступ к .env, main.go, bot_state.json и uploads/.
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

		// Главная страница без агрессивного кэширования, чтобы правки сразу были видны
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

func main() {
	cfg := loadConfig()
	if cfg.TelegramBotToken == "" {
		log.Println("[ВНИМАНИЕ] TELEGRAM_BOT_TOKEN пустой! Проверьте файл .env рядом с main.go.")
	}
	if cfg.AdminChatID == 0 {
		log.Println("[ВНИМАНИЕ] ADMIN_CHAT_ID не задан! Укажите числовой ID в файле .env.")
	}

	store := NewStore(cfg.StateFile)

	tgProvider := NewTelegramProvider(cfg, store)
	vkProvider := NewVKProvider(cfg.VKToken)
	maxProvider := NewMaxProvider(cfg.MaxToken)
	hub := NewMessengerHub(tgProvider, vkProvider, maxProvider)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if tgProvider.IsEnabled() {
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := tgProvider.InitMe(initCtx); err != nil {
			log.Printf("[telegram] не удалось выполнить getMe при старте: %s", tgProvider.sanitizeErr(err))
		}
		cancel()
	}

	hub.StartAll(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/lead", handleLeadEndpoint(hub, store))
	mux.HandleFunc("/api/config", handleConfigEndpoint(cfg, tgProvider))
	mux.HandleFunc("/healthz", handleHealthEndpoint())
	mux.Handle("/", safeStaticHandler())

	srv := &http.Server{
		Addr:              cfg.ServerAddr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[http] сервер запущен — откройте в браузере http://localhost%s", cfg.ServerAddr)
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
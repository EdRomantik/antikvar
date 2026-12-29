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
	"os"
	"os/signal"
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
	ServerAddr       string // Адрес HTTP-сервера (например, ":8080")
	TelegramBotToken string // Токен бота от @BotFather
	AdminChatID      int64  // Telegram Chat ID дяди (или твой для тестов)
	StateFile        string // Файл для сохранения связок чатов между перезапусками

	// Задел на будущее для единой архитектуры мессенджеров
	VKToken  string
	MaxToken string
}

// loadDotEnv аккуратно считывает локальный файл .env (если он существует).
// Реальные переменные окружения сервера всегда имеют приоритет над файлом .env.
func loadDotEnv(filename string) {
	raw, err := os.ReadFile(filename)
	if err != nil {
		return // На хостинге файла .env нет — это нормально
	}

	for _, line := range strings.Split(string(raw), "\n") {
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

		// Не перезаписываем переменные, уже заданные системой/хостингом
		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
}

func loadConfig() Config {
	loadDotEnv(".env")

	adminID, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("ADMIN_CHAT_ID")), 10, 64)

	addr := strings.TrimSpace(os.Getenv("SERVER_ADDR"))
	if addr == "" {
		// Поддержка переменной PORT, которую автоматически задают облачные хостинги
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

	return Config{
		ServerAddr:       addr,
		TelegramBotToken: strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		AdminChatID:      adminID,
		StateFile:        stateFile,
		VKToken:          strings.TrimSpace(os.Getenv("VK_TOKEN")),
		MaxToken:         strings.TrimSpace(os.Getenv("MAX_TOKEN")),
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
	ClientChatID    int64     `json:"client_chat_id,omitempty"`
	AdminMessageIDs []int64   `json:"admin_message_ids,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// MessengerProvider — общий интерфейс для всех ботов (Telegram, VK, MAX).
// Позволяет добавлять новые мессенджеры без переписывания HTTP-сервера и бизнес-логики.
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
// 3. ПОТОКОБЕЗОПАСНОЕ ХРАНИЛИЩЕ СВЯЗОК (КЛИЕНТ <-> СООБЩЕНИЯ У ДЯДИ)
// Сохраняет состояние в JSON, чтобы после перезапуска сервера дядя всё ещё
// мог нажать Reply на старую заявку и ответ дошёл нужному клиенту.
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
	if err != nil {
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

	// Привязываем все ранее отправленные дяде фото/сообщения по этой заявке к clientChatID,
	// чтобы дядя мог ответить Reply прямо на фотографию с сайта!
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
// 4. РЕАЛИЗАЦИЯ TELEGRAM-БОТА (ПЕРЕСЫЛКА НА ДЯДЮ И ОТВЕТЫ ОТ ЛИЦА БОТА)
// =============================================================================

type TelegramProvider struct {
	token       string
	adminChatID int64
	botUsername string
	store       *Store
	httpClient  *http.Client
}

func NewTelegramProvider(token string, adminChatID int64, store *Store) *TelegramProvider {
	return &TelegramProvider{
		token:       token,
		adminChatID: adminChatID,
		store:       store,
		httpClient:  &http.Client{Timeout: 40 * time.Second},
	}
}

func (t *TelegramProvider) Name() string    { return "telegram" }
func (t *TelegramProvider) IsEnabled() bool { return t.token != "" }

func (t *TelegramProvider) BotStartURL(leadID string) string {
	if t.botUsername == "" {
		return ""
	}
	if leadID != "" {
		return fmt.Sprintf("https://t.me/%s?start=lead_%s", t.botUsername, leadID)
	}
	return fmt.Sprintf("https://t.me/%s?start=site", t.botUsername)
}

func (t *TelegramProvider) apiURL(method string) string {
	return fmt.Sprintf("https://api.telegram.org/bot%s/%s", t.token, method)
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

// InitMe получает @username бота при старте, чтобы автоматически строить ссылки ?start=lead_...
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
	t.botUsername = me.Username
	log.Printf("[telegram] бот авторизован: @%s", t.botUsername)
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

// copyMessage отправляет копию любого сообщения (текст, фото, голосовое, файл)
// СТРОГО ОТ ЛИЦА БОТА (без плашки «Переслано от ...»).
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

// SendLeadToAdmin отправляет новую заявку и фото с сайта напрямую дяде в Telegram.
func (t *TelegramProvider) SendLeadToAdmin(ctx context.Context, lead *Lead, photos []UploadedPhoto) ([]int64, error) {
	if !t.IsEnabled() || t.adminChatID == 0 {
		return nil, errors.New("TELEGRAM_BOT_TOKEN или ADMIN_CHAT_ID не настроены")
	}

	phoneText := lead.Phone
	if phoneText == "" {
		phoneText = "не указан"
	}
	commentText := lead.Comment
	if commentText == "" {
		commentText = "—"
	}

	caption := fmt.Sprintf(
		"🖼 Новая заявка с сайта #%s\n"+
			"Категория: %s\n"+
			"Телефон: %s\n"+
			"Комментарий: %s\n"+
			"Выбранный мессенджер: %s\n\n"+
			"ℹ️ Когда клиент нажмёт «Старт» в боте, вы сможете нажать «Ответить» (Reply) прямо на это сообщение.",
		lead.ID, lead.Category, phoneText, commentText, lead.Messenger,
	)

	// Вариант 1: без фотографий
	if len(photos) == 0 {
		msgID, err := t.sendMessage(ctx, t.adminChatID, caption)
		if err != nil {
			return nil, err
		}
		return []int64{msgID}, nil
	}

	// Вариант 2: одно фото
	if len(photos) == 1 {
		msgID, err := t.sendSinglePhoto(ctx, t.adminChatID, photos[0], caption)
		if err != nil {
			return nil, err
		}
		return []int64{msgID}, nil
	}

	// Вариант 3: альбом из нескольких фото (sendMediaGroup, макс. 10)
	return t.sendMediaGroup(ctx, t.adminChatID, photos, caption)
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

// Start запускает Long Polling для приёма сообщений от клиентов и ответов дяди.
func (t *TelegramProvider) Start(ctx context.Context) error {
	if err := t.InitMe(ctx); err != nil {
		return err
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
			log.Printf("[telegram] ошибка getUpdates: %v (повтор через 3 сек)", err)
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
	// Служебная команда /id — помогает быстро узнать Chat ID дяди при первичной настройке
	if strings.TrimSpace(msg.Text) == "/id" {
		_, _ = t.sendMessage(ctx, msg.Chat.ID, fmt.Sprintf("Ваш Chat ID: %d", msg.Chat.ID))
		return
	}

	// Ветка 1: Пишет ДЯДЯ (Администратор)
	if t.adminChatID != 0 && msg.Chat.ID == t.adminChatID {
		t.handleAdminMessage(ctx, msg)
		return
	}

	// Ветка 2: Пишет КЛИЕНТ
	t.handleClientMessage(ctx, msg)
}

func (t *TelegramProvider) handleAdminMessage(ctx context.Context, msg *tgMessage) {
	if strings.HasPrefix(strings.TrimSpace(msg.Text), "/start") {
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"Вы авторизованы как эксперт (администратор).\n\n"+
				"Сюда будут приходить все заявки с сайта и сообщения клиентов.\n"+
				"Чтобы ответить клиенту от лица бота — просто нажмите «Ответить» (Reply) на его сообщение или фото заявки.")
		return
	}

	// Чтобы дядя мог общаться с десятками клиентов параллельно, он отвечает через Reply
	if msg.ReplyToMessage == nil {
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"ℹ️ Чтобы отправить ответ клиенту от лица бота, нажмите «Ответить» (Reply) на конкретное сообщение или заявку клиента.")
		return
	}

	clientChatID, leadID, found := t.store.ResolveClientByAdminMsg(msg.ReplyToMessage.MessageID)
	if !found {
		if leadID != "" {
			_, _ = t.sendMessage(ctx, t.adminChatID,
				fmt.Sprintf("⚠️ Клиент по заявке #%s ещё не нажал «Старт» в боте. Позвоните ему по телефону из заявки или дождитесь его сообщения.", leadID))
			return
		}
		_, _ = t.sendMessage(ctx, t.adminChatID,
			"⚠️ Не удалось определить клиента для этого сообщения. Нажмите «Ответить» (Reply) на сообщение клиента или привязанную заявку.")
		return
	}

	// Отправляем ответ дяди клиенту строго ОТ ЛИЦА БОТА (поддерживает текст, фото, голос, файлы)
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

	// Обработка перехода с сайта по deep-link: /start lead_XXXXXX или /start site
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
						"🔗 Клиент %s подключился к боту по заявке #%s.\n"+
							"Нажмите «Ответить» (Reply) на это сообщение или на фото заявки, чтобы написать ему от лица бота.",
						userLabel, lead.ID,
					)
					if noticeID, err := t.sendMessage(ctx, t.adminChatID, adminNotice); err == nil {
						t.store.MapAdminMsgToClient(noticeID, clientChatID)
					}
				}
				return
			}
		}

		// Обычный вход в бота без заявки
		_, _ = t.sendMessage(ctx, clientChatID,
			"Здравствуйте! Это официальный бот частного эксперта по оценке и скупке антиквариата.\n\n"+
				"Отправьте сюда 2–3 фотографии предмета (общий вид, оборот, клейма) — эксперт назовёт честную цену выкупа за 5–10 минут.")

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

	// Если клиент прислал обычный текст — отправляем дяде одной понятной карточкой
	if msg.Text != "" {
		forwardedText := fmt.Sprintf("📩 Сообщение от клиента %s%s:\n\n%s", userLabel, leadTag, msg.Text)
		if adminMsgID, err := t.sendMessage(ctx, t.adminChatID, forwardedText); err == nil {
			t.store.MapAdminMsgToClient(adminMsgID, clientChatID)
		}
		return
	}

	// Если клиент прислал фото, голосовое, видео или файл — отправляем заголовок + копию вложения
	headerText := fmt.Sprintf("📎 Вложение от клиента %s%s (нажмите Reply на это или следующее сообщение):", userLabel, leadTag)
	if headerID, err := t.sendMessage(ctx, t.adminChatID, headerText); err == nil {
		t.store.MapAdminMsgToClient(headerID, clientChatID)
	}
	if copiedID, err := t.copyMessage(ctx, t.adminChatID, clientChatID, msg.MessageID); err == nil {
		t.store.MapAdminMsgToClient(copiedID, clientChatID)
	}
}

// =============================================================================
// 5. ЗАГОТОВКИ ПОД ВКОНТАКТЕ И MAX (ЕДИНЫЙ ИНТЕРФЕЙС MessengerProvider)
// Когда дойдёт очередь до ботов ВК и MAX, логику добавляем прямо сюда.
// =============================================================================

type VKProvider struct {
	token string
}

func NewVKProvider(token string) *VKProvider { return &VKProvider{token: token} }
func (v *VKProvider) Name() string           { return "vk" }
func (v *VKProvider) IsEnabled() bool        { return v.token != "" }
func (v *VKProvider) BotStartURL(string) string {
	// TODO: вернуть ссылку вида https://vk.me/your_group после создания сообщества
	return ""
}
func (v *VKProvider) SendLeadToAdmin(context.Context, *Lead, []UploadedPhoto) ([]int64, error) {
	// TODO: реализовать отправку через VK Messages API (messages.send + photos.getMessagesUploadServer)
	return nil, nil
}
func (v *VKProvider) Start(ctx context.Context) error {
	// TODO: подключить VK Bots Long Poll API / Callback API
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
	// TODO: вернуть ссылку на бота MAX после регистрации
	return ""
}
func (m *MaxProvider) SendLeadToAdmin(context.Context, *Lead, []UploadedPhoto) ([]int64, error) {
	// TODO: реализовать отправку через Bot API мессенджера MAX
	return nil, nil
}
func (m *MaxProvider) Start(ctx context.Context) error {
	// TODO: запустить polling / webhook мессенджера MAX
	<-ctx.Done()
	return ctx.Err()
}

// =============================================================================
// 6. HTTP-СЕРВЕР (РАЗДАЧА САЙТА index.html И ПРИЁМ ЗАЯВОК POST /api/lead)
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

func handleLeadEndpoint(hub *MessengerHub, store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "метод не поддерживается"})
			return
		}

		// Ограничиваем размер запроса до 35 МБ для защиты сервера
		r.Body = http.MaxBytesReader(w, r.Body, 35<<20)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "некорректные данные формы или слишком большие файлы"})
			return
		}

		category := strings.TrimSpace(r.FormValue("category"))
		if category == "" {
			category = "Антиквариат"
		}
		phone := strings.TrimSpace(r.FormValue("phone"))
		comment := strings.TrimSpace(r.FormValue("comment"))
		messenger := strings.TrimSpace(r.FormValue("messenger"))
		if messenger == "" {
			messenger = "telegram"
		}

		// Считываем до 10 прикреплённых фотографий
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
				photos = append(photos, UploadedPhoto{
					Filename: fh.Filename,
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

		// Все веб-заявки отправляем дяде в Telegram (основной рабочий канал эксперта)
		var botStartURL string
		if tg, ok := hub.Get("telegram"); ok && tg.IsEnabled() {
			msgIDs, err := tg.SendLeadToAdmin(r.Context(), lead, photos)
			if err != nil {
				log.Printf("[api] ошибка отправки заявки #%s в Telegram: %v", lead.ID, err)
				writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "не удалось доставить заявку в Telegram"})
				return
			}
			lead.AdminMessageIDs = msgIDs
			botStartURL = tg.BotStartURL(lead.ID)
		}

		store.SaveLead(lead)
		log.Printf("[api] создана заявка #%s (категория=%s, фото=%d, мессенджер=%s)", lead.ID, lead.Category, lead.PhotosCount, lead.Messenger)

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"lead_id":       lead.ID,
			"bot_start_url": botStartURL,
		})
	}
}

// =============================================================================
// 7. ТОЧКА ВХОДА
// =============================================================================

func main() {
	cfg := loadConfig()
	store := NewStore(cfg.StateFile)

	// Регистрируем все мессенджеры через единый интерфейс MessengerProvider
	tgProvider := NewTelegramProvider(cfg.TelegramBotToken, cfg.AdminChatID, store)
	vkProvider := NewVKProvider(cfg.VKToken)
	maxProvider := NewMaxProvider(cfg.MaxToken)
	hub := NewMessengerHub(tgProvider, vkProvider, maxProvider)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Запускаем активных ботов в фоне
	hub.StartAll(ctx)

	// Настраиваем HTTP-маршруты: API для формы + раздача самого сайта index.html
	mux := http.NewServeMux()
	mux.HandleFunc("/api/lead", handleLeadEndpoint(hub, store))
	mux.Handle("/", http.FileServer(http.Dir(".")))

	srv := &http.Server{
		Addr:              cfg.ServerAddr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[http] сервер запущен на http://localhost%s", cfg.ServerAddr)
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
package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"budget-bot/internal/domain"
	grpcclient "budget-bot/internal/grpc"
	"budget-bot/internal/llm"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type photoReceipts struct {
	db       *sql.DB
	reader   llm.ReceiptReader
	fileBase string
	slots    chan struct{}
}

func (h *Handler) WithPhotoReceipts(db *sql.DB, reader llm.ReceiptReader, telegramBase string) {
	h.photos = &photoReceipts{db: db, reader: reader, slots: make(chan struct{}, 2), fileBase: strings.TrimSuffix(telegramBase, "/bot%s/%s")}
}

type photoCard struct {
	id, version, sourceMessage int64
	status, txID               string
	draft                      photoDraft
}

func (p *photoReceipts) card(ctx context.Context, s *repository.UserSession, id int64) (photoCard, error) {
	var c photoCard
	var data []byte
	err := p.db.QueryRowContext(ctx, `SELECT id,version,photo_message,status,transaction_id,draft FROM photo_receipts WHERE id=? AND telegram_id=? AND user_id=? AND tenant_id=?`, id, s.TelegramID, s.UserID, s.TenantID).Scan(&c.id, &c.version, &c.sourceMessage, &c.status, &c.txID, &data)
	if err == nil {
		err = json.Unmarshal(data, &c.draft)
	}
	return c, err
}

func (h *Handler) downloadPhoto(ctx context.Context, photos []tg.PhotoSize) ([]byte, error) {
	const maxBytes = 8 << 20
	var best tg.PhotoSize
	for _, p := range photos {
		if p.FileSize <= maxBytes && (best.FileID == "" || p.Width*p.Height > best.Width*best.Height) {
			best = p
		}
	}
	if best.FileID == "" {
		return nil, errors.New("no suitable photo size")
	}
	file, err := h.bot.GetFile(tg.FileConfig{FileID: best.FileID})
	if err != nil || file.FilePath == "" || file.FileSize > maxBytes {
		return nil, errors.New("unavailable Telegram file")
	}
	addr, err := url.JoinPath(h.photos.fileBase, "file", "bot"+h.bot.Token, file.FilePath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	res, err := h.bot.Client.Do(req)
	if err != nil {
		return nil, errors.New("receipt photo download failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("receipt photo unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return nil, errors.New("invalid Telegram photo")
	}
	return raw, nil
}

func (h *Handler) handleReceiptPhoto(ctx context.Context, msg *tg.Message) {
	if msg.From == nil || msg.Chat == nil || msg.Chat.ID != msg.From.ID {
		return
	}
	chat := msg.From.ID
	locale := h.userLocale(ctx, chat)
	say := func(ru, en string) { _, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, ru, en))) }
	s, ok := h.getSessionWithErrorHandling(ctx, chat, chat)
	if !ok {
		return
	}
	if h.photos == nil || h.photos.reader == nil {
		say("Распознавание фото сейчас недоступно.", "Photo recognition is currently unavailable.")
		return
	}
	select {
	case h.photos.slots <- struct{}{}:
		defer func() { <-h.photos.slots }()
	default:
		say("Бот ещё читает предыдущие чеки. Пришлите фото чуть позже.", "Receipt recognition is busy. Resend the photo shortly.")
		return
	}
	var id int64
	err := h.photos.db.QueryRowContext(ctx, `SELECT id FROM photo_receipts WHERE telegram_id=? AND photo_message=?`, chat, msg.MessageID).Scan(&id)
	if err == nil {
		h.sendPhotoCard(ctx, s, id, locale)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		say("Не удалось открыть черновик.", "Could not load the draft.")
		return
	}
	cats, err := h.categories.ListCategories(ctx, s.TenantID, s.AccessToken, domain.TransactionExpense, locale)
	if err != nil || len(cats) == 0 {
		say("Для чека нужны категории расходов. Проверьте /categories.", "The receipt needs expense categories. Check /categories.")
		return
	}
	_, _ = h.bot.Request(tg.NewChatAction(chat, tg.ChatTyping))
	raw, err := h.downloadPhoto(ctx, msg.Photo)
	if err != nil {
		say("Не удалось загрузить фото. Пришлите его ещё раз.", "Could not download the photo. Please resend it.")
		return
	}
	names := make([]string, len(cats))
	for i, c := range cats {
		names[i] = c.Name
	}
	receipt, err := h.photos.reader.ReadReceipt(ctx, raw, names)
	if err != nil {
		h.logger.Warn("photo receipt recognition failed", zap.Error(err))
		say("Не удалось прочитать чек. Пришлите фото ещё раз или введите расход текстом.", "Could not read the receipt. Resend the photo or enter the expense as text.")
		return
	}
	if !receipt.IsReceipt {
		say("Пришлите фото одного чека покупки целиком.", "Send one complete purchase receipt per photo.")
		return
	}
	draft := readPhotoDraft(receipt, cats, time.Unix(int64(msg.Date), 0))
	data, err := json.Marshal(draft)
	if err == nil {
		err = h.photos.db.QueryRowContext(ctx, `INSERT INTO photo_receipts(telegram_id,photo_message,user_id,tenant_id,draft) VALUES(?,?,?,?,?) ON CONFLICT(telegram_id,photo_message) DO UPDATE SET photo_message=excluded.photo_message RETURNING id`, chat, msg.MessageID, s.UserID, s.TenantID, string(data)).Scan(&id)
	}
	if err != nil {
		say("Не удалось сохранить черновик.", "Could not keep the draft.")
		return
	}
	h.sendPhotoCard(ctx, s, id, locale)
}

func (h *Handler) sendPhotoCard(ctx context.Context, s *repository.UserSession, id int64, locale string) {
	c, err := h.photos.card(ctx, s, id)
	if err != nil || c.status != "draft" && c.status != "saving" {
		return
	}
	text, kb := c.view(locale)
	msg := tg.NewMessage(s.TelegramID, text)
	msg.ReplyMarkup = kb
	_, _ = h.bot.Send(msg)
}

func (c photoCard) view(locale string) (string, tg.InlineKeyboardMarkup) {
	prefix := photoRef(c.id, c.version)
	btn := func(label, action string) tg.InlineKeyboardButton {
		return tg.NewInlineKeyboardButtonData(label, prefix+action)
	}
	row := tg.NewInlineKeyboardRow
	if c.status == "saving" {
		return tr(locale, "Проверить сохранение чека", "Check receipt save"), tg.NewInlineKeyboardMarkup(row(btn(tr(locale, "Продолжить", "Continue"), "save")))
	}
	var rows [][]tg.InlineKeyboardButton
	if c.draft.ready() {
		rows = append(rows, row(btn(tr(locale, "Сохранить ", "Save ")+displayPaymentAmount(c.draft.Amount, c.draft.Currency), "save")))
	}
	if c.draft.Currency == "" {
		rows = append(rows, row(btn("EUR", "EUR"), btn("USD", "USD"), btn("RUB", "RUB")))
	}
	rows = append(rows, row(btn(tr(locale, "Сумма, валюта и дата", "Amount, currency and date"), "edit"), btn(tr(locale, "Категория", "Category"), "cats")))
	if len(c.draft.Categories) > 1 && len(c.draft.Groups) > 0 && c.draft.Amount > 1 {
		rows = append(rows, row(btn(tr(locale, "Изменить разбивку", "Edit split"), "parts")))
	}
	rows = append(rows, row(btn(tr(locale, "Отмена", "Cancel"), "cancel")))
	return c.draft.preview(locale), tg.NewInlineKeyboardMarkup(rows...)
}

func (p *photoReceipts) change(ctx context.Context, c photoCard) bool {
	data, err := json.Marshal(c.draft)
	if err != nil {
		return false
	}
	res, err := p.db.ExecContext(ctx, `UPDATE photo_receipts SET version=version+1,draft=? WHERE id=? AND version=? AND status='draft'`, string(data), c.id, c.version)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

func (h *Handler) handlePhotoCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if h.photos == nil || cb.From == nil || cb.Message == nil || cb.Message.Chat == nil || cb.Message.Chat.ID != cb.From.ID {
		return
	}
	chat := cb.From.ID
	locale := h.userLocale(ctx, chat)
	// Answer promptly, even when a budget RPC has to be retried.
	_, _ = h.bot.Request(tg.NewCallback(cb.ID, ""))
	unavailable := func() {
		_, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, "Эта версия чека уже закрыта или изменена.", "This receipt draft was closed or changed.")))
	}
	tokens := strings.Split(cb.Data, ":")
	if len(tokens) != 4 {
		return
	}
	id, err := strconv.ParseInt(tokens[1], 10, 64)
	if err != nil {
		return
	}
	v, err := strconv.ParseInt(tokens[2], 10, 64)
	if err != nil {
		return
	}
	s, ok := h.getSessionWithErrorHandling(ctx, chat, chat)
	if !ok {
		return
	}
	c, err := h.photos.card(ctx, s, id)
	if err != nil || c.version != v || (c.status != "draft" && (c.status != "saving" || tokens[3] != "save")) {
		unavailable()
		return
	}
	switch action := tokens[3]; action {
	case "save":
		if !c.draft.ready() {
			unavailable()
			return
		}
		h.savePhoto(ctx, s, c, cb.Message.MessageID, locale)
		return
	case "cancel":
		res, err := h.photos.db.ExecContext(ctx, `UPDATE photo_receipts SET status='cancelled' WHERE id=? AND version=? AND status='draft'`, id, v)
		if err != nil {
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			unavailable()
			return
		}
		_, _ = h.bot.Request(tg.NewEditMessageText(chat, cb.Message.MessageID, tr(locale, "Чек отменён", "Receipt cancelled")))
		return
	case "edit":
		h.askPhotoCorrection(ctx, chat, c, -1, locale)
		return
	case "cats", "parts":
		if action == "parts" && len(c.draft.Groups) == 0 {
			return
		}
		var rows [][]tg.InlineKeyboardButton
		caption := tr(locale, "Выберите категорию для всей суммы", "Choose a category for the full total")
		prefix := "c"
		if action == "parts" {
			prefix = "p"
			caption = tr(locale, "Выберите категорию для части суммы", "Choose a category for part of the total")
		}
		for i, g := range c.draft.Categories {
			if action == "parts" && g.ID == c.draft.Groups[0].ID {
				continue
			}
			rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(g.Name, photoRef(id, v)+prefix+strconv.Itoa(i))))
		}
		rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Назад", "Back"), photoRef(id, v)+"back")))
		_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, cb.Message.MessageID, caption, tg.NewInlineKeyboardMarkup(rows...)))
		return
	case "back":
		text, kb := c.view(locale)
		_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, cb.Message.MessageID, text, kb))
		return
	case "EUR", "USD", "RUB":
		c.draft.Currency = action
	default:
		if !strings.HasPrefix(action, "c") && !strings.HasPrefix(action, "p") {
			return
		}
		i, err := strconv.Atoi(action[1:])
		if err != nil || i < 0 || i >= len(c.draft.Categories) {
			return
		}
		if action[0] == 'p' {
			h.askPhotoCorrection(ctx, chat, c, i, locale)
			return
		}
		group := c.draft.Categories[i]
		group.Amount = c.draft.Amount
		c.draft.Groups = []photoAllocation{group}
	}
	if !h.photos.change(ctx, c) {
		unavailable()
		return
	}
	c.version++
	text, kb := c.view(locale)
	_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, cb.Message.MessageID, text, kb))
}

func (h *Handler) askPhotoCorrection(ctx context.Context, chat int64, c photoCard, index int, locale string) {
	text := tr(locale, "Исправление чека · ответьте суммой и валютой, например 12,34 EUR. Можно добавить дату в формате ГГГГ-ММ-ДД.", "Edit receipt · reply with amount and currency, e.g. 12.34 EUR. Optionally add the date as YYYY-MM-DD.")
	if index >= 0 {
		text = tr(locale, "Разбивка чека · ", "Receipt split · ") + c.draft.Categories[index].Name + "\n" + tr(locale, "Ответьте суммой этой категории или 0, чтобы убрать её.", "Reply with this category’s amount, or 0 to remove it.")
	}
	prompt := tg.NewMessage(chat, text)
	prompt.ReplyMarkup = tg.ForceReply{ForceReply: true, Selective: true}
	message, err := h.bot.Send(prompt)
	if err == nil {
		_, err = h.photos.db.ExecContext(ctx, `INSERT INTO photo_receipt_prompts(telegram_id,message_id,receipt_id,version,category_index) VALUES(?,?,?,?,?)`, chat, message.MessageID, c.id, c.version, index)
	}
	if err != nil {
		h.logger.Warn("could not open receipt correction")
	}
}

func (h *Handler) handleReceiptCorrection(ctx context.Context, msg *tg.Message) bool {
	target := msg.ReplyToMessage
	if target == nil || target.From == nil || target.From.ID != h.bot.Self.ID || msg.Chat == nil || msg.From == nil || msg.Chat.ID != msg.From.ID {
		return false
	}
	isPrompt := strings.HasPrefix(target.Text, "Исправление чека · ") || strings.HasPrefix(target.Text, "Edit receipt · ") || strings.HasPrefix(target.Text, "Разбивка чека · ") || strings.HasPrefix(target.Text, "Receipt split · ")
	if !isPrompt {
		return false
	}
	if h.photos == nil {
		return true
	}
	chat := msg.From.ID
	locale := h.userLocale(ctx, chat)
	var id, v int64
	var index int
	s, ok := h.getSessionWithErrorHandling(ctx, chat, chat)
	if !ok {
		return true
	}
	promptErr := h.photos.db.QueryRowContext(ctx, `SELECT receipt_id,version,category_index FROM photo_receipt_prompts WHERE telegram_id=? AND message_id=?`, chat, target.MessageID).Scan(&id, &v, &index)
	c, err := h.photos.card(ctx, s, id)
	if promptErr != nil || err != nil || c.version != v || c.status != "draft" {
		_, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, "Откройте актуальный черновик чека.", "Open the latest receipt draft.")))
		return true
	}
	valid := false
	if index == -1 {
		valid = c.draft.correct(msg.Text)
	} else {
		valid = c.draft.adjustShare(index, msg.Text)
	}
	if !valid {
		h.askPhotoCorrection(ctx, chat, c, index, locale)
		return true
	}
	if h.photos.change(ctx, c) {
		h.sendPhotoCard(ctx, s, id, locale)
	}
	return true
}

// Freeze the approved draft before either RPC. Both request keys and payloads
// survive process restarts, double taps and lost responses.
func (h *Handler) savePhoto(ctx context.Context, s *repository.UserSession, c photoCard, message int, locale string) {
	res, err := h.photos.db.ExecContext(ctx, `UPDATE photo_receipts SET status='saving' WHERE id=? AND version=? AND status IN ('draft','saving')`, c.id, c.version)
	if err != nil {
		return
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return
	}
	d := c.draft
	day, _ := time.Parse(time.DateOnly, d.Date)
	key := fmt.Sprintf("tg-photo:%d:%d:%d", h.bot.Self.ID, s.TelegramID, c.sourceMessage)
	if c.txID == "" {
		purchase, e := h.txClient.CreateTransaction(ctx, &grpcclient.CreateTransactionRequest{TenantID: s.TenantID, Type: "expense", AmountMinor: d.Amount, Currency: d.Currency, Description: d.Merchant, OccurredAt: day.Add(12 * time.Hour), CategoryID: d.Groups[0].ID, RequestKey: key}, s.AccessToken)
		if e != nil || purchase.GetId() == "" {
			// These codes definitively reject creation; allow a corrected draft.
			if status.Code(e) == codes.InvalidArgument || status.Code(e) == codes.FailedPrecondition {
				_, _ = h.photos.db.ExecContext(ctx, `UPDATE photo_receipts SET status='draft',version=version+1 WHERE id=? AND version=? AND status='saving' AND transaction_id=''`, c.id, c.version)
				_, _ = h.bot.Send(tg.NewMessage(s.TelegramID, tr(locale, "Бюджет отклонил расход. Проверьте валюту, курс и категорию.", "The budget rejected the expense. Check currency, exchange rate and category.")))
				h.sendPhotoCard(ctx, s, c.id, locale)
				return
			}
			h.retryPhoto(s, c, message, locale)
			return
		}
		c.txID = purchase.Id
		if _, err = h.photos.db.ExecContext(ctx, `UPDATE photo_receipts SET transaction_id=? WHERE id=? AND status='saving'`, c.txID, c.id); err != nil {
			h.retryPhoto(s, c, message, locale)
			return
		}
	}
	if len(d.Groups) > 1 {
		split := &pb.SetTransactionSplitRequest{Id: c.txID, RequestKey: key + ":split"}
		for _, g := range d.Groups[1:] {
			split.CategoryParts = append(split.CategoryParts, &pb.TransactionCategoryPart{CategoryId: g.ID, MinorUnits: g.Amount})
		}
		if _, err = h.txClient.SetSplit(ctx, s.TenantID, s.AccessToken, split); err != nil {
			h.retryPhoto(s, c, message, locale)
			return
		}
	}
	_, err = h.photos.db.ExecContext(ctx, `UPDATE photo_receipts SET status='saved' WHERE id=? AND status='saving'`, c.id)
	if err != nil {
		h.retryPhoto(s, c, message, locale)
		return
	}
	text := tr(locale, "Расход сохранён", "Expense saved") + "\n" + displayPaymentAmount(d.Amount, d.Currency)
	if d.Merchant != "" {
		text += "\n" + d.Merchant
	}
	for _, g := range d.Groups {
		text += "\n" + g.Name + " · " + displayPaymentAmount(g.Amount, d.Currency)
	}
	_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(s.TelegramID, message, text, editReceiptKeyboard(locale, c.txID)))
}

func (h *Handler) retryPhoto(s *repository.UserSession, c photoCard, message int, locale string) {
	text := tr(locale, "Сохранение не подтверждено. Нажмите ещё раз.", "Save has not been confirmed. Tap to retry.")
	if c.txID != "" {
		text = tr(locale, "Расход записан. Повторите сохранение разбивки.", "Expense recorded. Retry saving the category split.")
	}
	kb := tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Продолжить", "Retry"), photoRef(c.id, c.version)+"save")))
	_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(s.TelegramID, message, text, kb))
}

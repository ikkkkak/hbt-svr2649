package whatsapp

import (
	"apartments-clone-server/models"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"gorm.io/gorm"
)

const (
	claimBatch  = 20
	maxAttempts = 3
)

// StartSender runs the campaign sender loop in the background. Messages are
// claimed with FOR UPDATE SKIP LOCKED, so several server replicas never send
// the same message twice.
func StartSender(db *gorm.DB) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("❌ whatsapp sender crashed: %v", r)
			}
		}()
		cfg := LoadConfig()
		if !cfg.CanSend() {
			log.Println("ℹ️ WhatsApp campaigns: WHATSAPP_ACCESS_TOKEN / WHATSAPP_PHONE_NUMBER_ID not set — sender idle")
			return
		}
		log.Printf("✅ WhatsApp campaign sender started (%d msg/s)", cfg.RatePerSec)

		// Crash recovery: rows claimed but never handed to WhatsApp go back to the queue.
		db.Exec(`UPDATE whatsapp_messages SET status = ?, updated_at = now()
		         WHERE status = ? AND wa_message_id = '' AND updated_at < now() - interval '5 minutes'`,
			models.WAMsgQueued, models.WAMsgSending)

		interval := time.Second / time.Duration(cfg.RatePerSec)
		for {
			n := runOnce(db, cfg, interval)
			if n == 0 {
				time.Sleep(3 * time.Second)
			}
		}
	}()
}

type claimedMsg struct {
	ID         uint
	CampaignID uint
	Phone      string
	FirstName  string
	Attempts   int
}

func runOnce(db *gorm.DB, cfg Config, interval time.Duration) int {
	// Numbers that opted out after the campaign was queued are never sent.
	db.Exec(`UPDATE whatsapp_messages m SET status = ?, error_title = 'Opted out', updated_at = now()
	         FROM whatsapp_opt_outs o
	         WHERE m.status = ? AND m.phone = o.phone`, models.WAMsgCancelled, models.WAMsgQueued)

	var msgs []claimedMsg
	err := db.Raw(`
		WITH c AS (
			SELECT m.id FROM whatsapp_messages m
			JOIN whatsapp_campaigns k ON k.id = m.campaign_id
			WHERE m.status = ? AND k.status IN (?, ?)
			ORDER BY m.id
			LIMIT ?
			FOR UPDATE OF m SKIP LOCKED
		)
		UPDATE whatsapp_messages w
		SET status = ?, attempts = w.attempts + 1, updated_at = now()
		FROM c WHERE w.id = c.id
		RETURNING w.id, w.campaign_id, w.phone, w.first_name, w.attempts`,
		models.WAMsgQueued, models.WACampaignQueued, models.WACampaignSending, claimBatch,
		models.WAMsgSending).Scan(&msgs).Error
	if err != nil {
		log.Printf("⚠️ whatsapp claim: %v", err)
		time.Sleep(10 * time.Second)
		return 0
	}
	if len(msgs) == 0 {
		completeFinishedCampaigns(db)
		return 0
	}

	campaigns := map[uint]*models.WhatsAppCampaign{}
	for _, m := range msgs {
		if _, ok := campaigns[m.CampaignID]; ok {
			continue
		}
		var c models.WhatsAppCampaign
		if err := db.First(&c, m.CampaignID).Error; err == nil {
			campaigns[m.CampaignID] = &c
			if c.Status == models.WACampaignQueued {
				now := time.Now()
				db.Model(&models.WhatsAppCampaign{}).Where("id = ? AND status = ?", c.ID, models.WACampaignQueued).
					Updates(map[string]any{"status": models.WACampaignSending, "started_at": now})
			}
		}
	}

	tick := time.NewTicker(interval)
	defer tick.Stop()
	for i, m := range msgs {
		c := campaigns[m.CampaignID]
		if c == nil {
			continue
		}
		// Cancel is honoured within a few messages.
		if i > 0 && i%5 == 0 {
			var st string
			db.Model(&models.WhatsAppCampaign{}).Where("id = ?", c.ID).Pluck("status", &st)
			if st == models.WACampaignCancelled {
				c.Status = st
			}
		}
		if c.Status == models.WACampaignCancelled {
			db.Model(&models.WhatsAppMessage{}).Where("id = ?", m.ID).
				Updates(map[string]any{"status": models.WAMsgCancelled})
			continue
		}
		<-tick.C
		sendOne(db, cfg, c, m)
	}
	completeFinishedCampaigns(db)
	return len(msgs)
}

// BuildTemplate turns a campaign + recipient into the API message.
func BuildTemplate(c *models.WhatsAppCampaign, phone, firstName string) TemplateMessage {
	var params []string
	_ = json.Unmarshal([]byte(c.BodyParams), &params)
	name := strings.TrimSpace(firstName)
	if name == "" {
		switch {
		case strings.HasPrefix(c.TemplateLanguage, "ar"):
			name = "عزيزنا"
		case strings.HasPrefix(c.TemplateLanguage, "fr"):
			name = "cher client"
		default:
			name = "there"
		}
	}
	for i := range params {
		params[i] = strings.ReplaceAll(params[i], "{first_name}", name)
	}
	return TemplateMessage{
		To:             phone,
		TemplateName:   c.TemplateName,
		Language:       c.TemplateLanguage,
		HeaderImageURL: c.HeaderImageURL,
		BodyParams:     params,
		ButtonURLParam: c.ButtonURLParam,
	}
}

func sendOne(db *gorm.DB, cfg Config, c *models.WhatsAppCampaign, m claimedMsg) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	wamid, err := cfg.SendTemplate(ctx, BuildTemplate(c, m.Phone, m.FirstName))
	now := time.Now()
	if err == nil {
		db.Model(&models.WhatsAppMessage{}).Where("id = ?", m.ID).Updates(map[string]any{
			"status": models.WAMsgSent, "wa_message_id": wamid, "sent_at": now,
			"error_code": 0, "error_title": "", "error_detail": "",
		})
		return
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		apiErr = &APIError{Message: err.Error()}
	}
	upd := map[string]any{
		"error_code":   apiErr.Code,
		"error_title":  truncate(firstNonEmpty(apiErr.Title, apiErr.Message), 255),
		"error_detail": truncate(apiErr.Details, 2000),
	}
	if apiErr.Retryable() && m.Attempts < maxAttempts {
		upd["status"] = models.WAMsgQueued
		db.Model(&models.WhatsAppMessage{}).Where("id = ?", m.ID).Updates(upd)
		// Back off when WhatsApp throttles us or is down.
		time.Sleep(time.Duration(m.Attempts*5) * time.Second)
		return
	}
	upd["status"] = models.WAMsgFailed
	upd["failed_at"] = now
	db.Model(&models.WhatsAppMessage{}).Where("id = ?", m.ID).Updates(upd)
}

func completeFinishedCampaigns(db *gorm.DB) {
	db.Exec(`UPDATE whatsapp_campaigns k SET status = ?, completed_at = now(), updated_at = now()
	         WHERE k.status IN (?, ?) AND NOT EXISTS (
	           SELECT 1 FROM whatsapp_messages m
	           WHERE m.campaign_id = k.id AND m.status IN (?, ?))`,
		models.WACampaignCompleted, models.WACampaignQueued, models.WACampaignSending,
		models.WAMsgQueued, models.WAMsgSending)
}

// StatusUpdate is one delivery receipt from the webhook.
type StatusUpdate struct {
	WAMessageID string
	Status      string // sent | delivered | read | failed
	At          time.Time
	ErrorCode   int
	ErrorTitle  string
	ErrorDetail string
}

// ApplyStatus moves a message forward (never backwards: receipts can arrive out of order).
func ApplyStatus(db *gorm.DB, u StatusUpdate) {
	rankSQL := `CASE status WHEN 'sent' THEN 2 WHEN 'delivered' THEN 3 WHEN 'read' THEN 4 WHEN 'failed' THEN 5 ELSE 1 END`
	q := db.Model(&models.WhatsAppMessage{}).Where("wa_message_id = ?", u.WAMessageID)
	switch u.Status {
	case "sent":
		q.Where(rankSQL + " < 2").Updates(map[string]any{"status": models.WAMsgSent, "sent_at": gorm.Expr("COALESCE(sent_at, ?)", u.At)})
	case "delivered":
		q.Where(rankSQL + " < 3").Updates(map[string]any{
			"status": models.WAMsgDelivered, "delivered_at": u.At,
			"sent_at": gorm.Expr("COALESCE(sent_at, ?)", u.At),
		})
	case "read":
		q.Where(rankSQL + " < 4").Updates(map[string]any{
			"status": models.WAMsgRead, "read_at": u.At,
			"delivered_at": gorm.Expr("COALESCE(delivered_at, ?)", u.At),
			"sent_at":      gorm.Expr("COALESCE(sent_at, ?)", u.At),
		})
	case "failed":
		q.Where("status NOT IN ?", []string{models.WAMsgDelivered, models.WAMsgRead}).Updates(map[string]any{
			"status": models.WAMsgFailed, "failed_at": u.At,
			"error_code":   u.ErrorCode,
			"error_title":  truncate(u.ErrorTitle, 255),
			"error_detail": truncate(u.ErrorDetail, 2000),
		})
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

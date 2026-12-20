package routes

import (
	"apartments-clone-server/models"
	"apartments-clone-server/services/whatsapp"
	"apartments-clone-server/storage"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/kataras/iris/v12"
	"gorm.io/gorm/clause"
)

// WhatsApp Cloud API webhook (Meta → us): delivery receipts and replies.
// Callback URL to register in Meta: https://api.meskeny.com/api/whatsapp/webhook

// GET /api/whatsapp/webhook — Meta's one-time verification handshake.
func WhatsAppWebhookVerify(ctx iris.Context) {
	cfg := whatsapp.LoadConfig()
	mode := ctx.URLParam("hub.mode")
	token := ctx.URLParam("hub.verify_token")
	challenge := ctx.URLParam("hub.challenge")
	if mode == "subscribe" && cfg.VerifyToken != "" &&
		subtle.ConstantTimeCompare([]byte(token), []byte(cfg.VerifyToken)) == 1 {
		ctx.ContentType("text/plain")
		ctx.WriteString(challenge)
		return
	}
	ctx.StatusCode(iris.StatusForbidden)
}

type waWebhook struct {
	Entry []struct {
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Statuses []struct {
					ID          string `json:"id"`
					Status      string `json:"status"`
					Timestamp   string `json:"timestamp"`
					RecipientID string `json:"recipient_id"`
					Errors      []struct {
						Code      int    `json:"code"`
						Title     string `json:"title"`
						Message   string `json:"message"`
						ErrorData struct {
							Details string `json:"details"`
						} `json:"error_data"`
					} `json:"errors"`
				} `json:"statuses"`
				Messages []struct {
					From string `json:"from"`
					Type string `json:"type"`
					Text struct {
						Body string `json:"body"`
					} `json:"text"`
					Button struct {
						Text    string `json:"text"`
						Payload string `json:"payload"`
					} `json:"button"`
				} `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

var waStopWords = map[string]bool{
	"stop": true, "unsubscribe": true, "arret": true, "arrêt": true, "arreter": true, "arrêter": true,
	"stopper": true, "توقف": true, "توقيف": true, "الغاء": true, "إلغاء": true, "ايقاف": true, "إيقاف": true,
	"stop promotions": true,
}
var waStartWords = map[string]bool{"start": true, "subscribe": true, "ابدأ": true, "ابدا": true}

// POST /api/whatsapp/webhook — statuses (sent/delivered/read/failed) and inbound replies.
func WhatsAppWebhookReceive(ctx iris.Context) {
	body, err := ctx.GetBody()
	if err != nil {
		ctx.StatusCode(iris.StatusBadRequest)
		return
	}
	cfg := whatsapp.LoadConfig()
	if cfg.AppSecret != "" {
		sig := strings.TrimPrefix(ctx.GetHeader("X-Hub-Signature-256"), "sha256=")
		mac := hmac.New(sha256.New, []byte(cfg.AppSecret))
		mac.Write(body)
		want := hex.EncodeToString(mac.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
			log.Println("⚠️ whatsapp webhook: bad signature")
			ctx.StatusCode(iris.StatusUnauthorized)
			return
		}
	}

	var hook waWebhook
	if err := json.Unmarshal(body, &hook); err != nil {
		// Always 200 on parse problems, or Meta retries the same payload for days.
		ctx.StatusCode(iris.StatusOK)
		return
	}
	db := storage.DB
	for _, e := range hook.Entry {
		for _, ch := range e.Changes {
			for _, s := range ch.Value.Statuses {
				u := whatsapp.StatusUpdate{WAMessageID: s.ID, Status: s.Status, At: time.Now()}
				if sec, err := strconv.ParseInt(s.Timestamp, 10, 64); err == nil && sec > 0 {
					u.At = time.Unix(sec, 0)
				}
				if len(s.Errors) > 0 {
					u.ErrorCode = s.Errors[0].Code
					u.ErrorTitle = firstNonBlank(s.Errors[0].Title, s.Errors[0].Message)
					u.ErrorDetail = s.Errors[0].ErrorData.Details
				}
				whatsapp.ApplyStatus(db, u)
			}
			for _, m := range ch.Value.Messages {
				text := strings.ToLower(strings.TrimSpace(firstNonBlank(m.Text.Body, m.Button.Text, m.Button.Payload)))
				phone, ok := whatsapp.NormalizeMRPhone(m.From)
				if !ok {
					phone = m.From
				}
				switch {
				case waStopWords[text]:
					db.Clauses(clause.OnConflict{DoNothing: true}).
						Create(&models.WhatsAppOptOut{Phone: phone, Source: "reply_stop"})
				case waStartWords[text]:
					db.Where("phone = ?", phone).Delete(&models.WhatsAppOptOut{})
				}
			}
		}
	}
	ctx.StatusCode(iris.StatusOK)
}

func firstNonBlank(a ...string) string {
	for _, s := range a {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

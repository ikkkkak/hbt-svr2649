//go:build wa_integration

// End-to-end test of the campaign sender against a real Postgres and a fake
// Graph API. Run with:
//   WA_TEST_DSN="host=127.0.0.1 port=55432 user=postgres password=test dbname=postgres sslmode=disable" \
//   go test -tags wa_integration ./services/whatsapp/ -run Integration -v

package whatsapp

import (
	"apartments-clone-server/models"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestIntegrationSender(t *testing.T) {
	dsn := os.Getenv("WA_TEST_DSN")
	if dsn == "" {
		t.Skip("WA_TEST_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DROP TABLE IF EXISTS whatsapp_messages, whatsapp_campaigns, whatsapp_opt_outs")
	if err := db.AutoMigrate(&models.WhatsAppCampaign{}, &models.WhatsAppMessage{}, &models.WhatsAppOptOut{}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	hits := map[string]int{}
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		to, _ := b["to"].(string)
		mu.Lock()
		hits[to]++
		n := hits[to]
		lastBody = b
		mu.Unlock()
		switch {
		case to == "22236000001": // not on WhatsApp → permanent failure
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"(#131026) Message undeliverable","code":131026,"error_data":{"details":"Receiver incapable"}}}`)
		case to == "22236000002" && n == 1: // throttled once, then OK
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"Rate limit hit","code":130429}}`)
		default:
			fmt.Fprintf(w, `{"messages":[{"id":"wamid.%s.%d"}]}`, to, n)
		}
	}))
	defer srv.Close()
	graphBase = srv.URL + "/"
	cfg := Config{AccessToken: "x", PhoneNumberID: "123", GraphVersion: "v21.0", RatePerSec: 80}

	// ── Campaign 1: success, permanent fail, retry, opted-out ──
	camp := models.WhatsAppCampaign{
		Name: "t", TemplateName: "meskeny_property", TemplateLanguage: "ar",
		BodyParams: `["{first_name}","شقة"]`, HeaderImageURL: "https://x/y.jpg", ButtonURLParam: "ABC1234",
		Status: models.WACampaignQueued, Audience: "custom",
	}
	db.Create(&camp)
	phones := []string{"22246000000", "22236000001", "22236000002", "22222000003"}
	for i, p := range phones {
		db.Create(&models.WhatsAppMessage{CampaignID: camp.ID, Phone: p, FirstName: []string{"Ali", "", "Sara", "Omar"}[i], Status: models.WAMsgQueued})
	}
	db.Create(&models.WhatsAppOptOut{Phone: "22222000003", Source: "reply_stop"})

	for i := 0; i < 5; i++ {
		runOnce(db, cfg, time.Millisecond)
	}
	st := map[string]models.WhatsAppMessage{}
	var msgs []models.WhatsAppMessage
	db.Where("campaign_id = ?", camp.ID).Find(&msgs)
	for _, m := range msgs {
		st[m.Phone] = m
	}
	if m := st["22246000000"]; m.Status != models.WAMsgSent || m.WAMessageID == "" || m.SentAt == nil {
		t.Errorf("success msg: %+v", m)
	}
	if m := st["22236000001"]; m.Status != models.WAMsgFailed || m.ErrorCode != 131026 || m.FailedAt == nil {
		t.Errorf("permanent fail: %+v", m)
	}
	if m := st["22236000002"]; m.Status != models.WAMsgSent || m.Attempts != 2 {
		t.Errorf("retry: status=%s attempts=%d", m.Status, m.Attempts)
	}
	if m := st["22222000003"]; m.Status != models.WAMsgCancelled || hits["22222000003"] != 0 {
		t.Errorf("opt-out must never be sent: %+v hits=%d", m, hits["22222000003"])
	}
	var c models.WhatsAppCampaign
	db.First(&c, camp.ID)
	if c.Status != models.WACampaignCompleted || c.StartedAt == nil || c.CompletedAt == nil {
		t.Errorf("campaign not completed: %+v", c)
	}

	// Template payload shape.
	tpl := lastBody["template"].(map[string]any)
	comps := tpl["components"].([]any)
	if len(comps) != 3 {
		t.Errorf("want header+body+button, got %v", comps)
	}

	// ── Receipts out of order never move a message backwards ──
	wamid := st["22246000000"].WAMessageID
	ts := time.Unix(1_800_000_000, 0)
	ApplyStatus(db, StatusUpdate{WAMessageID: wamid, Status: "read", At: ts})
	ApplyStatus(db, StatusUpdate{WAMessageID: wamid, Status: "delivered", At: ts.Add(-time.Minute)})
	ApplyStatus(db, StatusUpdate{WAMessageID: wamid, Status: "sent", At: ts.Add(-2 * time.Minute)})
	ApplyStatus(db, StatusUpdate{WAMessageID: wamid, Status: "failed", At: ts, ErrorCode: 1})
	var m models.WhatsAppMessage
	db.Where("wa_message_id = ?", wamid).First(&m)
	if m.Status != models.WAMsgRead || m.DeliveredAt == nil || m.ReadAt == nil || m.ErrorCode != 0 {
		t.Errorf("receipt ordering wrong: %+v", m)
	}
	w2 := st["22236000002"].WAMessageID
	ApplyStatus(db, StatusUpdate{WAMessageID: w2, Status: "failed", At: ts, ErrorCode: 131049, ErrorTitle: "ecosystem"})
	m = models.WhatsAppMessage{}
	db.Where("wa_message_id = ?", w2).First(&m)
	if m.Status != models.WAMsgFailed || m.ErrorCode != 131049 {
		t.Errorf("async failure not recorded: %+v", m)
	}

	// ── Two senders at once never send the same message twice ──
	camp2 := models.WhatsAppCampaign{Name: "c", TemplateName: "x", TemplateLanguage: "fr", BodyParams: "[]", Status: models.WACampaignQueued}
	db.Create(&camp2)
	for i := 0; i < 60; i++ {
		db.Create(&models.WhatsAppMessage{CampaignID: camp2.ID, Phone: fmt.Sprintf("2224%07d", i), Status: models.WAMsgQueued})
	}
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				runOnce(db, cfg, time.Millisecond)
			}
		}()
	}
	wg.Wait()
	dup := 0
	for i := 0; i < 60; i++ {
		if hits[fmt.Sprintf("2224%07d", i)] != 1 {
			dup++
		}
	}
	var sent int64
	db.Model(&models.WhatsAppMessage{}).Where("campaign_id = ? AND status = ?", camp2.ID, models.WAMsgSent).Count(&sent)
	if dup != 0 || sent != 60 {
		t.Errorf("concurrency: %d numbers not sent exactly once, %d sent", dup, sent)
	}
}

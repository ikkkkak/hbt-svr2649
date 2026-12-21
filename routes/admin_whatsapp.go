package routes

import (
	"apartments-clone-server/models"
	"apartments-clone-server/services/whatsapp"
	"apartments-clone-server/storage"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kataras/iris/v12"
	"gorm.io/gorm"
)

// Admin WhatsApp campaigns: send an approved template (optionally promoting a
// rent / sale / land listing) to users' WhatsApp numbers and track it —
// sent (accepted by WhatsApp), delivered (reached the phone), read, failed.

const waListingLinkBase = "https://meskeny.com/p/"

// ── Config / templates ──────────────────────────────────────────────────────

// GET /api/admin/whatsapp/config
func AdminWhatsAppConfig(ctx iris.Context) {
	c := whatsapp.LoadConfig()
	ctx.JSON(iris.Map{
		"can_send":            c.CanSend(),
		"access_token_set":    c.AccessToken != "",
		"phone_number_id_set": c.PhoneNumberID != "",
		"waba_id_set":         c.WABAID != "",
		"app_secret_set":      c.AppSecret != "",
		"verify_token_set":    c.VerifyToken != "",
		"rate_per_sec":        c.RatePerSec,
		"graph_version":       c.GraphVersion,
		"webhook_path":        "/api/whatsapp/webhook",
	})
}

var waPlaceholderRe = regexp.MustCompile(`\{\{\s*(\d+)\s*\}\}`)

// GET /api/admin/whatsapp/templates
func AdminWhatsAppTemplates(ctx iris.Context) {
	c := whatsapp.LoadConfig()
	if !c.CanSend() {
		ctx.StatusCode(http.StatusServiceUnavailable)
		ctx.JSON(iris.Map{"error": "WhatsApp is not configured on the server"})
		return
	}
	cctx, cancel := context.WithTimeout(ctx.Request().Context(), 20*time.Second)
	defer cancel()
	list, err := c.ListTemplates(cctx)
	if err != nil {
		ctx.StatusCode(http.StatusBadGateway)
		ctx.JSON(iris.Map{"error": waSetupHint(err), "details": err.Error()})
		return
	}
	out := make([]iris.Map, 0, len(list))
	for _, t := range list {
		bodyText, headerFormat := "", ""
		bodyParams, urlButtonParam := 0, false
		buttons := []string{}
		for _, comp := range t.Components {
			switch strings.ToUpper(comp.Type) {
			case "HEADER":
				headerFormat = strings.ToUpper(comp.Format)
			case "BODY":
				bodyText = comp.Text
				for _, m := range waPlaceholderRe.FindAllStringSubmatch(comp.Text, -1) {
					if n, _ := strconv.Atoi(m[1]); n > bodyParams {
						bodyParams = n
					}
				}
			case "BUTTONS":
				for _, b := range comp.Buttons {
					buttons = append(buttons, b.Text)
					if strings.ToUpper(b.Type) == "URL" && strings.Contains(b.URL, "{{") {
						urlButtonParam = true
					}
				}
			}
		}
		out = append(out, iris.Map{
			"name": t.Name, "language": t.Language, "status": t.Status, "category": t.Category,
			"header_format": headerFormat, "body_text": bodyText, "body_params": bodyParams,
			"url_button_param": urlButtonParam, "buttons": buttons,
		})
	}
	ctx.JSON(iris.Map{"templates": out})
}

// ── Listing preview (property to promote) ───────────────────────────────────

type waListing struct {
	Kind      string `json:"kind"`
	ID        uint   `json:"id"`
	Title     string `json:"title"`
	Image     string `json:"image"`
	PriceText string `json:"price_text"`
	City      string `json:"city"`
	ShareCode string `json:"share_code"`
	URL       string `json:"url"`
}

func firstImage(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		for _, u := range arr {
			if strings.HasPrefix(u, "https://") {
				return u
			}
		}
		return ""
	}
	var objs []map[string]any
	if json.Unmarshal(raw, &objs) == nil {
		for _, o := range objs {
			for _, k := range []string{"url", "uri", "src"} {
				if u, _ := o[k].(string); strings.HasPrefix(u, "https://") {
					return u
				}
			}
		}
		return ""
	}
	for _, part := range strings.Split(s, ",") {
		if p := strings.Trim(strings.TrimSpace(part), `"[]`); strings.HasPrefix(p, "https://") {
			return p
		}
	}
	return ""
}

func formatMRU(v float64) string {
	if v <= 0 {
		return ""
	}
	n := strconv.FormatInt(int64(v+0.5), 10)
	var b strings.Builder
	for i, r := range n {
		if i > 0 && (len(n)-i)%3 == 0 {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
	}
	return b.String() + " MRU"
}

func loadWAListing(kind string, id uint) (*waListing, error) {
	l := &waListing{Kind: kind, ID: id}
	switch kind {
	case "rent":
		var p models.Property
		if err := storage.DB.Select("id, title, city, images, nightly_price").First(&p, id).Error; err != nil {
			return nil, err
		}
		l.Title, l.City, l.Image = p.Title, p.City, firstImage([]byte(p.Images))
		if pt := formatMRU(float64(p.NightlyPrice)); pt != "" {
			l.PriceText = pt
		}
	case "sale":
		var p models.PropertySale
		if err := storage.DB.Select("id, title, city, images, listing_price").First(&p, id).Error; err != nil {
			return nil, err
		}
		b, _ := json.Marshal(p.Images)
		l.Title, l.City, l.Image, l.PriceText = p.Title, p.City, firstImage(b), formatMRU(p.ListingPrice)
	case "land":
		var p models.Landmark
		if err := storage.DB.Select("id, title, images, price").First(&p, id).Error; err != nil {
			return nil, err
		}
		l.Title, l.Image, l.PriceText = p.Title, firstImage(p.Images), formatMRU(p.Price)
	default:
		return nil, fmt.Errorf("kind must be rent, sale or land")
	}
	l.ShareCode = EncodeShareCode(kind, uint32(id))
	l.URL = waListingLinkBase + l.ShareCode
	return l, nil
}

// GET /api/admin/whatsapp/listing?kind=rent|sale|land&id=
func AdminWhatsAppListing(ctx iris.Context) {
	id, _ := strconv.ParseUint(ctx.URLParam("id"), 10, 32)
	l, err := loadWAListing(ctx.URLParam("kind"), uint(id))
	if err != nil {
		ctx.StatusCode(http.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Listing not found"})
		return
	}
	ctx.JSON(l)
}

// ── Audience ────────────────────────────────────────────────────────────────

type waRecipient struct {
	Phone     string
	UserID    *uint
	FirstName string
}

type waAudienceStats struct {
	Candidates int `json:"candidates"` // numbers looked at
	Valid      int `json:"valid"`      // will be messaged
	Invalid    int `json:"invalid"`    // not 8 digits / 222 + 8 digits
	Duplicates int `json:"duplicates"`
	OptedOut   int `json:"opted_out"`
}

var waSplitRe = regexp.MustCompile(`[\n,;]+`)

func buildWARecipients(audience, custom string) ([]waRecipient, waAudienceStats, []string, error) {
	var stats waAudienceStats
	var invalidSamples []string
	type row struct {
		ID          uint
		FirstName   string
		PhoneNumber string
	}
	var rows []row
	switch audience {
	case "all", "hosts", "brokers":
		q := storage.DB.Table("users").Select("id, first_name, phone_number").
			Where("deleted_at IS NULL AND phone_number IS NOT NULL AND phone_number <> ''")
		if audience == "hosts" {
			q = q.Where("role = ? OR EXISTS (SELECT 1 FROM properties p WHERE p.host_id = users.id AND p.deleted_at IS NULL)", "host")
		} else if audience == "brokers" {
			q = q.Where("broker_status = ?", "approved")
		}
		if err := q.Order("id").Scan(&rows).Error; err != nil {
			return nil, stats, nil, err
		}
	case "custom":
		for _, part := range waSplitRe.Split(custom, -1) {
			if p := strings.TrimSpace(part); p != "" {
				rows = append(rows, row{PhoneNumber: p})
			}
		}
	default:
		return nil, stats, nil, errors.New("audience must be all, hosts, brokers or custom")
	}

	var optOuts []string
	storage.DB.Model(&models.WhatsAppOptOut{}).Pluck("phone", &optOuts)
	opted := make(map[string]bool, len(optOuts))
	for _, p := range optOuts {
		opted[p] = true
	}

	seen := map[string]bool{}
	out := make([]waRecipient, 0, len(rows))
	for _, r := range rows {
		stats.Candidates++
		phone, ok := whatsapp.NormalizeMRPhone(r.PhoneNumber)
		if !ok {
			stats.Invalid++
			if len(invalidSamples) < 20 {
				invalidSamples = append(invalidSamples, r.PhoneNumber)
			}
			continue
		}
		if seen[phone] {
			stats.Duplicates++
			continue
		}
		seen[phone] = true
		if opted[phone] {
			stats.OptedOut++
			continue
		}
		rec := waRecipient{Phone: phone, FirstName: strings.TrimSpace(r.FirstName)}
		if r.ID != 0 {
			id := r.ID
			rec.UserID = &id
		}
		out = append(out, rec)
	}
	stats.Valid = len(out)
	return out, stats, invalidSamples, nil
}

// POST /api/admin/whatsapp/audience  {audience, custom_numbers}
func AdminWhatsAppAudience(ctx iris.Context) {
	var req struct {
		Audience      string `json:"audience"`
		CustomNumbers string `json:"custom_numbers"`
	}
	_ = ctx.ReadJSON(&req)
	_, stats, invalid, err := buildWARecipients(req.Audience, req.CustomNumbers)
	if err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	ctx.JSON(iris.Map{"stats": stats, "invalid_samples": invalid})
}

// ── Campaigns ───────────────────────────────────────────────────────────────

type waCampaignRequest struct {
	Name             string   `json:"name"`
	TemplateName     string   `json:"template_name"`
	TemplateLanguage string   `json:"template_language"`
	BodyParams       []string `json:"body_params"`
	HeaderImageURL   string   `json:"header_image_url"`
	ButtonURLParam   string   `json:"button_url_param"`
	ListingKind      string   `json:"listing_kind"`
	ListingID        uint     `json:"listing_id"`
	Audience         string   `json:"audience"`
	CustomNumbers    string   `json:"custom_numbers"`
	TestPhone        string   `json:"test_phone"`
}

func (r *waCampaignRequest) validate() error {
	r.TemplateName = strings.TrimSpace(r.TemplateName)
	r.TemplateLanguage = strings.TrimSpace(r.TemplateLanguage)
	r.HeaderImageURL = strings.TrimSpace(r.HeaderImageURL)
	if r.TemplateName == "" || r.TemplateLanguage == "" {
		return errors.New("template_name and template_language are required")
	}
	if r.HeaderImageURL != "" && !strings.HasPrefix(r.HeaderImageURL, "https://") {
		return errors.New("header image must be a public https:// URL")
	}
	if r.ListingKind != "" {
		if _, err := loadWAListing(r.ListingKind, r.ListingID); err != nil {
			return errors.New("listing not found")
		}
	}
	return nil
}

func (r *waCampaignRequest) campaign(adminID uint) models.WhatsAppCampaign {
	params, _ := json.Marshal(r.BodyParams)
	if r.BodyParams == nil {
		params = []byte("[]")
	}
	return models.WhatsAppCampaign{
		CreatedByUserID:  adminID,
		Name:             strings.TrimSpace(r.Name),
		TemplateName:     r.TemplateName,
		TemplateLanguage: r.TemplateLanguage,
		BodyParams:       string(params),
		HeaderImageURL:   r.HeaderImageURL,
		ButtonURLParam:   strings.TrimSpace(r.ButtonURLParam),
		ListingKind:      r.ListingKind,
		ListingID:        r.ListingID,
		Audience:         r.Audience,
	}
}

func waAdminID(ctx iris.Context) uint {
	id, _ := ctx.Values().Get("userID").(uint)
	return id
}

// POST /api/admin/whatsapp/test — send right away to one number (errors shown immediately).
func AdminWhatsAppTest(ctx iris.Context) {
	cfg := whatsapp.LoadConfig()
	if !cfg.CanSend() {
		ctx.StatusCode(http.StatusServiceUnavailable)
		ctx.JSON(iris.Map{"error": "WhatsApp is not configured on the server"})
		return
	}
	var req waCampaignRequest
	if err := ctx.ReadJSON(&req); err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Invalid body"})
		return
	}
	if err := req.validate(); err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	phone, ok := whatsapp.NormalizeMRPhone(req.TestPhone)
	if !ok {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Phone must be 8 digits (or 222 + 8 digits), starting with 2, 3 or 4"})
		return
	}
	req.Audience = "test"
	if req.Name == "" {
		req.Name = "Test"
	}
	camp := req.campaign(waAdminID(ctx))
	cctx, cancel := context.WithTimeout(ctx.Request().Context(), 25*time.Second)
	defer cancel()
	wamid, err := cfg.SendTemplate(cctx, whatsapp.BuildTemplate(&camp, phone, ""))
	if err != nil {
		ctx.StatusCode(http.StatusBadGateway)
		var apiErr *whatsapp.APIError
		if errors.As(err, &apiErr) {
			ctx.JSON(iris.Map{"error": firstNonBlank(apiErr.Title, apiErr.Message), "code": apiErr.Code, "details": apiErr.Details})
			return
		}
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	// Keep a tracked record so delivery/read receipts for the test show up too.
	now := time.Now()
	camp.Status = models.WACampaignCompleted
	camp.TotalRecipients = 1
	camp.StartedAt, camp.CompletedAt = &now, &now
	if storage.DB.Create(&camp).Error == nil {
		storage.DB.Create(&models.WhatsAppMessage{
			CampaignID: camp.ID, Phone: phone, Status: models.WAMsgSent,
			WAMessageID: wamid, Attempts: 1, SentAt: &now,
		})
	}
	ctx.JSON(iris.Map{"ok": true, "wa_message_id": wamid, "phone": whatsapp.DisplayMRPhone(phone), "campaign_id": camp.ID})
}

// POST /api/admin/whatsapp/campaigns — create and queue a campaign.
func AdminWhatsAppCreateCampaign(ctx iris.Context) {
	var req waCampaignRequest
	if err := ctx.ReadJSON(&req); err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Invalid body"})
		return
	}
	if err := req.validate(); err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	recipients, stats, _, err := buildWARecipients(req.Audience, req.CustomNumbers)
	if err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	if len(recipients) == 0 {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "No valid recipients", "stats": stats})
		return
	}
	camp := req.campaign(waAdminID(ctx))
	if camp.Name == "" {
		camp.Name = camp.TemplateName + " — " + time.Now().Format("2006-01-02 15:04")
	}
	camp.Status = models.WACampaignQueued
	camp.TotalRecipients = len(recipients)
	camp.InvalidNumbers = stats.Invalid
	camp.SkippedOptOut = stats.OptedOut
	camp.DuplicatesSkipped = stats.Duplicates

	err = storage.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&camp).Error; err != nil {
			return err
		}
		msgs := make([]models.WhatsAppMessage, 0, len(recipients))
		for _, r := range recipients {
			msgs = append(msgs, models.WhatsAppMessage{
				CampaignID: camp.ID, UserID: r.UserID, Phone: r.Phone,
				FirstName: r.FirstName, Status: models.WAMsgQueued,
			})
		}
		return tx.CreateInBatches(&msgs, 500).Error
	})
	if err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "Failed to create campaign"})
		return
	}
	ctx.StatusCode(http.StatusCreated)
	ctx.JSON(iris.Map{"campaign": camp, "stats": stats, "sender_ready": whatsapp.LoadConfig().CanSend()})
}

type waCampaignStats struct {
	CampaignID uint `json:"-"`
	Total      int  `json:"total"`
	Pending    int  `json:"pending"`   // queued or being sent
	Sent       int  `json:"sent"`      // accepted by WhatsApp (includes delivered + read)
	Delivered  int  `json:"delivered"` // reached the phone (includes read)
	Read       int  `json:"read"`
	Failed     int  `json:"failed"`
	Cancelled  int  `json:"cancelled"`
}

func loadWACampaignStats(ids []uint) map[uint]waCampaignStats {
	out := map[uint]waCampaignStats{}
	if len(ids) == 0 {
		return out
	}
	var rows []waCampaignStats
	storage.DB.Raw(`
		SELECT campaign_id,
		  count(*) AS total,
		  count(*) FILTER (WHERE status IN ('queued','sending')) AS pending,
		  count(*) FILTER (WHERE status IN ('sent','delivered','read')) AS sent,
		  count(*) FILTER (WHERE status IN ('delivered','read')) AS delivered,
		  count(*) FILTER (WHERE status = 'read') AS read,
		  count(*) FILTER (WHERE status = 'failed') AS failed,
		  count(*) FILTER (WHERE status = 'cancelled') AS cancelled
		FROM whatsapp_messages WHERE campaign_id IN ? GROUP BY campaign_id`, ids).Scan(&rows)
	for _, r := range rows {
		out[r.CampaignID] = r
	}
	return out
}

// GET /api/admin/whatsapp/campaigns?page=&limit=
func AdminWhatsAppListCampaigns(ctx iris.Context) {
	page, _ := strconv.Atoi(ctx.URLParamDefault("page", "1"))
	limit, _ := strconv.Atoi(ctx.URLParamDefault("limit", "20"))
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	var total int64
	storage.DB.Model(&models.WhatsAppCampaign{}).Count(&total)
	var list []models.WhatsAppCampaign
	storage.DB.Order("id DESC").Offset((page - 1) * limit).Limit(limit).Find(&list)
	ids := make([]uint, len(list))
	for i, c := range list {
		ids[i] = c.ID
	}
	stats := loadWACampaignStats(ids)
	items := make([]iris.Map, 0, len(list))
	for _, c := range list {
		items = append(items, iris.Map{"campaign": c, "stats": stats[c.ID]})
	}
	ctx.JSON(iris.Map{"items": items, "total": total, "page": page, "limit": limit})
}

// GET /api/admin/whatsapp/campaigns/{id}
func AdminWhatsAppGetCampaign(ctx iris.Context) {
	id, _ := ctx.Params().GetUint("id")
	var c models.WhatsAppCampaign
	if err := storage.DB.First(&c, id).Error; err != nil {
		ctx.StatusCode(http.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Campaign not found"})
		return
	}
	type failRow struct {
		ErrorCode  int    `json:"error_code"`
		ErrorTitle string `json:"error_title"`
		Count      int    `json:"count"`
	}
	var failures []failRow
	storage.DB.Raw(`SELECT error_code, error_title, count(*) AS count FROM whatsapp_messages
	                WHERE campaign_id = ? AND status = 'failed'
	                GROUP BY error_code, error_title ORDER BY count DESC LIMIT 20`, c.ID).Scan(&failures)
	var listing *waListing
	if c.ListingKind != "" {
		listing, _ = loadWAListing(c.ListingKind, c.ListingID)
	}
	ctx.JSON(iris.Map{"campaign": c, "stats": loadWACampaignStats([]uint{c.ID})[c.ID], "failures": failures, "listing": listing})
}

// GET /api/admin/whatsapp/campaigns/{id}/messages?status=&q=&page=&limit=
func AdminWhatsAppCampaignMessages(ctx iris.Context) {
	id, _ := ctx.Params().GetUint("id")
	page, _ := strconv.Atoi(ctx.URLParamDefault("page", "1"))
	limit, _ := strconv.Atoi(ctx.URLParamDefault("limit", "50"))
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	q := storage.DB.Model(&models.WhatsAppMessage{}).Where("campaign_id = ?", id)
	switch st := ctx.URLParam("status"); st {
	case "":
	case "pending":
		q = q.Where("status IN ?", []string{models.WAMsgQueued, models.WAMsgSending})
	case "sent":
		q = q.Where("status = ?", models.WAMsgSent)
	default:
		q = q.Where("status = ?", st)
	}
	if s := strings.TrimSpace(ctx.URLParam("q")); s != "" {
		digits := regexp.MustCompile(`\D`).ReplaceAllString(s, "")
		q = q.Where("phone LIKE ? OR first_name ILIKE ?", "%"+digits+"%", "%"+s+"%")
	}
	var total int64
	q.Count(&total)
	var msgs []models.WhatsAppMessage
	q.Order("id").Offset((page - 1) * limit).Limit(limit).Find(&msgs)
	items := make([]iris.Map, 0, len(msgs))
	for _, m := range msgs {
		items = append(items, iris.Map{
			"id": m.ID, "phone": whatsapp.DisplayMRPhone(m.Phone), "first_name": m.FirstName, "user_id": m.UserID,
			"status": m.Status, "attempts": m.Attempts, "error_code": m.ErrorCode, "error_title": m.ErrorTitle,
			"error_detail": m.ErrorDetail, "sent_at": m.SentAt, "delivered_at": m.DeliveredAt,
			"read_at": m.ReadAt, "failed_at": m.FailedAt,
		})
	}
	ctx.JSON(iris.Map{"items": items, "total": total, "page": page, "limit": limit})
}

// POST /api/admin/whatsapp/campaigns/{id}/cancel — stop sending what is still queued.
func AdminWhatsAppCancelCampaign(ctx iris.Context) {
	id, _ := ctx.Params().GetUint("id")
	res := storage.DB.Model(&models.WhatsAppCampaign{}).
		Where("id = ? AND status IN ?", id, []string{models.WACampaignQueued, models.WACampaignSending}).
		Updates(map[string]any{"status": models.WACampaignCancelled, "completed_at": time.Now()})
	if res.RowsAffected == 0 {
		ctx.StatusCode(http.StatusConflict)
		ctx.JSON(iris.Map{"error": "Campaign is not running"})
		return
	}
	n := storage.DB.Model(&models.WhatsAppMessage{}).
		Where("campaign_id = ? AND status = ?", id, models.WAMsgQueued).
		Update("status", models.WAMsgCancelled).RowsAffected
	ctx.JSON(iris.Map{"ok": true, "cancelled_messages": n})
}

// Failures that will fail again: not on WhatsApp, the user stopped marketing,
// or the template itself is wrong (fix it and create a new campaign instead).
var waPermanentErrors = []int{131026, 131050, 132000, 132001, 132005, 132007, 132012, 132015, 132016}

// POST /api/admin/whatsapp/campaigns/{id}/retry — requeue failed messages worth retrying.
func AdminWhatsAppRetryCampaign(ctx iris.Context) {
	id, _ := ctx.Params().GetUint("id")
	var c models.WhatsAppCampaign
	if err := storage.DB.First(&c, id).Error; err != nil {
		ctx.StatusCode(http.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Campaign not found"})
		return
	}
	if c.Audience == "test" {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Send a new test instead"})
		return
	}
	n := storage.DB.Model(&models.WhatsAppMessage{}).
		Where("campaign_id = ? AND status = ? AND error_code NOT IN ?", id, models.WAMsgFailed, waPermanentErrors).
		Where("phone NOT IN (SELECT phone FROM whatsapp_opt_outs)").
		Updates(map[string]any{"status": models.WAMsgQueued, "attempts": 0, "failed_at": nil}).RowsAffected
	if n > 0 {
		storage.DB.Model(&models.WhatsAppCampaign{}).Where("id = ?", id).
			Updates(map[string]any{"status": models.WACampaignSending, "completed_at": nil})
	}
	ctx.JSON(iris.Map{"ok": true, "requeued": n})
}

// GET /api/admin/whatsapp/listings?kind=rent|sale|land&q=&limit=
// Newest listings for the campaign picker (photo + title + price), searchable
// by title, address or ID.
func AdminWhatsAppListings(ctx iris.Context) {
	kind := ctx.URLParam("kind")
	q := strings.TrimSpace(ctx.URLParam("q"))
	limit, _ := strconv.Atoi(ctx.URLParamDefault("limit", "40"))
	if limit < 1 || limit > 100 {
		limit = 40
	}
	type item struct {
		waListing
		Status string `json:"status"`
	}
	out := []item{}
	search := func(db *gorm.DB, cols ...string) *gorm.DB {
		if q == "" {
			return db
		}
		like := "%" + q + "%"
		conds := make([]string, 0, len(cols)+1)
		args := make([]any, 0, len(cols)+1)
		for _, c := range cols {
			conds = append(conds, c+" ILIKE ?")
			args = append(args, like)
		}
		if id, err := strconv.ParseUint(q, 10, 32); err == nil {
			conds = append(conds, "id = ?")
			args = append(args, id)
		}
		return db.Where("("+strings.Join(conds, " OR ")+")", args...)
	}
	add := func(id uint, title, city string, images []byte, price float64, status string) {
		l := waListing{Kind: kind, ID: id, Title: title, City: city, Image: firstImage(images), PriceText: formatMRU(price)}
		l.ShareCode = EncodeShareCode(kind, uint32(id))
		l.URL = waListingLinkBase + l.ShareCode
		out = append(out, item{waListing: l, Status: status})
	}
	var err error
	switch kind {
	case "rent":
		var rows []models.Property
		err = search(storage.DB.Model(&models.Property{}), "title", "address_line1").
			Select("id, title, city, images, nightly_price, is_active").
			Order("id DESC").Limit(limit).Find(&rows).Error
		for _, p := range rows {
			st := "active"
			if p.IsActive != nil && !*p.IsActive {
				st = "inactive"
			}
			add(p.ID, p.Title, p.City, []byte(p.Images), float64(p.NightlyPrice), st)
		}
	case "sale":
		var rows []models.PropertySale
		err = search(storage.DB.Model(&models.PropertySale{}), "title", "address").
			Select("id, title, city, images, listing_price, status").
			Order("id DESC").Limit(limit).Find(&rows).Error
		for _, p := range rows {
			b, _ := json.Marshal(p.Images)
			add(p.ID, p.Title, p.City, b, p.ListingPrice, p.Status)
		}
	case "land":
		var rows []models.Landmark
		err = search(storage.DB.Model(&models.Landmark{}), "title").
			Select("id, title, images, price, status").
			Order("id DESC").Limit(limit).Find(&rows).Error
		for _, p := range rows {
			add(p.ID, p.Title, "", p.Images, p.Price, p.Status)
		}
	default:
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "kind must be rent, sale or land"})
		return
	}
	if err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "Failed to load listings"})
		return
	}
	ctx.JSON(iris.Map{"items": out})
}

// waSetupHint turns Meta's setup errors into a fix the admin can act on.
func waSetupHint(err error) string {
	var e *whatsapp.APIError
	if !errors.As(err, &e) {
		return err.Error()
	}
	switch {
	case e.Code == 190:
		return "WHATSAPP_ACCESS_TOKEN is invalid or expired — create a permanent System User token in Meta Business Settings and update Dokploy"
	case e.Code == 100 && (e.Subcode == 33 || strings.Contains(e.Message, "does not exist")):
		return "WHATSAPP_WABA_ID is wrong, or the token's System User is not assigned to this WhatsApp account — use the WhatsApp Business Account ID (not the app ID or phone number ID)"
	case e.Code == 10 || e.Code == 200 || (e.Code >= 200 && e.Code < 300):
		return "The access token is missing the whatsapp_business_management / whatsapp_business_messaging permissions — regenerate the System User token with both"
	case e.HTTPStatus == 0:
		return "Server could not reach graph.facebook.com: " + e.Details
	}
	return fmt.Sprintf("Meta error %d: %s", e.Code, firstNonBlank(e.Title, e.Message))
}

// waDirectHint explains the errors a direct (non-template) send usually hits.
func waDirectHint(e *whatsapp.APIError) string {
	switch e.Code {
	case 131047:
		return "This number hasn't messaged your WhatsApp number in the last 24 hours. WhatsApp only allows a normal message inside that window — ask them to send you any message first, or send a campaign with an approved template."
	case 131030:
		return "This number is not in the test number's allowed list — add it in Meta → WhatsApp → API Setup → To → Manage phone number list."
	case 131026:
		return "This number is not on WhatsApp or can't receive messages."
	case 131053:
		return "WhatsApp couldn't download the property photo."
	}
	return firstNonBlank(e.Title, e.Message)
}

// POST /api/admin/whatsapp/send-listing {kind, id, phone, note}
// Sends one property (photo + title + price + link) to one number right now.
func AdminWhatsAppSendListing(ctx iris.Context) {
	cfg := whatsapp.LoadConfig()
	if !cfg.CanSend() {
		ctx.StatusCode(http.StatusServiceUnavailable)
		ctx.JSON(iris.Map{"error": "WhatsApp is not configured on the server"})
		return
	}
	var req struct {
		Kind  string `json:"kind"`
		ID    uint   `json:"id"`
		Phone string `json:"phone"`
		Note  string `json:"note"`
	}
	if err := ctx.ReadJSON(&req); err != nil {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Invalid body"})
		return
	}
	phone, ok := whatsapp.NormalizeMRPhone(req.Phone)
	if !ok {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Phone must be 8 digits (or 222 + 8 digits), starting with 2, 3 or 4"})
		return
	}
	l, err := loadWAListing(req.Kind, req.ID)
	if err != nil {
		ctx.StatusCode(http.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Listing not found"})
		return
	}

	var b strings.Builder
	if note := strings.TrimSpace(req.Note); note != "" {
		b.WriteString(note + "\n\n")
	}
	b.WriteString("🏠 *" + strings.TrimSpace(l.Title) + "*")
	if l.PriceText != "" {
		b.WriteString("\n💰 " + l.PriceText)
	}
	if l.City != "" {
		b.WriteString("\n📍 " + l.City)
	}
	b.WriteString("\n\n👉 " + l.URL)
	text := b.String()

	cctx, cancel := context.WithTimeout(ctx.Request().Context(), 25*time.Second)
	defer cancel()
	wamid, err := cfg.SendListingMessage(cctx, phone, l.Image, text)
	if err != nil {
		ctx.StatusCode(http.StatusBadGateway)
		var apiErr *whatsapp.APIError
		if errors.As(err, &apiErr) {
			ctx.JSON(iris.Map{"error": waDirectHint(apiErr), "code": apiErr.Code})
			return
		}
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}

	// Tracked like a one-recipient campaign so delivered/read show up.
	now := time.Now()
	camp := models.WhatsAppCampaign{
		CreatedByUserID: waAdminID(ctx),
		Name:            "Direct: " + l.Title,
		TemplateName:    "(direct message)",
		BodyParams:      "[]",
		HeaderImageURL:  l.Image,
		ListingKind:     l.Kind,
		ListingID:       l.ID,
		Audience:        "direct",
		Status:          models.WACampaignCompleted,
		TotalRecipients: 1,
		StartedAt:       &now,
		CompletedAt:     &now,
	}
	if len(camp.Name) > 160 {
		camp.Name = camp.Name[:160]
	}
	if storage.DB.Create(&camp).Error == nil {
		storage.DB.Create(&models.WhatsAppMessage{
			CampaignID: camp.ID, Phone: phone, Status: models.WAMsgSent,
			WAMessageID: wamid, Attempts: 1, SentAt: &now,
		})
	}
	ctx.JSON(iris.Map{"ok": true, "wa_message_id": wamid, "phone": whatsapp.DisplayMRPhone(phone), "campaign_id": camp.ID})
}

package routes

import (
	"apartments-clone-server/models"
	"apartments-clone-server/storage"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/kataras/iris/v12"
)

// Listing detail-screen views ("listing_open" interactions) for rent, sale
// and land listings.
//
//   POST /api/listing-views             (optional auth) — the app registers a view
//   GET  /api/admin/listing-views       (admin)         — unique devices per day
//
// A "unique view" is one device (or, without a device id, one user) per UTC day.

const (
	listingViewDedupeWindow = 10 * time.Minute
	listingViewsMaxIDs      = 200
	listingViewsMaxDays     = 90
	listingViewsDefaultDays = 14
)

type listingViewInput struct {
	Kind     string `json:"kind"` // rent | sale | land
	ID       uint   `json:"id"`
	DeviceID string `json:"deviceId"`
}

func listingEntityType(kind string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "rent", "property":
		return models.EntityProperty, true
	case "sale", "property_sale":
		return models.EntityPropertySale, true
	case "land", "landmark":
		return models.EntityLandmark, true
	}
	return "", false
}

// listingOwnerIDs returns (exists, owner user ids) for the listing.
func listingOwnerIDs(entityType string, id uint) (bool, []uint) {
	owners := []uint{}
	switch entityType {
	case models.EntityProperty:
		var p models.Property
		if err := storage.DB.Select("id", "host_id").First(&p, id).Error; err != nil {
			return false, nil
		}
		if p.HostID > 0 {
			owners = append(owners, p.HostID)
		}
	case models.EntityPropertySale:
		var p models.PropertySale
		if err := storage.DB.Preload("Organization").Select("id", "owner_id", "organization_id").First(&p, id).Error; err != nil {
			return false, nil
		}
		if p.OwnerID != nil && *p.OwnerID > 0 {
			owners = append(owners, *p.OwnerID)
		}
		if p.Organization != nil && p.Organization.OwnerID > 0 {
			owners = append(owners, p.Organization.OwnerID)
		}
	case models.EntityLandmark:
		var l models.Landmark
		if err := storage.DB.Preload("Organization").Select("id", "owner_id", "organization_id").First(&l, id).Error; err != nil {
			return false, nil
		}
		if l.OwnerID != nil && *l.OwnerID > 0 {
			owners = append(owners, *l.OwnerID)
		}
		if l.Organization != nil && l.Organization.OwnerID > 0 {
			owners = append(owners, l.Organization.OwnerID)
		}
	default:
		return false, nil
	}
	return true, owners
}

// TrackListingView — POST /api/listing-views {kind, id, deviceId?}
// Device id may also come from the X-Device-ID header (sent by the app's api client).
func TrackListingView(ctx iris.Context) {
	var in listingViewInput
	if err := ctx.ReadJSON(&in); err != nil {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "invalid body"})
		return
	}
	entityType, ok := listingEntityType(in.Kind)
	if !ok || in.ID == 0 {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "kind must be rent|sale|land and id > 0"})
		return
	}

	deviceID := strings.TrimSpace(in.DeviceID)
	if deviceID == "" {
		deviceID = strings.TrimSpace(ctx.GetHeader("X-Device-ID"))
	}
	if len(deviceID) > 255 {
		deviceID = deviceID[:255]
	}
	var userID uint
	if uid, ok := ctx.Values().Get("userID").(uint); ok {
		userID = uid
	}
	if userID == 0 && deviceID == "" {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "deviceId required"})
		return
	}

	exists, owners := listingOwnerIDs(entityType, in.ID)
	if !exists {
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "listing not found"})
		return
	}
	// Owners looking at their own listing are not views.
	if userID > 0 {
		for _, o := range owners {
			if o == userID {
				ctx.JSON(iris.Map{"recorded": false, "reason": "owner"})
				return
			}
		}
	}

	// Same actor re-opening within a few minutes (back/forward) = one view.
	dup := storage.DB.Model(&models.Interaction{}).
		Where("event_type = ? AND entity_type = ? AND entity_id = ? AND created_at >= ?",
			models.EventListingOpen, entityType, in.ID, time.Now().Add(-listingViewDedupeWindow))
	switch {
	case deviceID != "" && userID > 0:
		dup = dup.Where("(device_id = ? OR user_id = ?)", deviceID, userID)
	case deviceID != "":
		dup = dup.Where("device_id = ?", deviceID)
	default:
		dup = dup.Where("user_id = ?", userID)
	}
	var recent int64
	if err := dup.Limit(1).Count(&recent).Error; err == nil && recent > 0 {
		ctx.JSON(iris.Map{"recorded": false, "reason": "duplicate"})
		return
	}

	rec := models.Interaction{
		EntityType: entityType,
		EntityID:   in.ID,
		EventType:  models.EventListingOpen,
		Weight:     1,
	}
	id := in.ID
	switch entityType {
	case models.EntityProperty:
		rec.PropertyID = &id
	case models.EntityPropertySale:
		rec.PropertySaleID = &id
	}
	if userID > 0 {
		rec.UserID = &userID
	}
	if deviceID != "" {
		rec.DeviceID = &deviceID
	}
	if err := storage.DB.Create(&rec).Error; err != nil {
		log.Printf("⚠️ TrackListingView: %v", err)
		ctx.StatusCode(iris.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "could not record view"})
		return
	}
	ctx.JSON(iris.Map{"recorded": true})
}

// AdminListingViews — GET /api/admin/listing-views?kind=sale&ids=1,2,3&days=14
//
// Response:
//   { "kind": "sale", "days": ["2026-12-07", …],
//     "series": { "1": { "unique": [0,3,…], "opens": [0,4,…], "total_unique": 9 } } }
// "unique" = distinct devices that opened the listing that UTC day.
// "total_unique" = distinct devices over the whole window.
func AdminListingViews(ctx iris.Context) {
	entityType, ok := listingEntityType(ctx.URLParamDefault("kind", ""))
	if !ok {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "kind must be rent|sale|land"})
		return
	}
	days := ctx.URLParamIntDefault("days", listingViewsDefaultDays)
	if days < 1 {
		days = 1
	}
	if days > listingViewsMaxDays {
		days = listingViewsMaxDays
	}

	ids := []uint{}
	seen := map[uint]bool{}
	for _, part := range strings.Split(ctx.URLParamDefault("ids", ""), ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil || n == 0 || seen[uint(n)] {
			continue
		}
		seen[uint(n)] = true
		ids = append(ids, uint(n))
		if len(ids) >= listingViewsMaxIDs {
			break
		}
	}

	labels := buildStudioDayLabels(days)
	series := iris.Map{}
	for _, id := range ids {
		series[itoaU(id)] = iris.Map{
			"unique":       make([]int64, days),
			"opens":        make([]int64, days),
			"total_unique": int64(0),
		}
	}
	if len(ids) == 0 {
		ctx.JSON(iris.Map{"kind": ctx.URLParamDefault("kind", ""), "days": labels, "series": series})
		return
	}

	since, _ := time.Parse("2006-01-02", labels[0])
	const actor = `COALESCE(NULLIF(device_id, ''), 'user:' || user_id::text)`
	const dayExpr = `(created_at AT TIME ZONE 'UTC')::date`

	type dayRow struct {
		Day      time.Time
		EntityID uint
		Opens    int64
		Uniq     int64
	}
	var rows []dayRow
	err := storage.DB.Model(&models.Interaction{}).
		Select(dayExpr+" AS day, entity_id, COUNT(*) AS opens, COUNT(DISTINCT "+actor+") AS uniq").
		Where("event_type = ? AND entity_type = ? AND entity_id IN ? AND created_at >= ?",
			models.EventListingOpen, entityType, ids, since).
		Group(dayExpr + ", entity_id").
		Scan(&rows).Error
	if err != nil {
		log.Printf("⚠️ AdminListingViews daily: %v", err)
		ctx.StatusCode(iris.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "could not load views"})
		return
	}

	dayIndex := map[string]int{}
	for i, d := range labels {
		dayIndex[d] = i
	}
	for _, r := range rows {
		s, ok := series[itoaU(r.EntityID)].(iris.Map)
		if !ok {
			continue
		}
		i, ok := dayIndex[r.Day.Format("2006-01-02")]
		if !ok {
			continue
		}
		s["unique"].([]int64)[i] = r.Uniq
		s["opens"].([]int64)[i] = r.Opens
	}

	type totalRow struct {
		EntityID uint
		Uniq     int64
	}
	var totals []totalRow
	if err := storage.DB.Model(&models.Interaction{}).
		Select("entity_id, COUNT(DISTINCT "+actor+") AS uniq").
		Where("event_type = ? AND entity_type = ? AND entity_id IN ? AND created_at >= ?",
			models.EventListingOpen, entityType, ids, since).
		Group("entity_id").
		Scan(&totals).Error; err == nil {
		for _, r := range totals {
			if s, ok := series[itoaU(r.EntityID)].(iris.Map); ok {
				s["total_unique"] = r.Uniq
			}
		}
	}

	ctx.JSON(iris.Map{"kind": ctx.URLParamDefault("kind", ""), "days": labels, "series": series})
}

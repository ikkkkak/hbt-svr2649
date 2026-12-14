package routes

import (
	"net/http"
	"strconv"
	"strings"

	"apartments-clone-server/storage"

	"github.com/kataras/iris/v12"
	"gorm.io/gorm"
)

// GET /api/habitat/sectors/{sectorId}/plots/by-number/{plotNumber}
//
// Plot numbers are NOT unique within a sector: the same number exists once per
// Ilot block (plot "90" lives in ~30 blocks of ANCIEN_AEROPORT). The older
// lookup_in_sector endpoint returns a single plot, so it silently picks one and
// hides the rest. This returns the FULL ARRAY of matches, each carrying its
// sub-sector (id + code + name) so the UI can disambiguate — "90 · 70_NC",
// "90 · 63_NC" — and never shows a bare, ambiguous plot number.
//
// Lightweight: centroid + area + for-sale flag only, no geometry. Zooming to a
// result needs just the centroid; the app loads full geometry by plot id
// (GET /api/habitat/plots/{plotId}) when the user taps a specific match.
func GetHabitatPlotsBySectorAndNumber(ctx iris.Context) {
	sectorID, err := strconv.ParseUint(ctx.Params().Get("sectorId"), 10, 32)
	if err != nil || sectorID == 0 {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "invalid sector id"})
		return
	}
	plotNumber := strings.TrimSpace(ctx.Params().Get("plotNumber"))
	if plotNumber == "" {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "plot_number is required"})
		return
	}
	norm := normalizePlotNumber(plotNumber)
	// Bind queries to the request context so a client timeout cancels them and
	// frees the DB connection instead of leaving it running under load.
	reqDB := storage.DB.WithContext(ctx.Request().Context())

	type match struct {
		ID            uint     `json:"id"`
		PlotNumber    string   `json:"plot_number"`
		SubSectorID   *uint    `json:"sub_sector_id"`
		SubSectorCode string   `json:"sub_sector_code"`
		SubSectorName string   `json:"sub_sector_name"`
		AreaM2        *float64 `json:"area_m2"`
		AreaRounded   *int     `json:"area_rounded"`
		CentroidLat   *float64 `json:"centroid_lat"`
		CentroidLng   *float64 `json:"centroid_lng"`
		IsForSale     bool     `json:"is_for_sale"`
	}

	// base query without the plot_number predicate. The for-sale subquery is
	// index-only via idx_landmarks_for_sale_plot, and because the plot_number
	// filter below is applied FIRST as a raw equality (index seek → the handful
	// of matching rows), the join only touches those rows — not a full scan.
	base := func() *gorm.DB {
		return reqDB.
			Table("habitat_plots AS p").
			Select(`p.id,
				p.plot_number,
				p.sub_sector_id,
				COALESCE(p.sub_sector_code, '') AS sub_sector_code,
				COALESCE(ss.name, '') AS sub_sector_name,
				p.area_m2,
				p.area_rounded,
				p.centroid_lat,
				p.centroid_lng,
				CASE WHEN lm.habitat_plot_id IS NULL THEN FALSE ELSE TRUE END AS is_for_sale`).
			Joins("LEFT JOIN habitat_sub_sectors ss ON ss.id = p.sub_sector_id").
			Joins(`LEFT JOIN (
				SELECT DISTINCT habitat_plot_id FROM landmarks
				WHERE habitat_plot_id IS NOT NULL
				  AND is_verified = TRUE AND is_published = TRUE AND status = 'verified'
			) lm ON lm.habitat_plot_id = p.id`).
			Where("p.sector_id = ?", uint(sectorID)).
			Where("p.deleted_at IS NULL").
			Order("p.sub_sector_code ASC NULLS LAST, p.id ASC")
	}

	var rows []match
	// 1) RAW equality — served by the (sector_id, …, plot_number) index.
	if err := base().Where("p.plot_number = ?", plotNumber).Scan(&rows).Error; err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "Failed to look up plots"})
		return
	}
	// 2) Normalized fallback (case / stray spaces) only when raw found nothing.
	if len(rows) == 0 {
		if err := base().
			Where("LOWER(REPLACE(TRIM(p.plot_number), ' ', '')) = ?", norm).
			Scan(&rows).Error; err != nil {
			ctx.StatusCode(http.StatusInternalServerError)
			ctx.JSON(iris.Map{"error": "Failed to look up plots"})
			return
		}
	}

	ctx.JSON(iris.Map{
		"success":     true,
		"sector_id":   sectorID,
		"plot_number": plotNumber,
		"count":       len(rows),
		"data":        rows,
	})
}

package routes

import (
	"net/http"
	"strconv"
	"strings"

	"apartments-clone-server/models"
	"apartments-clone-server/storage"

	"github.com/kataras/iris/v12"
	"gorm.io/gorm"
)

// Ancien Aéroport (and a few other quartiers) carry an "Ilot" (city-block)
// subdivision that the cadastre import never materialised into
// habitat_sub_sectors — the block code lives only on each plot's il_value
// (e.g. "62NC", "64_NC"), so the Zone→Quartier→(block)→plot drill-down had no
// blocks to show. These helpers rebuild the sub-sector tier straight from the
// plots: distinct block code → one HabitatSubSector, every matching plot linked,
// plot_count recomputed. Idempotent — safe to re-run after new plots land.
//
// A block code is any il_value that contains a letter ("62NC"); a plain numeric
// il_value ("1.5") is a front-height measurement on a NON-subdivided sector and
// is left alone. The block *name* is the leading number of the code ("62NC" and
// "62_NC" both become block "62"), which is what residents actually ask for.

// blockKeyExpr is the SQL that turns a block-coded il_value into its canonical
// block name: the leading digits, or the raw code when it has no leading digits.
const blockKeyExpr = `COALESCE(NULLIF(substring(il_value from '^[0-9]+'), ''), il_value)`

// habitatSubSectorNaturalOrderSQL orders blocks 1,2,…,10,…,89 (numeric), not
// lexicographically ("1","10","11","2"). Falls back to plain name for codes
// that aren't purely numeric.
const habitatSubSectorNaturalOrderSQL = `
	CASE WHEN name ~ '^[0-9]+$' THEN name::bigint END ASC NULLS LAST,
	name ASC
`

// backfillHabitatSubSectorsForSector materialises the block tier for one sector.
// Returns how many blocks exist afterwards and how many plots it (re)linked.
func backfillHabitatSubSectorsForSector(db *gorm.DB, sectorID uint) (blocks int, plotsLinked int64, err error) {
	// 1. Distinct block codes among this sector's block-coded plots.
	type blockRow struct {
		BlockKey string
		Code     string
		Cnt      int64
	}
	var rows []blockRow
	if err = db.Raw(`
		SELECT `+blockKeyExpr+` AS block_key,
		       MIN(il_value) AS code,
		       COUNT(*) AS cnt
		FROM habitat_plots
		WHERE sector_id = ? AND deleted_at IS NULL
		  AND il_value IS NOT NULL AND il_value <> ''
		  AND il_value ~ '[A-Za-z]'
		GROUP BY block_key
	`, sectorID).Scan(&rows).Error; err != nil {
		return
	}

	// 2. Upsert a sub-sector per block (FirstOrCreate = no ON CONFLICT / unique
	//    index dependency; production disabled several habitat constraints).
	for _, r := range rows {
		ss := models.HabitatSubSector{SectorID: sectorID, Name: r.BlockKey}
		if e := db.Where("sector_id = ? AND name = ?", sectorID, r.BlockKey).
			Assign(models.HabitatSubSector{Code: r.Code}).
			FirstOrCreate(&ss).Error; e != nil {
			err = e
			return
		}
		blocks++
	}

	// 3. Link every block-coded plot to its sub-sector (set-based, fast).
	res := db.Exec(`
		UPDATE habitat_plots p
		SET sub_sector_id = ss.id, sub_sector_code = ss.name
		FROM habitat_sub_sectors ss
		WHERE ss.sector_id = ? AND p.sector_id = ?
		  AND p.deleted_at IS NULL
		  AND p.il_value ~ '[A-Za-z]'
		  AND `+strings.Replace(blockKeyExpr, "il_value", "p.il_value", 1)+` = ss.name
		  AND p.sub_sector_id IS DISTINCT FROM ss.id
	`, sectorID, sectorID)
	if res.Error != nil {
		err = res.Error
		return
	}
	plotsLinked = res.RowsAffected

	// 4. Recompute plot_count from the actual links so the read endpoints
	//    (which filter plot_count > 0) show exactly the populated blocks.
	if e := db.Exec(`
		UPDATE habitat_sub_sectors ss
		SET plot_count = (
			SELECT COUNT(*) FROM habitat_plots p
			WHERE p.sub_sector_id = ss.id AND p.deleted_at IS NULL
		), updated_at = NOW()
		WHERE ss.sector_id = ?
	`, sectorID).Error; e != nil {
		err = e
		return
	}
	return
}

// BackfillAllHabitatSubSectors materialises the block tier for every sector that
// has block-coded plots. Safe to call on boot and on a timer — idempotent, and
// a no-op once everything is linked. This is what makes Ancien Aéroport's blocks
// appear after a deploy without anyone hitting the admin endpoint.
func BackfillAllHabitatSubSectors() {
	if storage.DB == nil {
		return
	}
	var sectorIDs []uint
	if err := storage.DB.Raw(`
		SELECT DISTINCT sector_id FROM habitat_plots
		WHERE deleted_at IS NULL AND il_value ~ '[A-Za-z]'
	`).Scan(&sectorIDs).Error; err != nil {
		return
	}
	for _, sid := range sectorIDs {
		_, _, _ = backfillHabitatSubSectorsForSector(storage.DB, sid)
	}
}

// POST /api/habitat/admin/backfill-sub-sectors
// Optional ?sector_id=777 backfills one sector; omitted = every sector that has
// block-coded plots. Idempotent.
func AdminHabitatBackfillSubSectors(ctx iris.Context) {
	if raw := strings.TrimSpace(ctx.URLParam("sector_id")); raw != "" {
		sid, perr := strconv.ParseUint(raw, 10, 32)
		if perr != nil || sid == 0 {
			ctx.StatusCode(http.StatusBadRequest)
			ctx.JSON(iris.Map{"error": "invalid sector_id"})
			return
		}
		blocks, linked, err := backfillHabitatSubSectorsForSector(storage.DB, uint(sid))
		if err != nil {
			ctx.StatusCode(http.StatusInternalServerError)
			ctx.JSON(iris.Map{"error": err.Error()})
			return
		}
		ctx.JSON(iris.Map{"success": true, "sector_id": sid, "blocks": blocks, "plots_linked": linked})
		return
	}

	var sectorIDs []uint
	if err := storage.DB.Raw(`
		SELECT DISTINCT sector_id FROM habitat_plots
		WHERE deleted_at IS NULL AND il_value ~ '[A-Za-z]'
	`).Scan(&sectorIDs).Error; err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}

	totalBlocks := 0
	var totalLinked int64
	per := make([]iris.Map, 0, len(sectorIDs))
	for _, sid := range sectorIDs {
		b, l, err := backfillHabitatSubSectorsForSector(storage.DB, sid)
		row := iris.Map{"sector_id": sid, "blocks": b, "plots_linked": l}
		if err != nil {
			row["error"] = err.Error()
		} else {
			totalBlocks += b
			totalLinked += l
		}
		per = append(per, row)
	}
	ctx.JSON(iris.Map{
		"success":       true,
		"sectors":       len(sectorIDs),
		"total_blocks":  totalBlocks,
		"total_plots":   totalLinked,
		"per_sector":    per,
	})
}

// GET /api/habitat/sectors/{sectorId}/ilots
// Lightweight diagnostic: the distinct block codes a sector's plots carry, with
// counts — no geometry, so it's cheap to call. Use it to confirm which blocks
// exist before/after a backfill.
func GetHabitatSectorIlots(ctx iris.Context) {
	sectorID, err := strconv.ParseUint(ctx.Params().Get("sectorId"), 10, 32)
	if err != nil || sectorID == 0 {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "invalid sector id"})
		return
	}
	type ilot struct {
		Block string `json:"block"`
		Code  string `json:"code"`
		Plots int64  `json:"plots"`
	}
	var rows []ilot
	if err := storage.DB.Raw(`
		SELECT `+blockKeyExpr+` AS block,
		       MIN(il_value) AS code,
		       COUNT(*) AS plots
		FROM habitat_plots
		WHERE sector_id = ? AND deleted_at IS NULL
		  AND il_value IS NOT NULL AND il_value <> ''
		  AND il_value ~ '[A-Za-z]'
		GROUP BY block
		ORDER BY CASE WHEN `+blockKeyExpr+` ~ '^[0-9]+$' THEN (`+blockKeyExpr+`)::bigint END ASC NULLS LAST, block ASC
	`, sectorID).Scan(&rows).Error; err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": err.Error()})
		return
	}
	ctx.JSON(iris.Map{"success": true, "sector_id": sectorID, "ilot_count": len(rows), "ilots": rows})
}

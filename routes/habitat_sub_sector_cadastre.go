package routes

import (
	"net/http"
	"strconv"

	"apartments-clone-server/models"
	"apartments-clone-server/storage"

	"github.com/kataras/iris/v12"
	"gorm.io/datatypes"
)

// habitatSubSectorCadastreRow is one plot's outline for a sub-sector cadastre:
// only what the map needs to draw it. The full plot payload repeats the plan,
// sector (with its bounds) and sub-sector on every row — ~30 MB for one ilot —
// so the cadastre view uses this compact shape instead (about 1.3 MB for an 869-plot ilot).
type habitatSubSectorCadastreRow struct {
	ID          uint           `json:"id"`
	PlotNumber  string         `json:"plot_number"`
	IsForSale   bool           `json:"is_for_sale"`
	GeomGeoJSON datatypes.JSON `json:"geom_geojson"`
}

// GET /api/habitat/sub-sectors/{subSectorId}/cadastre
// The whole cadastre (parcel outlines) of one sub-sector, compact. Plots with
// no geometry are skipped; the request is bound to the HTTP context so a client
// timeout cancels the query and frees the connection.
func GetHabitatSubSectorCadastre(ctx iris.Context) {
	subSectorID, err := strconv.ParseUint(ctx.Params().Get("subSectorId"), 10, 32)
	if err != nil || subSectorID == 0 {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "invalid sub-sector id"})
		return
	}

	db := storage.DB.WithContext(ctx.Request().Context())
	var rows []habitatSubSectorCadastreRow
	if err := db.Model(&models.HabitatPlot{}).
		Select("habitat_plots.id, habitat_plots.plot_number, habitat_plots.geom_geojson, "+habitatForSaleSelectExpr()).
		Joins(habitatForSaleJoinSQL).
		Where("habitat_plots.sub_sector_id = ? AND habitat_plots.geom_geojson IS NOT NULL", uint(subSectorID)).
		Order("habitat_plots.id").
		Scan(&rows).Error; err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "Failed to fetch sub-sector cadastre"})
		return
	}

	ctx.JSON(iris.Map{
		"success": true,
		"data":    rows,
		"meta":    iris.Map{"count": len(rows)},
	})
}

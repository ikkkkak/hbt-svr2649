package routes

import "gorm.io/gorm"

// deleteSaleSideTables removes rows in secondary tables that reference a
// property sale, so the hard delete of the sale itself never fails on a foreign
// key (guide_comments has a real FK to property_sales). Each table is checked
// first: a missing table would abort the surrounding Postgres transaction.
func deleteSaleSideTables(tx *gorm.DB, saleID uint) error {
	has := func(table string) bool { return tx.Migrator().HasTable(table) }

	// Guide comments: the sale's comments plus every reply below them, their
	// delivery rows first (guide_notifications.comment_id), then the comments
	// with parent links cleared (self-referencing parent_id).
	if has("guide_comments") {
		var ids []uint
		if err := tx.Raw(`
			WITH RECURSIVE t AS (
				SELECT id FROM guide_comments WHERE property_sale_id = ?
				UNION
				SELECT c.id FROM guide_comments c JOIN t ON c.parent_id = t.id
			)
			SELECT id FROM t`, saleID).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) > 0 {
			if has("guide_notifications") {
				if err := tx.Exec("DELETE FROM guide_notifications WHERE comment_id IN ?", ids).Error; err != nil {
					return err
				}
			}
			if err := tx.Exec("UPDATE guide_comments SET parent_id = NULL WHERE id IN ?", ids).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM guide_comments WHERE id IN ?", ids).Error; err != nil {
				return err
			}
		}
	}

	for _, table := range []string{
		"guide_host_preferences",
		"gold_property_stats",
		"whatsapp_share_usage_events",
		"discovery_engagement_logs",
		"notification_candidates",
	} {
		if !has(table) {
			continue
		}
		if err := tx.Exec("DELETE FROM "+table+" WHERE property_sale_id = ?", saleID).Error; err != nil {
			return err
		}
	}
	return nil
}

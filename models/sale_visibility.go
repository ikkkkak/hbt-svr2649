package models

// SaleInVideoFeedSQL is the single rule for whether a property sale's videos may
// appear in any public video feed (sale video feed, bootstrap feed, mixed video
// feed, unseen videos, recommendations).
//
//   - published: status 'published', the is_published flag, or a legacy NULL status;
//   - never rejected: a rejection sets status 'draft' (and older rejections left
//     is_published = true behind), 'rejected'/'withdrawn' are excluded too;
//   - never deactivated (by the host or an admin) and never deleted.
//
// Use with storage.DB.Model(&PropertySale{}) (table property_sales).
const SaleInVideoFeedSQL = `(property_sales.status = 'published' OR property_sales.is_published = true OR property_sales.status IS NULL)
	AND COALESCE(property_sales.status, '') NOT IN ('draft', 'rejected', 'withdrawn')
	AND COALESCE(property_sales.is_deactivated, false) = false
	AND property_sales.deleted_at IS NULL`

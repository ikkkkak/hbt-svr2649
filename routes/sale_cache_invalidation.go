package routes

import (
	"context"

	"apartments-clone-server/services"
	"apartments-clone-server/storage"
)

// invalidateSaleCaches drops every cache that can still show a property sale or
// its videos (details, lists, anonymous video feed, smart feed). Call it after
// any change to a sale's visibility: deactivate, reactivate, reject, delete.
func invalidateSaleCaches(propertyID uint) {
	go func() {
		bgCtx := context.Background()
		cacheService := services.NewCacheService(storage.Redis)
		psc := services.NewPropertySalesCacheService(cacheService, services.DefaultCacheConfig())
		_ = psc.InvalidatePropertyDetails(bgCtx, propertyID)
		_ = psc.InvalidatePropertySalesLists(bgCtx)
	}()
}

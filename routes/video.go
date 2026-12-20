package routes

import (
	"apartments-clone-server/models"
	"apartments-clone-server/services"
	"apartments-clone-server/services/push"
	"apartments-clone-server/services/videoprocessing"
	"apartments-clone-server/storage"
	"apartments-clone-server/utils"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kataras/iris/v12"
	jsonWT "github.com/kataras/iris/v12/middleware/jwt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CreateVideo stores a new video record after upload is completed (client uploads to CDN)
func CreateVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ CreateVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		PropertyID   uint    `json:"propertyID" validate:"required"`
		VideoURL     string  `json:"videoURL" validate:"required,url"`
		ThumbnailURL string  `json:"thumbnailURL"`
		DurationSec  float64 `json:"durationSec"`
		Caption      string  `json:"caption"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	// Ensure property exists
	var prop models.Property
	if err := storage.DB.Where("id = ?", input.PropertyID).First(&prop).Error; err != nil {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Property not found"})
		return
	}

	video := models.Video{
		PropertyID:       &input.PropertyID,
		UserID:           userID,
		VideoURL:         input.VideoURL,
		ThumbnailURL:     input.ThumbnailURL,
		DurationSec:      input.DurationSec,
		Caption:          input.Caption,
		Status:           "pending", // admin must approve before public feed
		ProcessingStatus: "pending",
	}

	if err := storage.DB.Create(&video).Error; err != nil {
		fmt.Printf("Error creating video: %v\n", err)
		utils.CreateInternalServerError(ctx)
		return
	}

	// Async HLS transcoding (ABR ladder) — feed uses hlsURL when ready
	videoprocessing.Enqueue(storage.DB, video.ID, userID)

	// 🔴 INVALIDATE VIDEO FEED CACHE (new video added)
	go func() {
		bgCtx := context.Background()
		cacheConfig := services.DefaultCacheConfig()
		cacheService := services.NewCacheService(storage.Redis)
		videoFeedCache := services.NewVideoFeedCacheService(cacheService, cacheConfig)
		if err := videoFeedCache.InvalidateVideoFeed(bgCtx); err != nil {
			fmt.Printf("⚠️ Failed to invalidate video feed cache: %v\n", err)
		}
	}()

	// Notify previous viewers of this host's videos about the new video
	go func(videoID uint, hostUserID uint) {
		notifyPreviousViewersOfNewVideo(videoID, hostUserID)
	}(video.ID, userID)

	// Notify users who viewed this property or its videos (TikTok-style, dedup/cooldown in NotifyNewVideoForProperty)
	if video.PropertyID != nil {
		go func(v models.Video) {
			services.NotificationServiceInstance.NotifyNewVideoForProperty("rent", v.PropertyID, nil, v.ID, v.Caption, v.ThumbnailURL)
		}(video)
	}

	ctx.JSON(iris.Map{"success": true, "video": video})
}

// GetVideoFeed returns paginated videos with property and user data
func GetVideoFeed(ctx iris.Context) {
	// Identify the viewer (optional authentication)
	var userID uint
	hasAuth := false
	if claims := jsonWT.Get(ctx); claims != nil {
		if accessToken, ok := claims.(*utils.AccessToken); ok {
			userID = accessToken.ID
			hasAuth = userID > 0
			fmt.Printf("🔍 JWT Token parsed - User ID: %d\n", userID)
		} else {
			fmt.Printf("❌ Failed to parse JWT token as AccessToken\n")
		}
	} else {
		fmt.Printf("❌ No JWT claims found in request\n")
	}

	fmt.Printf("🎬 GetVideoFeed called - hasAuth=%v, userID=%d\n", hasAuth, userID)

	// 🔴 TRY REDIS CACHE FIRST - Skip expensive DB query if cached
	cacheConfig := services.DefaultCacheConfig()
	cacheService := services.NewCacheService(storage.Redis)
	videoFeedCache := services.NewVideoFeedCacheService(cacheService, cacheConfig)

	page := ctx.URLParamIntDefault("page", 1)
	if page < 1 {
		page = 1
	}

	bgCtx := context.Background()
	if cachedFeed, err := videoFeedCache.GetVideoFeedFromCache(bgCtx, userID, page); err == nil && cachedFeed != nil && len(cachedFeed.Videos) > 0 {
		fmt.Printf("💾 VIDEO FEED CACHE HIT - Returning %d videos from Redis (%.2fms instant)\n", len(cachedFeed.Videos), 0.1)
		// Build likedMap/savedMap from cache and user's recent data
		likedMap := make(map[uint]bool)
		savedMap := make(map[uint]bool)
		if hasAuth {
			videoIDs := make([]uint, 0, len(cachedFeed.Videos))
			for _, v := range cachedFeed.Videos {
				videoIDs = append(videoIDs, v.ID)
			}
			if len(videoIDs) > 0 {
				var likedIDs []uint
				if err := storage.DB.Model(&models.VideoLike{}).
					Where("video_id IN ? AND user_id = ?", videoIDs, userID).
					Pluck("video_id", &likedIDs).Error; err == nil {
					for _, id := range likedIDs {
						likedMap[id] = true
					}
				}
				var savedIDs []uint
				if err := storage.DB.Model(&models.VideoSave{}).
					Where("video_id IN ? AND user_id = ?", videoIDs, userID).
					Pluck("video_id", &savedIDs).Error; err == nil {
					for _, id := range savedIDs {
						savedMap[id] = true
					}
				}
			}
		}
		type VideoWithUserState struct {
			models.Video
			IsLiked bool `json:"isLiked"`
			IsSaved bool `json:"isSaved"`
		}
		videosWithState := make([]VideoWithUserState, 0, len(cachedFeed.Videos))
		for _, video := range cachedFeed.Videos {
			videosWithState = append(videosWithState, VideoWithUserState{
				Video:   video,
				IsLiked: likedMap[video.ID],
				IsSaved: savedMap[video.ID],
			})
		}
		ctx.JSON(iris.Map{
			"success":    true,
			"videos":     videosWithState,
			"page":       page,
			"nextCursor": cachedFeed.NextCursor,
			"hasMore":    cachedFeed.NextCursor != "",
			"source":     "cache",
		})
		return
	}

	// Cursor-based pagination (preferred) or fallback to page-based
	cursor := ctx.URLParam("cursor")
	page = ctx.URLParamIntDefault("page", 0) // 0 means use cursor
	limit := ctx.URLParamIntDefault("limit", 10)
	if limit < 1 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	var offset int
	var useCursor bool = cursor != ""
	if !useCursor && page > 0 {
		// Fallback to page-based pagination
		offset = (page - 1) * limit
		useCursor = false
	} else if useCursor {
		// Parse cursor (format: "video_id:timestamp")
		// For now, we'll use video ID as cursor
		useCursor = true
		offset = 0
	} else {
		// Default: first page
		offset = 0
		useCursor = false
	}

	// Filters from query
	city := ctx.URLParam("city")
	propertyType := ctx.URLParam("propertyType")
	minPrice := ctx.URLParamFloat64Default("minPrice", 0)
	maxPrice := ctx.URLParamFloat64Default("maxPrice", 0)
	minBedrooms := ctx.URLParamIntDefault("minBedrooms", 0)
	maxBedrooms := ctx.URLParamIntDefault("maxBedrooms", 0)
	minBathrooms := ctx.URLParamIntDefault("minBathrooms", 0)
	maxBathrooms := ctx.URLParamIntDefault("maxBathrooms", 0)
	sortBy := strings.ToLower(ctx.URLParamDefault("sort", "recent"))
	sortOrder := strings.ToUpper(ctx.URLParamDefault("sortOrder", "DESC"))
	if sortOrder != "ASC" && sortOrder != "DESC" {
		sortOrder = "DESC"
	}

	// Base query (non-promotional videos only; promotional handled separately)
	baseQuery := storage.DB.Model(&models.Video{}).
		Where("COALESCE(videos.is_promotional, ?) = ?", false, false).
		Joins("LEFT JOIN properties ON videos.property_id = properties.id AND properties.deleted_at IS NULL").
		Where("properties.id IS NOT NULL AND COALESCE(properties.is_active, ?) = ?", true, true).
		Where("LOWER(COALESCE(videos.status, 'pending')) = ?", "approved").
		Where("COALESCE(videos.is_flagged, ?) = ?", false, false).
		Preload("Property").
		Preload("User")

	if hasAuth {
		fmt.Printf("🔍 Applying personalised filters for user %d\n", userID)
		// For authenticated users: stricter property status filter
		baseQuery = baseQuery.Where("LOWER(properties.status) IN (?)", []string{"approved", "live"}).
			Where("videos.id NOT IN (SELECT video_id FROM hidden_videos WHERE user_id = ? AND deleted_at IS NULL)", userID).
			Where("videos.id NOT IN (SELECT video_id FROM video_reports WHERE reporter_id = ? AND deleted_at IS NULL)", userID).
			Where("videos.user_id NOT IN (SELECT flagged_user_id FROM user_flags WHERE flagger_id = ? AND status = 'active')", userID)
	} else {
		fmt.Printf("⚠️ No user authentication - serving public feed (relaxed filters)\n")
		// For anonymous users: more permissive property status (includes pending, draft, etc.)
		// This matches property sale videos behavior which only requires videos to exist
	}

	// Apply property-based filters
	if city != "" {
		baseQuery = baseQuery.Where("properties.city ILIKE ?", "%"+city+"%")
	}
	if propertyType != "" {
		baseQuery = baseQuery.Where("properties.property_type = ?", propertyType)
	}
	if minPrice > 0 {
		baseQuery = baseQuery.Where("properties.price >= ?", minPrice)
	}
	if maxPrice > 0 {
		baseQuery = baseQuery.Where("properties.price <= ?", maxPrice)
	}
	if minBedrooms > 0 {
		baseQuery = baseQuery.Where("properties.bedrooms >= ?", minBedrooms)
	}
	if maxBedrooms > 0 {
		baseQuery = baseQuery.Where("properties.bedrooms <= ?", maxBedrooms)
	}
	if minBathrooms > 0 {
		baseQuery = baseQuery.Where("properties.bathrooms >= ?", minBathrooms)
	}
	if maxBathrooms > 0 {
		baseQuery = baseQuery.Where("properties.bathrooms <= ?", maxBathrooms)
	}

	// Improved rotation: exclude videos seen in last 2 hours for better variety
	// This ensures users see fresh content without being too restrictive
	var excludedVideoIDs []uint
	var recentlySeenMap map[uint]time.Time // Track when each video was last seen
	if hasAuth {
		// Exclude videos seen in the last 2 hours (more reasonable window)
		cutoff := time.Now().Add(-2 * time.Hour)
		if err := storage.DB.Model(&models.VideoFeedHistory{}).
			Where("user_id = ? AND last_delivered_at >= ?", userID, cutoff).
			Limit(200). // Track recent history
			Pluck("video_id", &excludedVideoIDs).Error; err == nil {
			fmt.Printf("🔄 Excluding %d recently seen videos (last 2h)\n", len(excludedVideoIDs))
		}

		// Also get the last seen timestamps for smarter ordering
		var recentHistories []models.VideoFeedHistory
		if err := storage.DB.Model(&models.VideoFeedHistory{}).
			Where("user_id = ?", userID).
			Select("video_id, last_delivered_at").
			Order("last_delivered_at DESC").
			Limit(500).
			Find(&recentHistories).Error; err == nil {
			recentlySeenMap = make(map[uint]time.Time)
			for _, h := range recentHistories {
				recentlySeenMap[h.VideoID] = h.LastDeliveredAt
			}
			fmt.Printf("📊 Tracking %d videos in user history\n", len(recentlySeenMap))
		}
	}

	// Apply exclusion to base query. seenBase keeps the query WITHOUT the
	// recently-seen exclusion so the first page can be topped up below.
	baseQuery = baseQuery.Session(&gorm.Session{})
	seenBase := baseQuery
	if len(excludedVideoIDs) > 0 {
		baseQuery = baseQuery.Where("videos.id NOT IN ?", excludedVideoIDs)
	}

	// Build order clause based on sort parameter
	var orderClause string
	switch sortBy {
	case "most_liked":
		orderClause = "videos.likes_count " + sortOrder + ", videos.created_at DESC"
	case "most_commented":
		orderClause = "videos.comments_count " + sortOrder + ", videos.created_at DESC"
	case "most_viewed":
		orderClause = "videos.view_count " + sortOrder + ", videos.created_at DESC"
	case "most_saved":
		orderClause = "videos.saves_count " + sortOrder + ", videos.created_at DESC"
	case "price_low":
		orderClause = "properties.nightly_price ASC, videos.created_at DESC"
	case "price_high":
		orderClause = "properties.nightly_price DESC, videos.created_at DESC"
	case "rating":
		orderClause = "properties.rating " + sortOrder + ", videos.created_at DESC"
	case "recent":
		// Hybrid ranking: ~40% recent, ~40% trending, ~20% random (fair feed, not strict chronological)
		orderClause = fmt.Sprintf(`(
			0.4 * GREATEST(0, 1.0 - EXTRACT(EPOCH FROM (NOW() - videos.created_at)) / 86400.0 / 30.0) +
			0.4 * LEAST(1.0, (COALESCE(videos.likes_count, 0) * 2 + COALESCE(videos.comments_count, 0) * 3 + COALESCE(videos.saves_count, 0) + COALESCE(videos.view_count, 0)) / 100.0) +
			0.2 * (random() + 0.5)
		) DESC`)
	default:
		// Default: Smart rotation with better variety
		// Mix of:
		// 1. Videos never seen (highest priority)
		// 2. Videos seen long ago (medium priority)
		// 3. Recent and trending videos (lower priority if recently seen)
		// 4. Randomization to prevent same order every time
		if hasAuth {
			// Prioritize unseen videos first, then by engagement, with randomization
			// Use RANDOM() with a seed based on current hour to get different results each hour
			// This ensures variety while still prioritizing unseen content
			orderClause = fmt.Sprintf(`CASE 
				WHEN videos.id NOT IN (SELECT video_id FROM video_feed_histories WHERE user_id = %d AND deleted_at IS NULL) 
				THEN 0 
				ELSE 1 
			END ASC,
			RANDOM(),
			(videos.likes_count * 2 + videos.comments_count * 3 + videos.saves_count + videos.view_count) DESC, 
			videos.created_at DESC`, userID)
		} else {
			// Public feed: engagement + recency (no RANDOM() — avoids full table scans on weak DB connections).
			orderClause = "(videos.likes_count * 2 + videos.comments_count * 3 + videos.saves_count + videos.view_count) DESC, videos.created_at DESC, videos.id DESC"
		}
	}

	// Fetch videos with proper preloading
	var selectedVideos []models.Video
	query := baseQuery.Order(orderClause)

	var nextCursor string
	var hasMore bool

	if useCursor && cursor != "" {
		// Cursor-based: fetch videos after the cursor
		var cursorID uint
		if _, err := fmt.Sscanf(cursor, "%d", &cursorID); err == nil {
			query = query.Where("videos.id > ?", cursorID)
		}
		query = query.Limit(limit + 1) // Fetch one extra to determine hasMore
	} else {
		// Page-based pagination (fallback)
		query = query.Limit(limit).Offset(offset)
	}

	if err := query.Find(&selectedVideos).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}

	// Determine next cursor and hasMore for cursor-based pagination
	if useCursor {
		if len(selectedVideos) > limit {
			hasMore = true
			selectedVideos = selectedVideos[:limit]
			if len(selectedVideos) > 0 {
				nextCursor = fmt.Sprintf("%d", selectedVideos[len(selectedVideos)-1].ID)
			}
		} else {
			hasMore = false
			nextCursor = ""
		}
	} else {
		// Page-based: infer hasMore from page fill; expose last video id as cursor for infinite scroll.
		hasMore = len(selectedVideos) == limit
		if hasMore && len(selectedVideos) > 0 {
			nextCursor = fmt.Sprintf("%d", selectedVideos[len(selectedVideos)-1].ID)
		} else {
			nextCursor = ""
		}
	}

	// Never leave the first page empty just because the user already saw these
	// videos in the last 2 hours: with few rent videos that hid them all.
	// Previously-seen videos go after the unseen ones.
	if cursor == "" && offset == 0 && len(excludedVideoIDs) > 0 && len(selectedVideos) < limit {
		var seenVideos []models.Video
		if err := seenBase.Where("videos.id IN ?", excludedVideoIDs).
			Order(orderClause).Limit(limit - len(selectedVideos)).
			Find(&seenVideos).Error; err == nil && len(seenVideos) > 0 {
			fmt.Printf("🔁 Topping up first page with %d recently seen videos\n", len(seenVideos))
			selectedVideos = append(selectedVideos, seenVideos...)
		}
	}

	// Promotional videos (admin content) - intersperse every 4-5 videos
	var promotionalVideos []models.Video
	promoQuery := storage.DB.Model(&models.Video{}).
		Where("is_promotional = ?", true).
		Where("LOWER(COALESCE(status, 'pending')) = ?", "approved").
		Where("COALESCE(is_flagged, ?) = ?", false, false).
		Preload("Property").
		Preload("User").
		Order("created_at DESC").
		Limit(5)

	if hasAuth {
		if len(excludedVideoIDs) > 0 {
			promoQuery = promoQuery.Where("id NOT IN ?", excludedVideoIDs)
		}
		promoQuery = promoQuery.
			Where("id NOT IN (SELECT video_id FROM hidden_videos WHERE user_id = ? AND deleted_at IS NULL)", userID).
			Where("id NOT IN (SELECT video_id FROM video_reports WHERE reporter_id = ? AND deleted_at IS NULL)", userID)
	}

	if err := promoQuery.Find(&promotionalVideos).Error; err == nil && len(promotionalVideos) > 0 {
		fmt.Printf("🎬 Found %d promotional videos\n", len(promotionalVideos))
	}

	// Intersperse promotional videos
	finalVideos := make([]models.Video, 0, limit+len(promotionalVideos))
	if len(promotionalVideos) > 0 && len(selectedVideos) > 0 {
		insertInterval := 4
		promoIndex := 0
		for idx, video := range selectedVideos {
			if len(finalVideos) >= limit {
				break
			}
			finalVideos = append(finalVideos, video)
			if (idx+1)%insertInterval == 0 && promoIndex < len(promotionalVideos) && len(finalVideos) < limit {
				finalVideos = append(finalVideos, promotionalVideos[promoIndex])
				promoIndex++
			}
		}
	} else {
		finalVideos = selectedVideos
	}

	if len(finalVideos) > limit {
		finalVideos = finalVideos[:limit]
	}

	fmt.Printf("📹 Returning %d videos for user %d (page %d)\n", len(finalVideos), userID, page)

	// 🔄 FALLBACK for anonymous users: If no rental videos, use property sale videos
	// Skip when unified feed is active — the client loads /property-sale-videos/feed separately.
	unifiedFeed := strings.TrimSpace(ctx.URLParam("unified")) == "1"
	if !hasAuth && len(finalVideos) == 0 && !unifiedFeed {
		fmt.Printf("⚠️ [FALLBACK TRIGGERED] No rental videos found for anonymous user, fetching property sale videos as fallback...\n")
		
		var fallbackPropertySales []models.PropertySale
		// ENGINEERED SORTING: Use composite score with randomness (same as main feed)
		// This ensures variety and prevents same-video-first problem
		fallbackQuery := storage.DB.Model(&models.PropertySale{}).
			Where(models.SaleInVideoFeedSQL).Where("videos IS NOT NULL").
			Order(`(
				0.4 * GREATEST(0, 1.0 - EXTRACT(EPOCH FROM (NOW() - property_sales.created_at)) / 86400.0 / 30.0) +
				0.4 * 0.5 +
				0.2 * (random() + 0.5)
			) DESC`).
			Limit(limit)
		
		if err := fallbackQuery.Find(&fallbackPropertySales).Error; err == nil && len(fallbackPropertySales) > 0 {
			fmt.Printf("✅ Using %d property sale videos as fallback (randomized order)\n", len(fallbackPropertySales))
			// Log first 3 for verification
			for i := 0; i < len(fallbackPropertySales) && i < 3; i++ {
				fmt.Printf("   [%d] ID=%d, Title=%s\n", i, fallbackPropertySales[i].ID, fallbackPropertySales[i].Title)
			}
			// Convert property sales to video responses (prefer processed mobile/HLS tiers)
			type VideoResponse struct {
				ID             uint     `json:"id"`
				Title          string   `json:"title"`
				Description    string   `json:"description"`
				VideoURL       string   `json:"videoUrl"`
				Videos         []string `json:"videos"`
				Images         []string `json:"images"`
				ThumbnailURL   string   `json:"thumbnailUrl"`
				MobileVideoURL string   `json:"mobile_video_url"`
				HlsURL         string   `json:"hlsURL"`
				PreviewBlurURL string   `json:"preview_blur_url"`
				LikesCount     int      `json:"likesCount"`
				CommentsCount  int      `json:"commentsCount"`
				SavesCount     int      `json:"savesCount"`
				ViewCount      int      `json:"viewCount"`
				Source         string   `json:"source"`
			}
			psIDs := make([]uint, 0, len(fallbackPropertySales))
			for _, ps := range fallbackPropertySales {
				if ps.ID > 0 {
					psIDs = append(psIDs, ps.ID)
				}
			}
			saleVideosByProperty := map[uint][]models.PropertySaleVideo{}
			if len(psIDs) > 0 {
				var saleRows []models.PropertySaleVideo
				_ = storage.DB.Where("property_sale_id IN ? AND deleted_at IS NULL", psIDs).
					Order("property_sale_id ASC, id ASC").
					Find(&saleRows).Error
				for _, row := range saleRows {
					saleVideosByProperty[row.PropertySaleID] = append(saleVideosByProperty[row.PropertySaleID], row)
				}
			}
			videosResponse := make([]VideoResponse, 0, len(fallbackPropertySales))
			for idx, ps := range fallbackPropertySales {
				videoURL := ""
				mobileURL := ""
				hlsURL := ""
				blurURL := ""
				for _, sv := range saleVideosByProperty[ps.ID] {
					if mobileURL == "" && strings.TrimSpace(sv.MobileVideoURL) != "" {
						mobileURL = storage.NormalizePlaybackMediaURL(sv.MobileVideoURL)
					}
					if hlsURL == "" && strings.TrimSpace(sv.HlsURL) != "" {
						hlsURL = storage.NormalizePlaybackMediaURL(sv.HlsURL)
					}
					if blurURL == "" && strings.TrimSpace(sv.PreviewBlurURL) != "" {
						blurURL = storage.NormalizePlaybackMediaURL(sv.PreviewBlurURL)
					}
				}
				switch {
				case mobileURL != "":
					videoURL = mobileURL
				case len(saleVideosByProperty[ps.ID]) > 0:
					videoURL = storage.NormalizePlaybackMediaURL(saleVideosByProperty[ps.ID][0].VideoURL)
				case len(ps.Videos) > 0:
					videoURL = storage.NormalizePlaybackMediaURL(ps.Videos[0])
				}
				thumbURL := ""
				if len(ps.Images) > 0 {
					thumbURL = storage.NormalizePublicMediaURL(ps.Images[0])
				}
				if thumbURL == "" && blurURL != "" {
					thumbURL = blurURL
				}

				fmt.Printf("🎥 [FALLBACK VIDEO %d] ID=%d, videoURL=%s, mobile=%s, title=%s\n",
					idx, ps.ID, videoURL, mobileURL, ps.Title)

				videosResponse = append(videosResponse, VideoResponse{
					ID:             ps.ID,
					Title:          ps.Title,
					Description:    ps.Description,
					VideoURL:       videoURL,
					Videos:         ps.Videos,
					Images:         ps.Images,
					ThumbnailURL:   thumbURL,
					MobileVideoURL: mobileURL,
					HlsURL:         hlsURL,
					PreviewBlurURL: blurURL,
					LikesCount:     0,
					CommentsCount:  0,
					SavesCount:     0,
					ViewCount:      0,
					Source:         "property_sale",
				})
				if idx >= limit-1 {
					break
				}
			}
			ctx.JSON(iris.Map{
				"success":  true,
				"videos":   videosResponse,
				"page":     page,
				"hasMore":  false,
				"source":   "property_sale_fallback",
			})
			fmt.Printf("🚀 [API RESPONSE] Returning %d property sale videos in fallback. First video ID=%d, hasVideoURL=%v\n", len(videosResponse), videosResponse[0].ID, videosResponse[0].VideoURL != "")
			return
		}
	}

	// Update feed history asynchronously (don't block response)
	if hasAuth && len(finalVideos) > 0 {
		go func(videos []models.Video, uid uint) {
			now := time.Now()
			histories := make([]models.VideoFeedHistory, 0, len(videos))
			for _, video := range videos {
				histories = append(histories, models.VideoFeedHistory{
					UserID:          uid,
					VideoID:         video.ID,
					LastDeliveredAt: now,
					SeenCount:       1,
				})
			}
			if err := storage.DB.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "user_id"}, {Name: "video_id"}},
				DoUpdates: clause.Assignments(map[string]interface{}{
					"last_delivered_at": now,
					"seen_count":        gorm.Expr("video_feed_histories.seen_count + 1"),
					"updated_at":        now,
				}),
			}).Create(&histories).Error; err != nil {
				fmt.Printf("⚠️ Failed to upsert video feed history: %v\n", err)
			}
		}(finalVideos, userID)
	}

	// Build liked/saved lookup
	likedMap := make(map[uint]bool)
	savedMap := make(map[uint]bool)
	if hasAuth {
		videoIDs := make([]uint, 0, len(finalVideos))
		for _, video := range finalVideos {
			videoIDs = append(videoIDs, video.ID)
		}
		if len(videoIDs) > 0 {
			var likedIDs []uint
			if err := storage.DB.Model(&models.VideoLike{}).
				Where("video_id IN ? AND user_id = ?", videoIDs, userID).
				Pluck("video_id", &likedIDs).Error; err == nil {
				for _, id := range likedIDs {
					likedMap[id] = true
				}
			}
			var savedIDs []uint
			if err := storage.DB.Model(&models.VideoSave{}).
				Where("video_id IN ? AND user_id = ?", videoIDs, userID).
				Pluck("video_id", &savedIDs).Error; err == nil {
				for _, id := range savedIDs {
					savedMap[id] = true
				}
			}
		}
	}

	// Serialize response with user state
	type VideoWithUserState struct {
		models.Video
		IsLiked bool `json:"isLiked"`
		IsSaved bool `json:"isSaved"`
	}

	videosWithState := make([]VideoWithUserState, 0, len(finalVideos))
	for _, video := range finalVideos {
		videosWithState = append(videosWithState, VideoWithUserState{
			Video:   video,
			IsLiked: likedMap[video.ID],
			IsSaved: savedMap[video.ID],
		})
	}

	// Apply video scoring and diversity (if authenticated)
	videoScores := make(map[uint]float64)
	if hasAuth && len(videosWithState) > 0 {
		fmt.Printf("📊 Applying video scoring & diversity for user %d\n", userID)
		
		// Compute scores for diversity and engagement
		for _, vs := range videosWithState {
			score := 0.7 // Base score
			
			// Freshness factor: newer videos score higher (35% weight)
			ageHours := time.Since(vs.CreatedAt).Hours()
			freshnessFactor := 1.0 / (1.0 + ageHours/48.0) // 48-hour half-life
			
			// Engagement factor: liked videos boost score (25% weight)
			engagementFactor := 0.8
			if vs.IsLiked {
				engagementFactor = 1.2
			}
			
			// View frequency factor (15% weight)
			viewFactor := 1.0
			if lastSeen, ok := recentlySeenMap[vs.ID]; ok {
				hoursSinceSeen := time.Since(lastSeen).Hours()
				if hoursSinceSeen < 1.0 {
					viewFactor = 0.2 // Penalize very recent views
				} else if hoursSinceSeen < 6.0 {
					viewFactor = 0.5 // Reduce score for recent views
				}
			}
			
			// Relevance factor: property type/location match (25% weight)
			relevanceFactor := 1.0
			if vs.Property != nil {
				// Basic relevance: give bonus to properties with better engagement metrics
				if vs.Property.Rating > 4.5 {
					relevanceFactor = 1.3
				} else if vs.Property.Rating > 4.0 {
					relevanceFactor = 1.1
				}
			}
			
			// Composite score: freshness(35%) + engagement(25%) + relevance(25%) + penalty(15%)
			score = score * (0.35*freshnessFactor + 0.25*engagementFactor + 0.25*relevanceFactor + 0.15*viewFactor)
			videoScores[vs.ID] = score
			
			fmt.Printf("  📹 Video %d: score=%.3f (age=%.1fh, fresh=%.2f, engage=%.2f, rel=%.2f, view=%.2f)\n", 
				vs.ID, score, ageHours, freshnessFactor, engagementFactor, relevanceFactor, viewFactor)
		}
		
		// SORT videos by score (descending) for better ranking
		// Use stable sort to maintain secondary order
		type VideoScore struct {
			video VideoWithUserState
			score float64
		}
		
		videosWithScores := make([]VideoScore, 0, len(videosWithState))
		for _, v := range videosWithState {
			videosWithScores = append(videosWithScores, VideoScore{
				video: v,
				score: videoScores[v.ID],
			})
		}
		
		// Sort by score (descending)
		for i := 0; i < len(videosWithScores); i++ {
			for j := i + 1; j < len(videosWithScores); j++ {
				if videosWithScores[j].score > videosWithScores[i].score {
					videosWithScores[i], videosWithScores[j] = videosWithScores[j], videosWithScores[i]
				}
			}
		}
		
		// Rebuild videosWithState in sorted order
		videosWithState = make([]VideoWithUserState, 0, len(videosWithScores))
		for _, vs := range videosWithScores {
			videosWithState = append(videosWithState, vs.video)
		}
		
		fmt.Printf("✅ Scoring complete: %d videos processed and sorted by score\n", len(videoScores))
	}

	response := iris.Map{
		"success": true,
		"videos":  videosWithState,
		"scores":  videoScores,  // Include scores for frontend debugging
	}

	// Include cursor information for cursor-based pagination
	response["nextCursor"] = nextCursor
	response["hasMore"] = hasMore
	if !useCursor {
		response["page"] = page
	}

	// 🔴 CACHE VIDEOS FOR NEXT REQUEST (async, don't block response)
	go func(videos []models.Video, userID uint, pageNum int) {
		bgCtx := context.Background()
		cacheConfig := services.DefaultCacheConfig()
		cacheService := services.NewCacheService(storage.Redis)
		videoFeedCache := services.NewVideoFeedCacheService(cacheService, cacheConfig)
		nextCur := nextCursor
		if err := videoFeedCache.SetVideoFeedCache(bgCtx, userID, pageNum, videos, nextCur); err != nil {
			fmt.Printf("⚠️ Failed to cache video feed: %v\n", err)
		}
	}(finalVideos, userID, page)

	ctx.JSON(response)
}

func LikeVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ LikeVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		VideoID uint `json:"videoID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	like := models.VideoLike{VideoID: input.VideoID, UserID: userID}
	if err := storage.DB.Where(&like).FirstOrCreate(&like).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	storage.DB.Model(&models.Video{}).Where("id = ?", input.VideoID).UpdateColumn("likes_count", gorm.Expr("likes_count + ?", 1))

	// Send push notification to video owner and record interaction for recommendations
	var video models.Video
	if err := storage.DB.First(&video, input.VideoID).Error; err == nil {
		services.InteractionServiceInstance().Record(services.InteractionInput{
			EntityType: models.EntityVideo, EntityID: input.VideoID, PropertyID: video.PropertyID,
			EventType: models.EventLike, UserID: &userID, DeviceID: nil,
		})
		var user models.User
		if err := storage.DB.First(&user, userID).Error; err == nil {
			userName := fmt.Sprintf("%s %s", user.FirstName, user.LastName)
			notificationService := services.NewNotificationService()
			go notificationService.SendVideoInteractionNotificationToHost(
				video.UserID,
				userID,
				userName,
				"like",
				video.Caption,
			)
		}
	}

	// Get updated likes count
	var updatedVideo models.Video
	if err := storage.DB.First(&updatedVideo, input.VideoID).Error; err == nil {
		ctx.JSON(iris.Map{"success": true, "likesCount": updatedVideo.LikesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

func UnlikeVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ UnlikeVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		VideoID uint `json:"videoID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	storage.DB.Where("video_id = ? AND user_id = ?", input.VideoID, userID).Delete(&models.VideoLike{})
	storage.DB.Model(&models.Video{}).Where("id = ?", input.VideoID).UpdateColumn("likes_count", gorm.Expr("GREATEST(likes_count - 1, 0)"))

	// Get updated likes count
	var video models.Video
	if err := storage.DB.First(&video, input.VideoID).Error; err == nil {
		log.Printf("✅ UnlikeVideo: User %d unliked video %d, new count: %d", userID, input.VideoID, video.LikesCount)
		ctx.JSON(iris.Map{"success": true, "likesCount": video.LikesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

func SaveVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ SaveVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		VideoID uint `json:"videoID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	save := models.VideoSave{VideoID: input.VideoID, UserID: userID}
	if err := storage.DB.Where(&save).FirstOrCreate(&save).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	storage.DB.Model(&models.Video{}).Where("id = ?", input.VideoID).UpdateColumn("saves_count", gorm.Expr("saves_count + ?", 1))

	// Get updated saves count and record interaction for recommendations
	var video models.Video
	if err := storage.DB.First(&video, input.VideoID).Error; err == nil {
		services.InteractionServiceInstance().Record(services.InteractionInput{
			EntityType: models.EntityVideo, EntityID: input.VideoID, PropertyID: video.PropertyID,
			EventType: models.EventSave, UserID: &userID, DeviceID: nil,
		})
		ctx.JSON(iris.Map{"success": true, "savesCount": video.SavesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

func UnsaveVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ UnsaveVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		VideoID uint `json:"videoID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	storage.DB.Where("video_id = ? AND user_id = ?", input.VideoID, userID).Delete(&models.VideoSave{})
	storage.DB.Model(&models.Video{}).Where("id = ?", input.VideoID).UpdateColumn("saves_count", gorm.Expr("GREATEST(saves_count - 1, 0)"))

	// Get updated saves count
	var video models.Video
	if err := storage.DB.First(&video, input.VideoID).Error; err == nil {
		ctx.JSON(iris.Map{"success": true, "savesCount": video.SavesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

func CreateVideoComment(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ CreateVideoComment: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		VideoID  uint   `json:"videoID" validate:"required"`
		Content  string `json:"content" validate:"required"`
		ParentID *uint  `json:"parentID"` // For replies
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	comment := models.VideoComment{
		VideoID:  input.VideoID,
		UserID:   userID,
		Content:  input.Content,
		ParentID: input.ParentID,
	}
	if err := storage.DB.Create(&comment).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}

	// Update comment count (only for top-level comments, not replies)
	if input.ParentID == nil {
		storage.DB.Model(&models.Video{}).Where("id = ?", input.VideoID).UpdateColumn("comments_count", gorm.Expr("comments_count + ?", 1))
	}

	// Load the comment with user data
	storage.DB.Preload("User").First(&comment, comment.ID)

	// Send push notification to video owner
	var video models.Video
	if err := storage.DB.First(&video, input.VideoID).Error; err == nil {
		var user models.User
		if err := storage.DB.First(&user, userID).Error; err == nil {
			userName := fmt.Sprintf("%s %s", user.FirstName, user.LastName)
			notificationService := services.NewNotificationService()
			go notificationService.SendVideoInteractionNotificationToHost(
				video.UserID,
				userID,
				userName,
				"comment",
				video.Caption,
			)
		}
	}

	ctx.JSON(iris.Map{"success": true, "comment": comment})
}

func GetVideoComments(ctx iris.Context) {
	userID := OptionalAuthUserID(ctx)

	videoID := ctx.Params().Get("videoID")

	var comments []models.VideoComment
	err := storage.DB.Where("video_id = ? AND parent_id IS NULL", videoID).
		Preload("User").
		Preload("Replies.User").
		Order("posted_at DESC").
		Find(&comments).Error
	if err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}

	// Get user's liked comment IDs (only if authenticated)
	var likedMap map[uint]bool = make(map[uint]bool)
	if userID > 0 {
		var commentIDs []uint
		for _, comment := range comments {
			commentIDs = append(commentIDs, comment.ID)
			for _, reply := range comment.Replies {
				commentIDs = append(commentIDs, reply.ID)
			}
		}

		var likedCommentIDs []uint
		if len(commentIDs) > 0 {
			storage.DB.Model(&models.VideoCommentLike{}).Where("comment_id IN ? AND user_id = ?", commentIDs, userID).Pluck("comment_id", &likedCommentIDs)
		}

		for _, id := range likedCommentIDs {
			likedMap[id] = true
		}
	}

	// Add isLiked to comments
	type CommentWithUserState struct {
		models.VideoComment
		IsLiked bool                   `json:"isLiked"`
		Replies []CommentWithUserState `json:"replies"`
	}

	var commentsWithState []CommentWithUserState
	for _, comment := range comments {
		// Create replies with IsLiked
		var repliesWithState []CommentWithUserState
		for _, reply := range comment.Replies {
			repliesWithState = append(repliesWithState, CommentWithUserState{
				VideoComment: reply,
				IsLiked:      likedMap[reply.ID],
			})
		}

		commentWithState := CommentWithUserState{
			VideoComment: comment,
			IsLiked:      likedMap[comment.ID],
		}
		commentWithState.Replies = repliesWithState
		commentsWithState = append(commentsWithState, commentWithState)
	}

	ctx.JSON(iris.Map{"success": true, "comments": commentsWithState})
}

func UpdateVideoComment(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ UpdateVideoComment: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	id := ctx.Params().Get("id")

	var input struct {
		Content string `json:"content" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	var comment models.VideoComment
	if err := storage.DB.Where("id = ? AND user_id = ?", id, userID).First(&comment).Error; err != nil {
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Comment not found"})
		return
	}

	comment.Content = input.Content
	comment.Edited = true
	if err := storage.DB.Save(&comment).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}

	storage.DB.Preload("User").First(&comment, comment.ID)
	ctx.JSON(iris.Map{"success": true, "comment": comment})
}

func DeleteVideoComment(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ DeleteVideoComment: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	id := ctx.Params().Get("id")

	var comment models.VideoComment
	if err := storage.DB.Where("id = ? AND user_id = ?", id, userID).First(&comment).Error; err != nil {
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Comment not found"})
		return
	}

	// Delete replies first
	storage.DB.Where("parent_id = ?", comment.ID).Delete(&models.VideoComment{})

	// Delete comment likes
	storage.DB.Where("comment_id = ?", comment.ID).Delete(&models.VideoCommentLike{})

	// Delete the comment
	storage.DB.Delete(&comment)

	// Update comment count (only for top-level comments)
	if comment.ParentID == nil {
		storage.DB.Model(&models.Video{}).Where("id = ?", comment.VideoID).UpdateColumn("comments_count", gorm.Expr("GREATEST(comments_count - 1, 0)"))
	}

	ctx.JSON(iris.Map{"success": true})
}

func LikeVideoComment(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ LikeVideoComment: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		CommentID uint `json:"commentID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	like := models.VideoCommentLike{CommentID: input.CommentID, UserID: userID}
	if err := storage.DB.Where(&like).FirstOrCreate(&like).Error; err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	storage.DB.Model(&models.VideoComment{}).Where("id = ?", input.CommentID).UpdateColumn("likes_count", gorm.Expr("likes_count + ?", 1))

	// Get updated likes count
	var comment models.VideoComment
	if err := storage.DB.First(&comment, input.CommentID).Error; err == nil {
		log.Printf("✅ LikeVideoComment: User %d liked comment %d, new count: %d", userID, input.CommentID, comment.LikesCount)
		ctx.JSON(iris.Map{"success": true, "likesCount": comment.LikesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

func UnlikeVideoComment(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ UnlikeVideoComment: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var input struct {
		CommentID uint `json:"commentID" validate:"required"`
	}
	if err := ctx.ReadJSON(&input); err != nil {
		utils.HandleValidationErrors(err, ctx)
		return
	}

	storage.DB.Where("comment_id = ? AND user_id = ?", input.CommentID, userID).Delete(&models.VideoCommentLike{})
	storage.DB.Model(&models.VideoComment{}).Where("id = ?", input.CommentID).UpdateColumn("likes_count", gorm.Expr("GREATEST(likes_count - 1, 0)"))

	// Get updated likes count
	var comment models.VideoComment
	if err := storage.DB.First(&comment, input.CommentID).Error; err == nil {
		log.Printf("✅ UnlikeVideoComment: User %d unliked comment %d, new count: %d", userID, input.CommentID, comment.LikesCount)
		ctx.JSON(iris.Map{"success": true, "likesCount": comment.LikesCount})
	} else {
		ctx.JSON(iris.Map{"success": true})
	}
}

// DeleteVideo deletes a video owned by the requester
func DeleteVideo(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ DeleteVideo: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	id := ctx.Params().Get("id")

	// Ensure ownership
	res := storage.DB.Where("id = ? AND user_id = ?", id, userID).Delete(&models.Video{})
	if res.Error != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	if res.RowsAffected == 0 {
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Video not found"})
		return
	}
	ctx.JSON(iris.Map{"success": true})
}

// GetLikedVideos returns videos liked by the authenticated user
func GetLikedVideos(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ GetLikedVideos: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var videos []models.Video
	err := storage.DB.
		Joins("JOIN video_likes vl ON vl.video_id = videos.id AND vl.user_id = ?", userID).
		Preload("Property").Preload("User").
		Order("videos.created_at DESC").
		Find(&videos).Error
	if err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	ctx.JSON(iris.Map{"success": true, "videos": videos})
}

// GetSavedVideos returns videos saved by the authenticated user
func GetSavedVideos(ctx iris.Context) {
	// Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ GetSavedVideos: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}

	var videos []models.Video
	err := storage.DB.
		Joins("JOIN video_saves vs ON vs.video_id = videos.id AND vs.user_id = ?", userID).
		Preload("Property").Preload("User").
		Order("videos.created_at DESC").
		Find(&videos).Error
	if err != nil {
		utils.CreateInternalServerError(ctx)
		return
	}
	ctx.JSON(iris.Map{"success": true, "videos": videos})
}

// RecordVideoView records a view for a video (supports both authenticated and anonymous users)
func RecordVideoView(ctx iris.Context) {
	videoID := ctx.Params().GetUintDefault("videoID", 0)
	if videoID == 0 {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Invalid video ID"})
		return
	}

	// Get user ID if authenticated (optional)
	var userID *uint
	var deviceID *string

	// Try to get userID from context values (set by optionalAuthMiddleware)
	if uidValue := ctx.Values().Get("userID"); uidValue != nil {
		if uid, ok := uidValue.(uint); ok && uid > 0 {
			userID = &uid
			fmt.Printf("🔍 RecordVideoView: Found userID %d from context values\n", uid)
		}
	}

	// Fallback: Try to get from JWT claims (for compatibility)
	if userID == nil {
		if claims := jsonWT.Get(ctx); claims != nil {
			if accessToken, ok := claims.(*utils.AccessToken); ok && accessToken.ID > 0 {
				uid := accessToken.ID
				userID = &uid
				fmt.Printf("🔍 RecordVideoView: Found userID %d from JWT claims\n", uid)
			}
		}
	}

	if userID == nil {
		fmt.Printf("🔍 RecordVideoView: No userID found - recording as anonymous view\n")
	}

	// Get device ID and watch duration from request body (for anonymous users and meaningful view)
	var input struct {
		DeviceID         *string  `json:"deviceID"`
		WatchDurationSec *float64 `json:"watchDurationSec"`
	}
	ctx.ReadJSON(&input)
	if input.DeviceID != nil && *input.DeviceID != "" {
		deviceID = input.DeviceID
	}

	// Get IP address
	ipAddress := ctx.RemoteAddr()
	if forwardedFor := ctx.GetHeader("X-Forwarded-For"); forwardedFor != "" {
		ips := strings.Split(forwardedFor, ",")
		if len(ips) > 0 {
			ipAddress = strings.TrimSpace(ips[0])
		}
	}

	// Check if video exists
	var video models.Video
	if err := storage.DB.First(&video, videoID).Error; err != nil {
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Video not found"})
		return
	}

	// Check for duplicate view (same user/device within last 5 minutes)
	cutoff := time.Now().Add(-5 * time.Minute)
	var existingView models.VideoView
	query := storage.DB.Where("video_id = ? AND viewed_at >= ?", videoID, cutoff)
	if userID != nil {
		query = query.Where("user_id = ?", *userID)
	} else if deviceID != nil {
		query = query.Where("device_id = ?", *deviceID)
	} else {
		// No identifier, allow view but don't track duplicates
		ctx.JSON(iris.Map{"success": true, "message": "View recorded (no identifier)"})
		return
	}

	if err := query.First(&existingView).Error; err == nil {
		// View already recorded recently, just update timestamp
		existingView.ViewedAt = time.Now()
		storage.DB.Save(&existingView)
		// Still record interaction for watch_duration (append-only; useful for ML)
		services.InteractionServiceInstance().RecordVideoView(videoID, video.PropertyID, input.WatchDurationSec, userID, deviceID)
		ctx.JSON(iris.Map{"success": true, "message": "View updated"})
		return
	}

	// Create new view record
	view := models.VideoView{
		VideoID:   videoID,
		UserID:    userID,
		DeviceID:  deviceID,
		IPAddress: ipAddress,
		ViewedAt:  time.Now(),
	}

	if err := storage.DB.Create(&view).Error; err != nil {
		fmt.Printf("Error recording video view: %v\n", err)
		utils.CreateInternalServerError(ctx)
		return
	}

	// Increment video view count
	storage.DB.Model(&video).UpdateColumn("view_count", gorm.Expr("view_count + 1"))

	// Append-only interaction for recommendations (meaningful view computed in service)
	services.InteractionServiceInstance().RecordVideoView(videoID, video.PropertyID, input.WatchDurationSec, userID, deviceID)

	ctx.JSON(iris.Map{"success": true, "message": "View recorded"})
}

// GetVideoViewers returns view analytics for a video (for host dashboard)
func GetVideoViewers(ctx iris.Context) {
	videoID := ctx.Params().GetUintDefault("videoID", 0)
	fmt.Printf("🔍 GetVideoViewers called for videoID: %d\n", videoID)

	if videoID == 0 {
		fmt.Printf("❌ Invalid video ID: %d\n", videoID)
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "Invalid video ID"})
		return
	}

	// Verify user owns the video - Get user ID from middleware context
	userID, ok := ctx.Values().Get("userID").(uint)
	if !ok || userID == 0 {
		log.Println("❌ GetVideoViewers: Unauthorized - no userID in context")
		ctx.StatusCode(iris.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "unauthorized"})
		return
	}
	fmt.Printf("🔍 Requesting user ID: %d\n", userID)

	var video models.Video
	if err := storage.DB.First(&video, videoID).Error; err != nil {
		fmt.Printf("❌ Video not found: %v\n", err)
		ctx.StatusCode(iris.StatusNotFound)
		ctx.JSON(iris.Map{"error": "Video not found"})
		return
	}

	fmt.Printf("🔍 Video found - Owner ID: %d, Requesting User ID: %d\n", video.UserID, userID)

	if video.UserID != userID {
		fmt.Printf("❌ Unauthorized: Video owner is %d, but requesting user is %d\n", video.UserID, userID)
		ctx.StatusCode(iris.StatusForbidden)
		ctx.JSON(iris.Map{"error": "Not authorized"})
		return
	}

	// Get all views for this video
	var views []models.VideoView
	if err := storage.DB.Where("video_id = ?", videoID).
		Order("viewed_at DESC").
		Find(&views).Error; err != nil {
		fmt.Printf("❌ Error fetching video views: %v\n", err)
		utils.CreateInternalServerError(ctx)
		return
	}

	fmt.Printf("📊 Found %d total views for video %d\n", len(views), videoID)

	// Aggregate views by user_id and device_id
	viewerMap := make(map[string]*models.VideoViewer)

	for _, view := range views {
		// Create a unique key for each viewer (user_id or device_id)
		var key string
		if view.UserID != nil {
			key = fmt.Sprintf("user_%d", *view.UserID)
		} else if view.DeviceID != nil {
			key = fmt.Sprintf("device_%s", *view.DeviceID)
		} else {
			// Skip views without user_id or device_id
			continue
		}

		viewer, exists := viewerMap[key]
		if !exists {
			viewer = &models.VideoViewer{
				UserID:        view.UserID,
				DeviceID:      view.DeviceID,
				ViewCount:     0,
				FirstViewedAt: view.ViewedAt,
				LastViewedAt:  view.ViewedAt,
			}
			viewerMap[key] = viewer
		}

		viewer.ViewCount++
		if view.ViewedAt.Before(viewer.FirstViewedAt) {
			viewer.FirstViewedAt = view.ViewedAt
		}
		if view.ViewedAt.After(viewer.LastViewedAt) {
			viewer.LastViewedAt = view.ViewedAt
		}
	}

	// Convert map to slice and load user data
	viewers := make([]models.VideoViewer, 0, len(viewerMap))
	for _, viewer := range viewerMap {
		// Load user data if authenticated
		if viewer.UserID != nil {
			var user models.User
			if err := storage.DB.First(&user, *viewer.UserID).Error; err == nil {
				viewer.User = &user
			} else {
				fmt.Printf("⚠️ Could not load user %d: %v\n", *viewer.UserID, err)
			}
		}
		viewers = append(viewers, *viewer)
	}

	// Sort by view count (descending), then by last viewed (descending)
	for i := 0; i < len(viewers)-1; i++ {
		for j := i + 1; j < len(viewers); j++ {
			if viewers[i].ViewCount < viewers[j].ViewCount ||
				(viewers[i].ViewCount == viewers[j].ViewCount && viewers[i].LastViewedAt.Before(viewers[j].LastViewedAt)) {
				viewers[i], viewers[j] = viewers[j], viewers[i]
			}
		}
	}

	// Limit to 100 viewers
	if len(viewers) > 100 {
		viewers = viewers[:100]
	}

	fmt.Printf("✅ Returning %d aggregated viewers for video %d\n", len(viewers), videoID)

	ctx.JSON(iris.Map{
		"success":    true,
		"viewers":    viewers,
		"totalViews": video.ViewCount,
	})
}

// notifyPreviousViewersOfNewVideo notifies users who viewed this host's previous videos
func notifyPreviousViewersOfNewVideo(newVideoID uint, hostUserID uint) {
	// Get the new video with property info
	var newVideo models.Video
	if err := storage.DB.Preload("Property").Preload("User").First(&newVideo, newVideoID).Error; err != nil {
		fmt.Printf("❌ Failed to load new video %d: %v\n", newVideoID, err)
		return
	}

	// Get all unique viewers of this host's previous videos (excluding the new video)
	var viewerIDs []uint
	var deviceIDs []string

	// Get authenticated viewers
	if err := storage.DB.Model(&models.VideoView{}).
		Joins("JOIN videos ON video_views.video_id = videos.id").
		Where("videos.user_id = ? AND video_views.video_id != ? AND video_views.user_id IS NOT NULL", hostUserID, newVideoID).
		Distinct("video_views.user_id").
		Pluck("video_views.user_id", &viewerIDs).Error; err != nil {
		fmt.Printf("⚠️ Error fetching authenticated viewers: %v\n", err)
	}

	// Get anonymous viewers by device ID
	if err := storage.DB.Model(&models.VideoView{}).
		Joins("JOIN videos ON video_views.video_id = videos.id").
		Where("videos.user_id = ? AND video_views.video_id != ? AND video_views.device_id IS NOT NULL", hostUserID, newVideoID).
		Distinct("video_views.device_id").
		Pluck("video_views.device_id", &deviceIDs).Error; err != nil {
		fmt.Printf("⚠️ Error fetching anonymous viewers: %v\n", err)
	}

	fmt.Printf("📢 Found %d authenticated viewers and %d anonymous viewers for host %d\n", len(viewerIDs), len(deviceIDs), hostUserID)

	// Get property info for notification
	propertyName := "a property"
	propertyZone := ""
	if newVideo.Property != nil {
		propertyName = newVideo.Property.Title
		propertyZone = newVideo.Property.City
	}

	hostName := "Host"
	if newVideo.User.ID > 0 {
		hostName = fmt.Sprintf("%s %s", newVideo.User.FirstName, newVideo.User.LastName)
	}

	// Send notifications to authenticated viewers
	for _, viewerID := range viewerIDs {
		// Skip if viewer is the host
		if viewerID == hostUserID {
			continue
		}

		// Get viewer's push tokens and language preference
		var viewer models.User
		if err := storage.DB.First(&viewer, viewerID).Error; err != nil {
			continue
		}

		if viewer.AllowsNotifications == nil || !*viewer.AllowsNotifications {
			continue
		}

		var tokens []string
		if viewer.PushTokens != nil {
			json.Unmarshal(viewer.PushTokens, &tokens)
		}

		if len(tokens) == 0 {
			continue
		}

		// Get viewer's language preference from NotificationPreference table
		// Default to 'en' if not found
		viewerLanguage := "en"
		var notificationPref models.NotificationPreference
		if err := storage.DB.Where("user_id = ?", viewerID).First(&notificationPref).Error; err == nil {
			if notificationPref.Language != "" {
				viewerLanguage = notificationPref.Language
			}
		}

		// Format notification message in viewer's language
		// Format: "{user name} check my new video on {property name} in {property zone}"
		title, body := getVideoNotificationText(viewerLanguage, hostName, propertyName, propertyZone)

		// Send notification with thumbnail
		thumbnailURL := newVideo.ThumbnailURL
		if thumbnailURL == "" && newVideo.Property != nil && newVideo.Property.Images != "" {
			// Images is stored as JSON string, need to unmarshal
			var images []string
			if err := json.Unmarshal([]byte(newVideo.Property.Images), &images); err == nil && len(images) > 0 {
				thumbnailURL = images[0]
			}
		}

		// Use push service directly with image support
		if err := push.SendPushWithImage(tokens, title, body, thumbnailURL, nil); err != nil {
			fmt.Printf("⚠️ Failed to send notification to user %d: %v\n", viewerID, err)
		} else {
			fmt.Printf("✅ Sent notification to user %d\n", viewerID)
		}
	}

	// For anonymous viewers, we'd need to store device tokens separately
	// This is a simplified version - in production, you'd want to track device tokens
	fmt.Printf("📱 Note: Anonymous viewers (%d) would need device token tracking for notifications\n", len(deviceIDs))
}

// getVideoNotificationText returns localized notification text for video uploads
// Format: "{user name} check my new video on {property name} in {property zone}"
func getVideoNotificationText(language, hostName, propertyName, propertyZone string) (title, body string) {
	// Default property name and zone if empty (in appropriate language)
	defaultPropertyName := map[string]string{
		"en": "a property",
		"ar": "عقار",
		"fr": "une propriété",
	}
	defaultZone := map[string]string{
		"en": "an unknown zone",
		"ar": "منطقة غير معروفة",
		"fr": "une zone inconnue",
	}

	if propertyName == "" {
		if name, exists := defaultPropertyName[language]; exists {
			propertyName = name
		} else {
			propertyName = defaultPropertyName["en"]
		}
	}
	if propertyZone == "" {
		if zone, exists := defaultZone[language]; exists {
			propertyZone = zone
		} else {
			propertyZone = defaultZone["en"]
		}
	}

	translations := map[string]map[string]string{
		"en": {
			"title": fmt.Sprintf("%s check my new video", hostName),
			"body":  fmt.Sprintf("on %s in %s", propertyName, propertyZone),
		},
		"ar": {
			"title": fmt.Sprintf("%s شاهد فيديو الجديد", hostName),
			"body":  fmt.Sprintf("على %s في %s", propertyName, propertyZone),
		},
		"fr": {
			"title": fmt.Sprintf("%s regardez ma nouvelle vidéo", hostName),
			"body":  fmt.Sprintf("sur %s à %s", propertyName, propertyZone),
		},
	}

	// Get translation for the language, fallback to English
	langTranslations, exists := translations[language]
	if !exists {
		langTranslations = translations["en"]
	}

	title = langTranslations["title"]
	body = langTranslations["body"]

	return title, body
}

// GetUnseenVideos returns the count and IDs of videos the user hasn't seen
// This endpoint is used to show a badge on the Videos tab for new content
func GetUnseenVideos(ctx iris.Context) {
	// Get user ID or device ID
	var userID *uint
	var deviceID string

	// Try to get userID from context values (set by optionalAuthMiddleware)
	if uidValue := ctx.Values().Get("userID"); uidValue != nil {
		if uid, ok := uidValue.(uint); ok && uid > 0 {
			userID = &uid
		}
	}

	// Fallback: Try to get from JWT claims
	if userID == nil {
		if claims := jsonWT.Get(ctx); claims != nil {
			if accessToken, ok := claims.(*utils.AccessToken); ok && accessToken.ID > 0 {
				uid := accessToken.ID
				userID = &uid
			}
		}
	}

	// Get device ID from query params (for anonymous users)
	deviceID = ctx.URLParam("device_id")

	// Get the last time the user viewed the videos tab
	var lastViewedAt time.Time

	if userID != nil {
		// For authenticated users, check video_feed_history for most recent delivery
		var lastHistory models.VideoFeedHistory
		if err := storage.DB.Where("user_id = ?", *userID).
			Order("last_delivered_at DESC").
			First(&lastHistory).Error; err == nil {
			lastViewedAt = lastHistory.LastDeliveredAt
		}
	} else if deviceID != "" {
		// For anonymous users, check video_views for most recent view
		var lastView models.VideoView
		if err := storage.DB.Where("device_id = ?", deviceID).
			Order("viewed_at DESC").
			First(&lastView).Error; err == nil {
			lastViewedAt = lastView.ViewedAt
		}
	}

	// If user never viewed videos, consider all videos as unseen (capped at recent ones)
	if lastViewedAt.IsZero() {
		// For first-time users, show that there are new videos (badge should show)
		// Get count of active videos in last 30 days (rent + sale)
		thirtyDaysAgo := time.Now().AddDate(0, 0, -30)
		
		var totalActiveRentVideos int64
		storage.DB.Model(&models.Video{}).
			Joins("LEFT JOIN properties ON videos.property_id = properties.id AND properties.deleted_at IS NULL").
			Where("videos.created_at >= ?", thirtyDaysAgo).
			Where("properties.id IS NOT NULL AND COALESCE(properties.is_active, ?) = ?", true, true).
			Where("(videos.status IS NULL OR LOWER(videos.status) <> ?)", "rejected").
			Where("COALESCE(videos.is_flagged, ?) = ?", false, false).
			Count(&totalActiveRentVideos)

		// Count property sale videos in last 30 days
		var totalActiveSaleVideos int64
		storage.DB.Model(&models.PropertySale{}).
			Where(models.SaleInVideoFeedSQL).Where("videos IS NOT NULL AND videos::text != '[]' AND videos::text != 'null'").
			Where("created_at >= ?", thirtyDaysAgo).
			Count(&totalActiveSaleVideos)

		// Total videos (rent + sale)
		totalActiveVideos := totalActiveRentVideos + totalActiveSaleVideos

		// Get newest video for preview
		var newestVideo models.Video
		storage.DB.Model(&models.Video{}).
			Joins("LEFT JOIN properties ON videos.property_id = properties.id AND properties.deleted_at IS NULL").
			Where("videos.created_at >= ?", thirtyDaysAgo).
			Where("properties.id IS NOT NULL AND COALESCE(properties.is_active, ?) = ?", true, true).
			Where("(videos.status IS NULL OR LOWER(videos.status) <> ?)", "rejected").
			Where("COALESCE(videos.is_flagged, ?) = ?", false, false).
			Order("videos.created_at DESC").
			First(&newestVideo)

		var newestPropertySale models.PropertySale
		storage.DB.Model(&models.PropertySale{}).
			Where(models.SaleInVideoFeedSQL).Where("videos IS NOT NULL AND videos::text != '[]' AND videos::text != 'null'").
			Where("created_at >= ?", thirtyDaysAgo).
			Order("created_at DESC").
			First(&newestPropertySale)

		response := iris.Map{
			"success":      true,
			"has_unseen":   totalActiveVideos > 0,
			"unseen_count": totalActiveVideos,
			"is_new_user":  true,
			"message":      "New user - all videos are unseen",
		}

		// Add preview video info if available
		if totalActiveVideos > 0 {
			var previewURL, thumbnailURL string
			var previewID interface{}

			if newestVideo.ID > 0 && (newestPropertySale.ID == 0 || newestVideo.CreatedAt.After(newestPropertySale.CreatedAt)) {
				previewURL = newestVideo.VideoURL
				thumbnailURL = newestVideo.ThumbnailURL
				previewID = newestVideo.ID
			} else if newestPropertySale.ID > 0 && len(newestPropertySale.Videos) > 0 {
				previewURL = newestPropertySale.Videos[0]
				thumbnailURL = ""
				previewID = fmt.Sprintf("%d_0", newestPropertySale.ID)
			}

			if previewURL != "" {
				response["newest_video_preview"] = iris.Map{
					"video_url":     previewURL,
					"thumbnail_url": thumbnailURL,
					"video_id":      previewID,
				}
			}
		}

		ctx.JSON(response)
		return
	}

	// Get rent videos created after the user's last view
	var unseenVideoIDs []uint
	var unseenCount int64

	rentQuery := storage.DB.Model(&models.Video{}).
		Joins("LEFT JOIN properties ON videos.property_id = properties.id AND properties.deleted_at IS NULL").
		Where("videos.created_at > ?", lastViewedAt).
		Where("properties.id IS NOT NULL AND COALESCE(properties.is_active, ?) = ?", true, true).
		Where("(videos.status IS NULL OR LOWER(videos.status) <> ?)", "rejected").
		Where("COALESCE(videos.is_flagged, ?) = ?", false, false)

	// Exclude videos the user has already viewed
	if userID != nil {
		rentQuery = rentQuery.Where("videos.id NOT IN (SELECT video_id FROM video_views WHERE user_id = ?)", *userID)
	} else if deviceID != "" {
		rentQuery = rentQuery.Where("videos.id NOT IN (SELECT video_id FROM video_views WHERE device_id = ?)", deviceID)
	}

	// Get rent video count
	rentQuery.Count(&unseenCount)

	// Get rent video IDs (limit to 100 for performance)
	rentQuery.Limit(100).Pluck("videos.id", &unseenVideoIDs)

	// Get property sale videos created after the user's last view
	var unseenPropertySaleVideos []struct {
		ID         uint
		VideoURL   string
		VideoIndex int
		CreatedAt  time.Time
	}
	var propertySaleCount int64

	// Property sale videos are stored in PropertySale.Videos array
	// We need to find property sales that have videos and were created/updated after lastViewedAt
	propertySaleQuery := storage.DB.Model(&models.PropertySale{}).
		Where(models.SaleInVideoFeedSQL).Where("videos IS NOT NULL AND videos::text != '[]' AND videos::text != 'null'").
		Where("created_at > ?", lastViewedAt)

	if userID != nil {
		propertySaleQuery = propertySaleQuery.Where("NOT EXISTS (SELECT 1 FROM hidden_property_sales hps WHERE hps.property_sale_id = property_sales.id AND hps.user_id = ? AND hps.deleted_at IS NULL)", *userID)
	}

	// Get count of property sales with new videos
	propertySaleQuery.Count(&propertySaleCount)

	// Get property sales with videos (limit to 50 for performance)
	var propertySales []models.PropertySale
	propertySaleQuery.Limit(50).Find(&propertySales)

	// Extract video URLs from property sales
	for _, ps := range propertySales {
		if len(ps.Videos) > 0 {
			for i, videoURL := range ps.Videos {
				unseenPropertySaleVideos = append(unseenPropertySaleVideos, struct {
					ID         uint
					VideoURL   string
					VideoIndex int
					CreatedAt  time.Time
				}{
					ID:         ps.ID,
					VideoURL:   videoURL,
					VideoIndex: i,
					CreatedAt:  ps.CreatedAt,
				})
			}
		}
	}

	// Total unseen count (rent + sale)
	totalUnseenCount := unseenCount + int64(len(unseenPropertySaleVideos))

	// Get newest unseen video for preview (for animated icon)
	var newestVideoPreviewURL string
	var newestVideoThumbnailURL string
	var newestVideoID interface{}

	// Find the newest video from either rent or sale videos
	var newestRentVideo models.Video
	if len(unseenVideoIDs) > 0 {
		storage.DB.Where("id IN ?", unseenVideoIDs).
			Order("created_at DESC").
			First(&newestRentVideo)
	}

	newestPropertySaleVideo := struct {
		ID         uint
		VideoURL   string
		VideoIndex int
		CreatedAt  time.Time
	}{}
	if len(unseenPropertySaleVideos) > 0 {
		// Sort by CreatedAt descending and get first
		for _, psVideo := range unseenPropertySaleVideos {
			if newestPropertySaleVideo.ID == 0 || psVideo.CreatedAt.After(newestPropertySaleVideo.CreatedAt) {
				newestPropertySaleVideo = psVideo
			}
		}
	}

	// Compare and pick the newest
	if newestRentVideo.ID > 0 && (newestPropertySaleVideo.ID == 0 || newestRentVideo.CreatedAt.After(newestPropertySaleVideo.CreatedAt)) {
		newestVideoPreviewURL = newestRentVideo.VideoURL
		newestVideoThumbnailURL = newestRentVideo.ThumbnailURL
		newestVideoID = newestRentVideo.ID
	} else if newestPropertySaleVideo.ID > 0 {
		newestVideoPreviewURL = newestPropertySaleVideo.VideoURL
		newestVideoThumbnailURL = "" // Property sale videos don't have thumbnails stored separately
		newestVideoID = fmt.Sprintf("%d_%d", newestPropertySaleVideo.ID, newestPropertySaleVideo.VideoIndex)
	}

	// Build response with preview info
	response := iris.Map{
		"success":          true,
		"has_unseen":       totalUnseenCount > 0,
		"unseen_count":     totalUnseenCount,
		"unseen_video_ids": unseenVideoIDs,
		"last_viewed_at":   lastViewedAt,
	}

	// Add preview video info if there are unseen videos (for animated tab icon)
	if totalUnseenCount > 0 && newestVideoPreviewURL != "" {
		response["newest_video_preview"] = iris.Map{
			"video_url":     newestVideoPreviewURL,
			"thumbnail_url": newestVideoThumbnailURL,
			"video_id":      newestVideoID,
		}
	}

	ctx.JSON(response)
}

// MarkAllVideosAsViewed marks that the user has visited the videos tab
// This clears the unseen badge for the user
func MarkAllVideosAsViewed(ctx iris.Context) {
	// Get user ID or device ID
	var userID *uint
	var deviceID *string

	// Try to get userID from context values
	if uidValue := ctx.Values().Get("userID"); uidValue != nil {
		if uid, ok := uidValue.(uint); ok && uid > 0 {
			userID = &uid
		}
	}

	// Fallback: Try to get from JWT claims
	if userID == nil {
		if claims := jsonWT.Get(ctx); claims != nil {
			if accessToken, ok := claims.(*utils.AccessToken); ok && accessToken.ID > 0 {
				uid := accessToken.ID
				userID = &uid
			}
		}
	}

	// Get device ID from request body
	var input struct {
		DeviceID  string `json:"device_id"`
		ViewedAt  string `json:"viewed_at"`
	}
	ctx.ReadJSON(&input)
	
	if input.DeviceID != "" {
		deviceID = &input.DeviceID
	}

	// Validate we have at least one identifier
	if userID == nil && (deviceID == nil || *deviceID == "") {
		ctx.StatusCode(iris.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "User ID or Device ID required"})
		return
	}

	viewedAt := time.Now()
	if input.ViewedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, input.ViewedAt); err == nil {
			viewedAt = parsed
		}
	}

	// Update or create a VideoFeedHistory record to mark tab visit
	if userID != nil {
		// For authenticated users, update the most recent video's feed history
		// or create a dummy entry to mark tab visit
		var latestVideo models.Video
		if err := storage.DB.Order("created_at DESC").First(&latestVideo).Error; err == nil {
			history := models.VideoFeedHistory{
				UserID:          *userID,
				VideoID:         latestVideo.ID,
				LastDeliveredAt: viewedAt,
			}
			storage.DB.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}, {Name: "video_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"last_delivered_at"}),
			}).Create(&history)
		}
	}

	// For device-based tracking, we use video_views table
	// The last view timestamp will be used to determine unseen videos

	ctx.JSON(iris.Map{
		"success":   true,
		"message":   "Videos marked as viewed",
		"viewed_at": viewedAt,
	})
}

// GetTotalVideoCount returns the total number of active videos
// Used by the frontend to determine if there are any videos at all
func GetTotalVideoCount(ctx iris.Context) {
	var totalCount int64

	storage.DB.Model(&models.Video{}).
		Joins("LEFT JOIN properties ON videos.property_id = properties.id AND properties.deleted_at IS NULL").
		Where("properties.id IS NOT NULL AND COALESCE(properties.is_active, ?) = ?", true, true).
		Where("(videos.status IS NULL OR LOWER(videos.status) <> ?)", "rejected").
		Where("COALESCE(videos.is_flagged, ?) = ?", false, false).
		Count(&totalCount)

	ctx.JSON(iris.Map{
		"success":     true,
		"total_count": totalCount,
	})
}

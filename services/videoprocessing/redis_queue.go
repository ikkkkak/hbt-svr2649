package videoprocessing

import (
	"os"
	"strings"

	"apartments-clone-server/storage"
)

// redisQueueEnabled: the Redis job queues are OFF unless VIDEO_REDIS_QUEUE=true.
//
// With a single server instance they add nothing (jobs run in-process when the
// queue is unavailable), and the idle workers' BRPOP polling — every 5 s per
// worker, all day — alone exceeded the Upstash plan's 500k request limit, which
// then broke every other Redis user. Enable only for multi-instance deploys.
func redisQueueEnabled() bool {
	return storage.Redis != nil && strings.EqualFold(strings.TrimSpace(os.Getenv("VIDEO_REDIS_QUEUE")), "true")
}

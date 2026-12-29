package server

import (
	"encoding/json"
	"net/http"
	"runtime"
	"time"

	"github.com/gin-gonic/gin"
)

// Runtime diagnostics remain administrator-only and expose no paths or tokens.
// 结果缓存 5s，避免前端频繁轮询 metrics 触发 runtime.ReadMemStats 停顿和重复 COUNT 查询。
func (a *App) adminMetrics(c *gin.Context) {
	const cacheKey = "admin:metrics"
	if raw, ok := a.imgMeta.Get(cacheKey); ok {
		c.Data(http.StatusOK, "application/json", raw)
		return
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	movies := 0
	for _, status := range []string{"success", "manual", "pending", "incompatible"} {
		count, err := a.db.CountByStatus(status)
		if err != nil {
			c.JSON(500, gin.H{"error": "metrics unavailable"})
			return
		}
		movies += count
	}
	users, err := a.db.Users()
	if err != nil {
		c.JSON(500, gin.H{"error": "metrics unavailable"})
		return
	}
	libraries, err := a.db.Libraries()
	if err != nil {
		c.JSON(500, gin.H{"error": "metrics unavailable"})
		return
	}
	body, err := json.Marshal(gin.H{
		"uptime_seconds": int64(time.Since(a.startAt).Seconds()), "goroutines": runtime.NumGoroutine(),
		"heap_alloc": memory.HeapAlloc, "heap_inuse": memory.HeapInuse, "sys": memory.Sys, "num_gc": memory.NumGC,
		"movies": movies, "users": len(users), "libraries": len(libraries), "cache_stats": a.cache.Stats(),
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "metrics unavailable"})
		return
	}
	a.imgMeta.Set(cacheKey, body, 5*time.Second)
	c.Data(http.StatusOK, "application/json", body)
}

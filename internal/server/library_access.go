package server

import (
	"strconv"

	"emby-go/internal/store"
	"github.com/gin-gonic/gin"
)

// Check identities before DTO/image caches and before reading any source file.
// Aggregate listings use the same boundary in SQL, before counting/pagination.
// canAccessItem 检查当前用户（由 a.db 绑定）是否可访问给定条目标识。
// 支持外部媒体库 id、数字影片 id、R18 id、TV id、分段 id、实体 id 与合集 id；
// 空值或 "0" 视为放行（由后续 handler 判定）。数字影片仅查询所属库 id（带缓存），不读整行。
// raw 为路由或查询中的原始 id 字符串，返回是否有访问权限。
func (a *App) canAccessItem(raw string) bool {
	if raw == "" || raw == "0" {
		return true
	}
	if lib, _, ok := parseR18ItemID(raw); ok {
		return a.db.CanAccessLibrary(lib)
	}
	if _, lib, _, _, ok := store.ParseTVID(raw); ok {
		return a.db.CanAccessLibrary(lib)
	}
	if id, _, ok := parseVirtualPartID(raw); ok {
		return a.db.CanAccessMovie(id)
	}
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if lib, ok := parseLibraryExternal(id); ok {
			return a.db.CanAccessLibrary(lib)
		}
		// 只取所属库 id（有缓存），避免权限检查读整行 42 列并解析全部 JSON 字段。
		if lib, ok := a.db.MovieLibraryID(id); ok {
			return a.db.CanAccessLibrary(lib)
		}
		return a.db.CanAccessLibrary(id)
	}
	if kind, name, ok := entityKind(raw); ok {
		exists, err := a.db.EntityExists(kind, name)
		return err == nil && exists
	}
	if name, ok := parseBoxsetID(raw); ok {
		count, _, err := a.db.CollectionSummary(name)
		return err == nil && count > 0
	}
	// Unknown identities remain the responsibility of their typed handler.
	return true
}

// requireLibraryAccess 是 Emby 路由的库访问权限中间件。
// 校验路径 uid、查询 UserId、目标 id/SeriesId 与 ParentId 均在当前用户授权范围内；
// 任一不满足即以 404 终止请求，避免向客户端泄露不可见条目的存在性。
// c 为当前 Gin 请求上下文。
func (a *App) requireLibraryAccess(c *gin.Context) {
	a = a.forRequest(c)
	// Do not populate Gin's query cache: the season/episode adapters rewrite
	// RawQuery before dispatching to the common browsing handler.
	paramUID := c.Param("uid")
	userIDStr := strconv.FormatInt(a.db.UserID(), 10)
	if paramUID != "" && paramUID != userIDStr {
		c.AbortWithStatusJSON(404, gin.H{"error": "user not found"})
		return
	}
	itemID := c.Param("id")
	query := c.Request.URL.Query()
	if uid := query.Get("UserId"); uid != "" && uid != userIDStr {
		c.AbortWithStatusJSON(404, gin.H{"error": "user not found"})
		return
	}
	if !a.canAccessItem(itemID) || !a.canAccessItem(query.Get("SeriesId")) {
		c.AbortWithStatusJSON(404, gin.H{"error": "item not found"})
		return
	}
	parent := query.Get("ParentId")
	lib, _ := parseParentScope(parent)
	if lib > 0 {
		if !a.db.CanAccessLibrary(lib) {
			c.AbortWithStatusJSON(404, gin.H{"error": "parent not found"})
			return
		}
	} else if !a.canAccessItem(parent) {
		c.AbortWithStatusJSON(404, gin.H{"error": "parent not found"})
		return
	}
	c.Next()
}

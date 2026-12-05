---
kind: issue
title: 图片缓存预算与管理端列表响应精简
type: ff
status: closed
created: 2026-12-05
---

- 图片字节 LRU 增加单条 2 MiB、总 payload 128 MiB 上限，保留最多 512 条。替换、过期、删除、匹配删除、清空和 LRU 淘汰都会维护 payload 计数。超限条目不缓存，原图片请求仍正常返回。
- 管理端列表增加 `fields=wall` 精简投影。React 媒体墙、全局搜索和成功条数请求使用该模式，保留卡片、图片标签、播放和用户状态所需数据。省略参数继续返回完整影片 DTO。
- 改动：`internal/cache/`、`internal/server/admin.go`、图片缓存初始化与测试、React 列表解析和调用、`docs/README.md`。
- 验证：定向缓存与服务端图片/列表用例、scanner 全包、前端 262 项单测、类型检查、Go 构建与 vet、React 正式嵌入构建、`git diff --check` 通过。列表回归确认默认完整响应、条目顺序、总数、图片标签和用户状态兼容，并断言大详情字段下精简响应更小。完整服务端测试未运行。
- 验证记录：曾误运行全量 `go test ./internal/cache`，其中 `TestRedisBehavior` 会清理本机 Redis DB15。测试未使用详细输出，是否连上 Redis 或实际清理无法确认。后续只运行了匹配 `TestMemory` 的缓存测试。
- CodeStable：`docs/README.md` 已记录可选列表参数与图片缓存边界。React Epic 的完整 DTO 默认兼容边界保持成立，无 Project Spec 需要同步。

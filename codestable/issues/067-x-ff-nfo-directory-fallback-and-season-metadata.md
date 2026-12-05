---
kind: issue
title: NFO 目录回退与 Season 元数据加载
type: ff
status: closed
created: 2026-12-05
---

普通影片扫描增加同目录 `movie.nfo` 回退，虚拟 Season 条目从季目录读取 `season.nfo`。回退保持同名和 CD NFO 优先级，电视剧路径不使用 `movie.nfo`，坏 NFO 仍保留旧索引并重试。已有非电视剧来源首次纳入该指纹依赖时会重处理一次。

- 改动：`internal/scanner/` — 指纹纳入适用回退、目录 NFO 变更定向刷新及损坏/缺失重试回归。
- 改动：`internal/server/television.go` — Season DTO 加载非空季字段；增加初次读取、文件更新、损坏回退与诊断回归。
- 文档：`docs/README.md` 描述电影和 Season NFO 约定；更新 `015-o-ff-nfo-only-scan.md` 的当前扫描依赖说明。
- 验证：scanner 全包（含目录回退增量变化）、`TestTelevision`、NFO 全包、相关 `go vet`、`go build ./...` 与 `git diff --check` 通过。服务端全包测试在 R18 测试 SQLite `FlushFileBuffers` 阻塞后超过 3 分钟超时。
- codestable：已同步 `docs/README.md` 与 `015-o-ff-nfo-only-scan.md`，没有 Project Spec 需要同步。

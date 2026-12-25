//go:build embedui

package server

import (
	"embed"
	"io/fs"
)

//go:embed web_dist
var embeddedWebUI embed.FS

// staticWebUIFS 包装编译期不可变的嵌入静态资源文件系统，用于开启元数据与 SHA-256 预计算缓存。
type staticWebUIFS struct {
	fs.FS
}

// isStaticEmbeddedWebUI 标记该文件系统为编译期不可变资源，允许运行时安全缓存哈希与清单。
func (staticWebUIFS) isStaticEmbeddedWebUI() bool {
	return true
}

// loadWebUIAssets 加载通过 go:embed 嵌入到二进制中的前端构建产物。
func loadWebUIAssets() fs.FS {
	files, err := fs.Sub(embeddedWebUI, "web_dist")
	if err != nil {
		panic(err)
	}
	return staticWebUIFS{FS: files}
}

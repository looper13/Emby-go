package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"emby-go/internal/mediaassets"
	"emby-go/internal/store"
)

// 管理端单条详情：媒体墙详情抽屉的数据源。
//
// 只读，不含编辑/收藏/标记已看。技术参数复用 streamsFor()（主文件读 NFO、
// 分段读各自 mediainfo.json），演员复用 db.Actors()，不重复实现解析逻辑。

// detailFile 一个媒体文件（主文件或分段）的展示信息。
type detailFile struct {
	Index     int     `json:"index"` // 1 = 主文件，2..n = 分段
	Path      string  `json:"path"`
	Name      string  `json:"name"`
	Role      string  `json:"role"` // main / part
	Size      int64   `json:"size"`
	MediaInfo string  `json:"mediainfo_path,omitempty"`
	Streams   []gin.H `json:"streams"`
	Probed    bool    `json:"probed"`
}

// detailActor 演员及其头像可用性（前端据此决定显示头像还是首字母占位）。
type detailActor struct {
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url,omitempty"`
	ImageTag  string `json:"image_tag,omitempty"`
	HasImage  bool   `json:"has_image"`
	Favorite  bool   `json:"favorite"`
}

// episodeVersion describes one selectable movie source or television episode version.
// ID owns playback routes, while MediaSourceID distinguishes STRM files sharing one movie ID.
type episodeVersion struct {
	ID            int64  `json:"id"`
	MediaSourceID string `json:"media_source_id"`
	Name          string `json:"name"`
	Container     string `json:"container"`
	Playable      bool   `json:"playable"`
}

// adminItemDetail returns the detail-page metadata and currently available playback versions.
// c supplies the authorized numeric item route and receives the JSON response or a not-found error.
func (a *App) adminItemDetail(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	movie = a.movieArtwork(movie)
	if mediaassets.LocalTrailer(movie.SourcePath, movie.OutputDir) != "" {
		movie.TrailerURL = "/Videos/" + strconv.FormatInt(movie.ID, 10) + "/trailer.mp4"
	}
	movie, playable := currentMovieSource(movie, movie.SourcePath)
	versions := []episodeVersion{}
	if movie.Television != nil {
		if siblings, err := a.db.TVEpisodeVersions(movie.ID); err == nil {
			for _, sibling := range siblings {
				current, available := currentMovieSource(sibling, sibling.SourcePath)
				versions = append(versions, episodeVersion{
					ID: sibling.ID, MediaSourceID: "mediasource_" + strconv.FormatInt(sibling.ID, 10),
					Name: filepath.Base(sibling.SourcePath), Container: current.SourceContainer, Playable: sibling.IsVisible() && available,
				})
			}
		}
	} else if len(movie.AlternateVersions) > 0 {
		// Each movie version keeps the logical movie ID so watch data belongs to the same item.
		versions = append(versions, episodeVersion{
			ID: movie.ID, MediaSourceID: "mediasource_" + strconv.FormatInt(movie.ID, 10),
			Name: filepath.Base(movie.SourcePath), Container: movie.SourceContainer, Playable: movie.IsVisible() && playable,
		})
		for _, version := range movie.AlternateVersions {
			current, available := currentMovieSource(movie, version.Path)
			name := version.Name
			if name == "" {
				name = filepath.Base(version.Path)
			}
			versions = append(versions, episodeVersion{
				ID: movie.ID, MediaSourceID: alternateMediaSourceID(version.Path),
				Name: name, Container: current.SourceContainer, Playable: movie.IsVisible() && available,
			})
		}
	}
	paths := append([]string{movie.SourcePath}, movie.AdditionalParts...)
	files := make([]detailFile, 0, len(paths))
	for i, path := range paths {
		streams, probed := a.detailStreams(movie, path, i == 0)
		a.enableDetailTracks(c, movie, path)
		id := strconv.FormatInt(movie.ID, 10)
		if i > 0 {
			id = "part-" + id + "-" + strconv.Itoa(i+1)
		}
		source := a.detailSource(gin.H{"Id": "mediasource_" + id, "MediaStreams": streams}, movie, id, path, c)
		streams, _ = source["MediaStreams"].([]gin.H)
		file := detailFile{
			Index: i + 1, Path: path, Name: filepath.Base(path),
			Role: "part", Streams: streams, Probed: probed,
		}
		if i == 0 {
			file.Role = "main"
			// 主文件体积取探测写入 NFO 的 <fileinfo><size>：.strm 本身只有几十字节，
			// 对用户没有意义；探测前的回退值是 .strm 的真实大小。
			if _, size := a.nfoFileInfo(movie); size > 0 {
				file.Size = size
			} else {
				file.Size = fileSize(path)
			}
		} else {
			file.MediaInfo = mediaInfoPath(path)
			file.Size = fileSize(path)
			if raw, ok := readMediaInfoFile(path); ok {
				if info, err := infoFromMediaInfo(raw); err == nil && info.SizeBytes > 0 {
					file.Size = info.SizeBytes
				}
			}
		}
		files = append(files, file)
		if value, exists := c.Get("detailTracks:" + path); exists {
			snapshot := value.(trackSnapshot)
			if snapshot.probed {
				files[len(files)-1].Probed = true
			}
			if snapshot.size > 0 {
				files[len(files)-1].Size = snapshot.size
			}
		}
	}

	actors := make([]detailActor, 0, 8)
	if list, err := a.db.Actors(movie.ID); err == nil {
		for _, actor := range list {
			item := detailActor{Name: actor.Name, AvatarURL: actor.AvatarURL, Favorite: a.db.ItemFavorite(entityId("Person", actor.Name))}
			if path, tag := a.personAvatar(actor.Name); path != "" {
				item.HasImage, item.ImageTag = true, tag
			}
			actors = append(actors, item)
		}
	}

	libraryName := ""
	if lib, err := a.db.Library(movie.LibraryID); err == nil {
		libraryName = lib.Name
	}
	data, _ := a.db.DataFor([]int64{movie.ID})
	userData, hasUserData := data[movie.ID]

	c.JSON(http.StatusOK, gin.H{
		"movie":        movie,
		"versions":     versions,
		"playable":     movie.IsVisible() && (playable || hasPlayableEpisodeVersion(versions)),
		"images":       a.movieImageInfo(movie),
		"library_name": libraryName,
		"userdata":     userData,
		"has_userdata": hasUserData,
		"files":        files,
		"actors":       actors,
		"modified_at":  modifiedAt(movie.SourcePath),
	})
}

// hasPlayableEpisodeVersion reports whether versions contains at least one currently playable source.
// versions is the detail-page inventory, including unavailable files retained until the next scan.
func hasPlayableEpisodeVersion(versions []episodeVersion) bool {
	for _, version := range versions {
		if version.Playable {
			return true
		}
	}
	return false
}

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return info.Size()
	}
	return 0
}

// modifiedAt 返回 .strm 的最后修改时间（RFC3339）；取不到返回空串。
func modifiedAt(path string) string {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime().Format(time.RFC3339)
	}
	return ""
}

// detailStreams 返回某个媒体文件的流信息与「是否已探测」。
//
// 主文件的「已探测」以 NFO 是否有 <streamdetails> 为准；分段以是否存在自己的
// mediainfo.json 为准——分段没有缓存时 streamsFor 会回退主文件 NFO，
// 那不是分段的探测结果，必须报未探测，否则页面会把主文件参数标成分段的。
func (a *App) detailStreams(movie store.Movie, path string, primary bool) ([]gin.H, bool) {
	if !primary {
		file, ok := readMediaInfoFile(path)
		if !ok {
			return nil, false
		}
		info, err := infoFromMediaInfo(file)
		if err != nil {
			return nil, false
		}
		streams := buildStreams(streamDetailsFromProbe(info))
		return streams, len(streams) > 0
	}
	streams, _ := a.streamsFor(movie, path)
	return streams, a.nfoProbed(movie)
}

// nfoProbed 判断影片主文件是否已被探测（NFO 里有可用的 <streamdetails>）。
// 复用 nfoEntry 的进程内缓存：详情页此前在本文件里再读一遍 NFO（XML 解析 + 读盘）。
func (a *App) nfoProbed(movie store.Movie) bool {
	return a.nfoEntry(movie).probed
}

package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"emby-go/internal/bif"
	"emby-go/internal/librarywatch"

	"github.com/gin-gonic/gin"
)

func (a *App) users(c *gin.Context) {
	users := []gin.H{}
	if !strings.EqualFold(c.Query("IsHidden"), "true") && !strings.EqualFold(c.Query("IsDisabled"), "true") && !strings.EqualFold(c.Query("IsGuest"), "true") {
		all, _ := a.db.Users()
		current, _ := a.db.User(a.db.UserID())
		for _, user := range all {
			if !user.Disabled && (current.Administrator || current.ID == user.ID) {
				users = append(users, (&App{appState: a.appState, db: a.db.ForUser(user.ID)}).userDto())
			}
		}
	}
	c.JSON(http.StatusOK, users)
}

func (a *App) virtualFolders(c *gin.Context) {
	folders, err := a.virtualFolderItems()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, folders)
}

func (a *App) virtualFoldersQuery(c *gin.Context) {
	folders, err := a.virtualFolderItems()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	start, _ := strconv.Atoi(c.DefaultQuery("StartIndex", "0"))
	if start < 0 {
		start = 0
	}
	total := len(folders)
	limit, err := strconv.Atoi(c.DefaultQuery("Limit", strconv.Itoa(total)))
	if err != nil || limit < 0 {
		limit = total
	}
	pageStart := min(start, total)
	pageEnd := pageStart + min(limit, total-pageStart)
	c.JSON(http.StatusOK, gin.H{"Items": folders[pageStart:pageEnd], "TotalRecordCount": total, "StartIndex": start})
}

func (a *App) virtualFolderItems() ([]gin.H, error) {
	libraries, err := a.db.UserLibraries()
	if err != nil {
		return nil, err
	}
	folders := make([]gin.H, 0, len(libraries))
	cfg := a.configSnapshot()
	for _, library := range libraries {
		id := externalLibraryID(library.ID)
		if !library.IsDirectory() {
			folders = append(folders, gin.H{"Name": library.Name, "Locations": []string{}, "CollectionType": library.CollectionType(), "ItemId": id, "Id": id, "LibraryOptions": gin.H{"ContentType": library.CollectionType(), "PathInfos": []gin.H{}, "EnableRealtimeMonitor": false}})
			continue
		}
		paths := library.DirectoryPaths()
		pathInfos := make([]gin.H, 0, len(paths))
		for _, path := range paths {
			pathInfos = append(pathInfos, gin.H{"Path": path})
		}
		folders = append(folders, gin.H{
			"Name": library.Name, "Locations": paths,
			"CollectionType": library.CollectionType(), "ItemId": id, "Id": id,
			"LibraryOptions": gin.H{
				"ContentType": library.CollectionType(), "PathInfos": pathInfos,
				"EnableRealtimeMonitor":        !cfg.DisableLibraryMonitor && cfg.MonitorMode() == librarywatch.ModeRealtime,
				"EnableChapterImageExtraction": false, "ExtractChapterImagesDuringLibraryScan": false,
			},
		})
	}
	return folders, nil
}

func (a *App) mediaFolders(c *gin.Context) {
	items := []gin.H{}
	// Libraries have no hidden-folder flag; disabled libraries are not hidden ones.
	if !strings.EqualFold(c.Query("IsHidden"), "true") {
		libraries, err := a.db.UserLibraries()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for _, library := range libraries {
			items = append(items, a.collectionFolderDTO(library))
		}
	}
	c.JSON(http.StatusOK, gin.H{"Items": items, "TotalRecordCount": len(items)})
}

func (a *App) specialFeatures(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	rawID := c.Param("id")
	if strings.HasPrefix(rawID, "r18-") {
		if _, _, ok := a.r18CompatVideo(c); ok {
			c.JSON(200, []gin.H{})
		}
		return
	}
	valid := false
	if strings.HasPrefix(rawID, "tv-") {
		episodes, err := a.db.TVFolderEpisodes(rawID)
		_, count, _ := televisionFolderMovie(rawID, episodes)
		valid = err == nil && count > 0
	} else {
		_, err := a.resolveUserMedia(rawID)
		valid = err == nil
	}
	if !valid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	// Extras are not indexed. Season-zero episodes remain in the TV hierarchy.
	c.JSON(http.StatusOK, []gin.H{})
}

// ThumbnailSet describes timeline preview frames, not poster/backdrop images.
// Generated BIF sidecars expose their timestamps here. Movies without a valid
// sidecar retain the empty-set response used by older clients.
func (a *App) thumbnailSet(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		if _, _, ok := a.r18CompatVideo(c); ok {
			c.JSON(200, gin.H{"AspectRatio": 0.0, "Thumbnails": []gin.H{}})
		}
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	part := 0
	if err != nil {
		var ok bool
		id, part, ok = parseVirtualPartID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
	}
	movie, err := a.db.Movie(id)
	if err != nil || !movie.IsVisible() || (part > 0 && part-2 >= len(movie.AdditionalParts)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	metadata, err := bif.ReadMetadata(movieBIFPath(movie))
	if err != nil || len(metadata.Timestamps) == 0 {
		c.JSON(http.StatusOK, gin.H{"AspectRatio": 0.0, "Thumbnails": []gin.H{}})
		return
	}
	thumbnails := make([]gin.H, 0, len(metadata.Timestamps))
	for _, timestamp := range metadata.Timestamps {
		thumbnails = append(thumbnails, gin.H{
			"PositionTicks": int64(timestamp) * 10000,
			"ImageTag":      "bif",
		})
	}
	c.JSON(http.StatusOK, gin.H{"AspectRatio": metadata.AspectRatio, "Thumbnails": thumbnails})
}

func (a *App) tagsList(c *gin.Context)        { a.catalogList(c, "Tag") }
func (a *App) studios(c *gin.Context)         { a.catalogList(c, "Studio") }
func (a *App) persons(c *gin.Context)         { a.catalogList(c, "Person") }
func (a *App) years(c *gin.Context)           { a.catalogList(c, "Year") }
func (a *App) officialRatings(c *gin.Context) { a.catalogList(c, "OfficialRating") }

func (a *App) catalogList(c *gin.Context, kind string) {
	a.catalogItems(c, []string{kind}, false)
}

func (a *App) catalogItems(c *gin.Context, kinds []string, entityQuery bool) {
	if !validFavoriteQuery(c) {
		return
	}
	libraryID, collection := parseParentScope(c.Query("ParentId"))
	parent := strings.TrimSpace(c.Query("ParentId"))
	if parent != "" && parent != "0" && libraryID == 0 && collection == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "parent not found"})
		return
	}
	if libraryID != 0 {
		if _, err := a.db.Library(libraryID); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "parent not found"})
			return
		}
	}
	start, _ := strconv.Atoi(c.DefaultQuery("StartIndex", "0"))
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "1000"))
	if start < 0 {
		start = 0
	}
	if limit < 1 || limit > 1000 {
		limit = 1000
	}
	// Only Movie/Video exist in this library model. Do not offer movie-derived
	// filters when a client explicitly browses an unsupported media type.
	if !entityQuery && !catalogIncludesMovies(c) {
		a.emptyItems(c)
		return
	}
	term := strings.ToLower(strings.TrimSpace(c.Query("SearchTerm")))
	prefix := strings.ToLower(c.Query("NameStartsWith"))
	minimum := strings.ToLower(c.Query("NameStartsWithOrGreater"))
	maximum := strings.ToLower(c.Query("NameLessThan"))
	desc := strings.EqualFold(c.Query("SortOrder"), "Descending")
	key := responseKey("catalog-favorites", a.cacheScope(libraryID), kinds, collection, start, limit, term, prefix, minimum, maximum, desc, c.Query("EnableImages"), a.db.ActorVersion(), a.db.ItemFavoriteVersion(), favoriteFilter(c), c.Query("Filters"), c.Query("ExcludeItemTypes"), entityQuery)
	a.cachedResponse(c, key, 30*time.Second, func() ([]byte, error) {
		type entry struct{ name, kind string }
		filtered := []entry{}
		for _, kind := range kinds {
			var names []string
			var err error
			if kind == "Person" {
				names, err = a.db.Persons(libraryID, collection)
			} else {
				names, err = a.db.CatalogNames(kind, libraryID, collection)
			}
			if err != nil {
				return nil, err
			}
			for _, name := range names {
				if strings.TrimSpace(name) == "" {
					continue
				}
				if !matchesFavorite(c, a.db.ItemFavorite(entityId(kind, name))) {
					continue
				}
				if entityQuery {
					excluded := false
					for _, typ := range splitQueryTypes(c.Query("ExcludeItemTypes")) {
						excluded = excluded || strings.EqualFold(typ, kind)
					}
					if excluded {
						continue
					}
				}
				lower := strings.ToLower(name)
				if (term == "" || strings.Contains(lower, term)) && (prefix == "" || strings.HasPrefix(lower, prefix)) && (minimum == "" || lower >= minimum) && (maximum == "" || lower < maximum) {
					filtered = append(filtered, entry{name, kind})
				}
			}
		}
		sort.Slice(filtered, func(i, j int) bool {
			left, right := strings.ToLower(filtered[i].name), strings.ToLower(filtered[j].name)
			if filtered[i].kind == "Year" && filtered[j].kind == "Year" {
				ly, _ := strconv.Atoi(left)
				ry, _ := strconv.Atoi(right)
				if ly != ry {
					if desc {
						return ly > ry
					}
					return ly < ry
				}
			}
			if left == right {
				left, right = filtered[i].name+filtered[i].kind, filtered[j].name+filtered[j].kind
			}
			if desc {
				return left > right
			}
			return left < right
		})
		total := len(filtered)
		pageStart := min(start, total)
		pageEnd := pageStart + min(limit, total-pageStart)
		images := !strings.EqualFold(c.Query("EnableImages"), "false")
		people := []string{}
		if images {
			for _, value := range filtered[pageStart:pageEnd] {
				if value.kind == "Person" {
					people = append(people, value.name)
				}
			}
		}
		personTags := map[string]string{}
		if len(people) > 0 {
			var err error
			personTags, err = a.personImageTags(c.Request.Context(), people)
			if err != nil {
				return nil, err
			}
		}
		items := make([]gin.H, 0, pageEnd-pageStart)
		for _, value := range filtered[pageStart:pageEnd] {
			name, kind := value.name, value.kind
			item := gin.H{"Name": name}
			switch kind {
			case "Year":
				item["Id"] = name
			case "Person":
				item = a.namedItem(kind, name, false)
				if tag := personTags[name]; tag != "" {
					item["ImageTags"] = gin.H{"Primary": tag}
				}
			case "Studio", "Genre", "Tag":
				item = a.namedItem(kind, name, images)
			}
			items = append(items, item)
		}
		return json.Marshal(gin.H{"Items": items, "TotalRecordCount": total, "StartIndex": start})
	})
}

func catalogIncludesMovies(c *gin.Context) bool {
	for _, kind := range splitQueryTypes(c.Query("ExcludeItemTypes")) {
		if strings.EqualFold(kind, "Movie") || strings.EqualFold(kind, "Video") {
			return false
		}
	}
	include := splitQueryTypes(c.Query("IncludeItemTypes"))
	if len(include) > 0 {
		found := false
		for _, kind := range include {
			if strings.EqualFold(kind, "Movie") || strings.EqualFold(kind, "Video") {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	media := splitQueryTypes(c.Query("MediaTypes"))
	if len(media) > 0 {
		for _, kind := range media {
			if strings.EqualFold(kind, "Video") {
				return true
			}
		}
		return false
	}
	return true
}

package handler

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/go-music-api/service"
	"github.com/guohuiyuan/music-lib/model"
)

// 搜索等待上限的缺省值与硬边界。
const (
	defaultSearchTimeoutMS = 3000
	maxSearchTimeoutMS     = 30000
)

// Source status values reported in the aggregated response.
const (
	sourceStatusOK      = "ok"
	sourceStatusEmpty   = "empty"
	sourceStatusError   = "error"
	sourceStatusTimeout = "timeout"
)

// SourceStatus 描述单个平台在一次聚合搜索中的执行结果。
type SourceStatus struct {
	Source string `json:"source"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// SearchLookups 聚合一次搜索所需的各平台查找函数，按搜索类型分别取工厂函数。
// 抽成结构体是为了在测试中注入可控的假实现，避免发起真实网络请求。
type SearchLookups struct {
	Song     func(source string) service.SearchFunc
	Playlist func(source string) service.SearchPlaylistFunc
	Album    func(source string) service.SearchPlaylistFunc
}

// DefaultSearchLookups 返回对接 service 工厂的生产实现。
func DefaultSearchLookups() SearchLookups {
	return SearchLookups{
		Song:     service.GetSearchFunc,
		Playlist: service.GetPlaylistSearchFunc,
		Album:    service.GetAlbumSearchFunc,
	}
}

// searchLookups 是 handler 内部使用的查找入口；测试可在同包内替换。
var searchLookups = DefaultSearchLookups()

// searchAggregator 保存一次请求内所有平台共享的聚合状态。
// 所有字段都通过 mu 保护，保证同一请求内各平台并发写入互不覆盖；
// 该结构体每次请求新建，不持有任何跨请求状态。
type searchAggregator struct {
	mu        sync.Mutex
	songs     []model.Song
	playlists []model.Playlist
	albums    []model.Playlist
	statuses  map[string]*SourceStatus
}

func newSearchAggregator(sources []string) *searchAggregator {
	statuses := make(map[string]*SourceStatus, len(sources))
	for _, src := range sources {
		statuses[src] = &SourceStatus{Source: src, Status: sourceStatusTimeout}
	}
	// 初始化为非 nil 切片，保证响应中的 songs/playlists/albums 始终序列化为 [] 而非 null。
	return &searchAggregator{
		songs:     make([]model.Song, 0),
		playlists: make([]model.Playlist, 0),
		albums:    make([]model.Playlist, 0),
		statuses:  statuses,
	}
}

func (a *searchAggregator) record(src, status, errText string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.statuses[src] = &SourceStatus{Source: src, Status: status, Error: errText}
}

func (a *searchAggregator) appendSongs(src string, songs []model.Song) {
	for i := range songs {
		songs[i].Source = src
	}
	a.mu.Lock()
	a.songs = append(a.songs, songs...)
	a.mu.Unlock()
}

func (a *searchAggregator) appendPlaylists(src string, playlists []model.Playlist) {
	for i := range playlists {
		playlists[i].Source = src
	}
	a.mu.Lock()
	a.playlists = append(a.playlists, playlists...)
	a.mu.Unlock()
}

func (a *searchAggregator) appendAlbums(src string, albums []model.Playlist) {
	for i := range albums {
		albums[i].Source = src
	}
	a.mu.Lock()
	a.albums = append(a.albums, albums...)
	a.mu.Unlock()
}

// snapshot 在等待上限到达后输出不可再变的响应数据。
// 晚到的 goroutine 即使继续调用 record/append，也不会进入已返回的切片：
// record 只更新内部 map（snapshot 已复制成新切片），append 写入的是新底层数组。
func (a *searchAggregator) snapshot(sources []string) ([]model.Song, []model.Playlist, []model.Playlist, []SourceStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()

	songs := make([]model.Song, len(a.songs))
	copy(songs, a.songs)
	playlists := make([]model.Playlist, len(a.playlists))
	copy(playlists, a.playlists)
	albums := make([]model.Playlist, len(a.albums))
	copy(albums, a.albums)

	statuses := make([]SourceStatus, 0, len(sources))
	for _, src := range sources {
		if item, ok := a.statuses[src]; ok {
			statuses = append(statuses, *item)
		}
	}
	return songs, playlists, albums, statuses
}

// parseSearchTimeout 解析 timeout_ms 参数：
// 缺省或非法（非数字、非正数）取 3000ms，超过 30000ms 按 30000ms 处理。
func parseSearchTimeout(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultSearchTimeoutMS * time.Millisecond
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return defaultSearchTimeoutMS * time.Millisecond
	}
	if value > maxSearchTimeoutMS {
		value = maxSearchTimeoutMS
	}
	return time.Duration(value) * time.Millisecond
}

// normalizeSearchSources 去除空白与重复项，保证来源标记与平台一一对应。
func normalizeSearchSources(sources []string) []string {
	seen := make(map[string]bool, len(sources))
	result := make([]string, 0, len(sources))
	for _, src := range sources {
		src = strings.TrimSpace(src)
		if src == "" || seen[src] {
			continue
		}
		seen[src] = true
		result = append(result, src)
	}
	return result
}

// aggregateKeywordSearch 在统一等待上限内并发执行各平台关键词搜索。
// 返回的切片数据在函数返回后不再被后台 goroutine 修改；
// 未在 deadline 前完成的平台记为 timeout，已成功平台的结果完整保留。
func aggregateKeywordSearch(keyword, searchType string, sources []string, timeout time.Duration, lookups SearchLookups) ([]model.Song, []model.Playlist, []model.Playlist, []SourceStatus) {
	sources = normalizeSearchSources(sources)
	agg := newSearchAggregator(sources)

	var wg sync.WaitGroup
	for _, src := range sources {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			runSingleSourceSearch(agg, s, keyword, searchType, lookups)
		}(src)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
	}

	return agg.snapshot(sources)
}

// runSingleSourceSearch 执行单个平台的搜索并按结果写入聚合器，
// 任何 panic 都被收敛为 error 归因，避免拖垮整个请求。
func runSingleSourceSearch(agg *searchAggregator, src, keyword, searchType string, lookups SearchLookups) {
	defer func() {
		if r := recover(); r != nil {
			agg.record(src, sourceStatusError, fmt.Sprintf("source %q panic: %v", src, r))
		}
	}()

	switch searchType {
	case "album":
		fn := lookups.Album(src)
		if fn == nil {
			agg.record(src, sourceStatusError, "unsupported source for album search")
			return
		}
		res, err := fn(keyword)
		if err != nil {
			agg.record(src, sourceStatusError, err.Error())
			return
		}
		if len(res) == 0 {
			agg.record(src, sourceStatusEmpty, "")
			return
		}
		agg.appendAlbums(src, res)
		agg.record(src, sourceStatusOK, "")
	case "playlist":
		fn := lookups.Playlist(src)
		if fn == nil {
			agg.record(src, sourceStatusError, "unsupported source for playlist search")
			return
		}
		res, err := fn(keyword)
		if err != nil {
			agg.record(src, sourceStatusError, err.Error())
			return
		}
		if len(res) == 0 {
			agg.record(src, sourceStatusEmpty, "")
			return
		}
		agg.appendPlaylists(src, res)
		agg.record(src, sourceStatusOK, "")
	default:
		fn := lookups.Song(src)
		if fn == nil {
			agg.record(src, sourceStatusError, "unsupported source for song search")
			return
		}
		res, err := fn(keyword)
		if err != nil {
			agg.record(src, sourceStatusError, err.Error())
			return
		}
		if len(res) == 0 {
			agg.record(src, sourceStatusEmpty, "")
			return
		}
		agg.appendSongs(src, res)
		agg.record(src, sourceStatusOK, "")
	}
}

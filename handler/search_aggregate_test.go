package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guohuiyuan/go-music-api/service"
	"github.com/guohuiyuan/music-lib/model"
)

// ---- 测试替身 ---------------------------------------------------------------

type fakeSongCall struct {
	delay    time.Duration
	songs    []model.Song
	err      error
	started  chan struct{}
	finished chan struct{}
}

type fakePlaylistCall struct {
	delay     time.Duration
	playlists []model.Playlist
	err       error
}

type fakeHarness struct {
	mu        sync.Mutex
	song      map[string]fakeSongCall
	playlist  map[string]fakePlaylistCall
	album     map[string]fakePlaylistCall
	invoked   []string
	invokedMu sync.Mutex
}

func newFakeHarness() *fakeHarness {
	return &fakeHarness{
		song:     make(map[string]fakeSongCall),
		playlist: make(map[string]fakePlaylistCall),
		album:    make(map[string]fakePlaylistCall),
	}
}

func (h *fakeHarness) markInvoked(source string) {
	h.invokedMu.Lock()
	h.invoked = append(h.invoked, source)
	h.invokedMu.Unlock()
}

func (h *fakeHarness) lookups() SearchLookups {
	return SearchLookups{
		Song: func(source string) service.SearchFunc {
			call, ok := h.song[source]
			if !ok {
				return nil
			}
			return func(keyword string) ([]model.Song, error) {
				h.markInvoked(source)
				if call.started != nil {
					close(call.started)
				}
				if call.delay > 0 {
					time.Sleep(call.delay)
				}
				if call.finished != nil {
					defer close(call.finished)
				}
				if call.err != nil {
					return nil, call.err
				}
				return append([]model.Song(nil), call.songs...), nil
			}
		},
		Playlist: func(source string) service.SearchPlaylistFunc {
			call, ok := h.playlist[source]
			if !ok {
				return nil
			}
			return func(keyword string) ([]model.Playlist, error) {
				h.markInvoked(source)
				if call.delay > 0 {
					time.Sleep(call.delay)
				}
				if call.err != nil {
					return nil, call.err
				}
				return append([]model.Playlist(nil), call.playlists...), nil
			}
		},
		Album: func(source string) service.SearchPlaylistFunc {
			call, ok := h.album[source]
			if !ok {
				return nil
			}
			return func(keyword string) ([]model.Playlist, error) {
				h.markInvoked(source)
				if call.delay > 0 {
					time.Sleep(call.delay)
				}
				if call.err != nil {
					return nil, call.err
				}
				return append([]model.Playlist(nil), call.playlists...), nil
			}
		},
	}
}

func songs(names ...string) []model.Song {
	out := make([]model.Song, 0, len(names))
	for _, name := range names {
		out = append(out, model.Song{ID: "id-" + name, Name: name})
	}
	return out
}

func playlists(names ...string) []model.Playlist {
	out := make([]model.Playlist, 0, len(names))
	for _, name := range names {
		out = append(out, model.Playlist{ID: "pl-" + name, Name: name})
	}
	return out
}

// withFakeLookups 临时替换全局查找入口，测试结束后恢复。
func withFakeLookups(t *testing.T, lookups SearchLookups) {
	t.Helper()
	original := searchLookups
	searchLookups = lookups
	t.Cleanup(func() { searchLookups = original })
}

func statusMap(statuses []SourceStatus) map[string]SourceStatus {
	out := make(map[string]SourceStatus, len(statuses))
	for _, item := range statuses {
		out[item.Source] = item
	}
	return out
}

// ---- timeout_ms 解析 --------------------------------------------------------

func TestParseSearchTimeout(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "missing defaults", raw: "", want: 3000 * time.Millisecond},
		{name: "blank defaults", raw: "  ", want: 3000 * time.Millisecond},
		{name: "non numeric defaults", raw: "abc", want: 3000 * time.Millisecond},
		{name: "zero defaults", raw: "0", want: 3000 * time.Millisecond},
		{name: "negative defaults", raw: "-50", want: 3000 * time.Millisecond},
		{name: "custom value", raw: "1200", want: 1200 * time.Millisecond},
		{name: "cap at max", raw: "999999", want: 30000 * time.Millisecond},
		{name: "exact max", raw: "30000", want: 30000 * time.Millisecond},
	}
	for _, test := range tests {
		if got := parseSearchTimeout(test.raw); got != test.want {
			t.Errorf("%s: parseSearchTimeout(%q) = %v, want %v", test.name, test.raw, got, test.want)
		}
	}
}

func TestNormalizeSearchSources(t *testing.T) {
	got := normalizeSearchSources([]string{" qq ", "", "netease", "qq", "  "})
	want := []string{"qq", "netease"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("normalizeSearchSources() = %v, want %v", got, want)
	}
}

// ---- 正常路径：全部成功、empty 与来源标记 -----------------------------------

func TestAggregateAllSucceedWithEmptySource(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("a", "b")}
	h.song["qq"] = fakeSongCall{songs: songs("c")}
	h.song["kugou"] = fakeSongCall{songs: nil}
	withFakeLookups(t, h.lookups())

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"netease", "qq", "kugou"}, 500*time.Millisecond, searchLookups,
	)

	if len(gotSongs) != 3 {
		t.Fatalf("songs len = %d, want 3: %+v", len(gotSongs), gotSongs)
	}
	sm := statusMap(statuses)
	if sm["netease"].Status != sourceStatusOK || sm["qq"].Status != sourceStatusOK {
		t.Errorf("expected ok for netease/qq, got %+v", statuses)
	}
	if sm["kugou"].Status != sourceStatusEmpty {
		t.Errorf("kugou = %+v, want empty", sm["kugou"])
	}
	// 来源标记必须与产出平台一致。
	counts := map[string]int{}
	for _, song := range gotSongs {
		counts[song.Source]++
	}
	if counts["netease"] != 2 || counts["qq"] != 1 || counts["kugou"] != 0 {
		t.Errorf("source tagging mismatch: %+v", counts)
	}
	// 顺序与请求的 sources 一致。
	if statuses[0].Source != "netease" || statuses[1].Source != "qq" || statuses[2].Source != "kugou" {
		t.Errorf("statuses order not preserved: %+v", statuses)
	}
}

func TestAggregatePlaylistAndAlbumBranches(t *testing.T) {
	h := newFakeHarness()
	h.playlist["qq"] = fakePlaylistCall{playlists: playlists("p1")}
	h.album["netease"] = fakePlaylistCall{playlists: playlists("al1", "al2")}
	withFakeLookups(t, h.lookups())

	_, gotPlaylists, _, plStatuses := aggregateKeywordSearch(
		"k", "playlist", []string{"qq"}, time.Second, searchLookups,
	)
	if len(gotPlaylists) != 1 || gotPlaylists[0].Source != "qq" {
		t.Fatalf("playlist aggregate mismatch: %+v", gotPlaylists)
	}
	if statusMap(plStatuses)["qq"].Status != sourceStatusOK {
		t.Errorf("playlist status = %+v", plStatuses)
	}

	_, _, gotAlbums, alStatuses := aggregateKeywordSearch(
		"k", "album", []string{"netease"}, time.Second, searchLookups,
	)
	if len(gotAlbums) != 2 {
		t.Fatalf("album aggregate mismatch: %+v", gotAlbums)
	}
	for _, album := range gotAlbums {
		if album.Source != "netease" {
			t.Errorf("album source = %q, want netease", album.Source)
		}
	}
	if statusMap(alStatuses)["netease"].Status != sourceStatusOK {
		t.Errorf("album status = %+v", alStatuses)
	}
}

// ---- 部分失败：错误归因且成功平台结果保留 -----------------------------------

func TestAggregatePartialFailureDeliversSuccessfulResults(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("ok-1", "ok-2")}
	h.song["qq"] = fakeSongCall{err: errors.New("upstream boom")}
	h.song["kuwo"] = fakeSongCall{} // 未注册函数之外的空实现：返回 nil, nil => empty
	withFakeLookups(t, h.lookups())

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"netease", "qq", "kuwo"}, time.Second, searchLookups,
	)

	if len(gotSongs) != 2 {
		t.Fatalf("successful songs must be preserved, got %d: %+v", len(gotSongs), gotSongs)
	}
	sm := statusMap(statuses)
	if sm["netease"].Status != sourceStatusOK {
		t.Errorf("netease = %+v, want ok", sm["netease"])
	}
	if sm["qq"].Status != sourceStatusError || sm["qq"].Error != "upstream boom" {
		t.Errorf("qq = %+v, want error with message", sm["qq"])
	}
	if sm["kuwo"].Status != sourceStatusEmpty {
		t.Errorf("kuwo = %+v, want empty", sm["kuwo"])
	}
}

func TestAggregateUnsupportedSourceReportedAsError(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("a")}
	withFakeLookups(t, h.lookups())

	_, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"netease", "mystery"}, time.Second, searchLookups,
	)
	sm := statusMap(statuses)
	if sm["mystery"].Status != sourceStatusError || sm["mystery"].Error == "" {
		t.Errorf("unsupported source = %+v, want error with text", sm["mystery"])
	}
	if sm["netease"].Status != sourceStatusOK {
		t.Errorf("netease = %+v, want ok", sm["netease"])
	}
}

// ---- 全部失败/超时：仍可归因 ------------------------------------------------

func TestAggregateAllFailuresStillReturnsAttribution(t *testing.T) {
	h := newFakeHarness()
	h.song["a"] = fakeSongCall{err: errors.New("fail-a")}
	h.song["b"] = fakeSongCall{err: errors.New("fail-b")}
	withFakeLookups(t, h.lookups())

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"a", "b"}, time.Second, searchLookups,
	)
	if len(gotSongs) != 0 {
		t.Errorf("want no songs, got %+v", gotSongs)
	}
	sm := statusMap(statuses)
	if sm["a"].Status != sourceStatusError || sm["b"].Status != sourceStatusError {
		t.Errorf("want both errors, got %+v", statuses)
	}
}

func TestAggregateAllTimeoutMarkedAndDoesNotBlock(t *testing.T) {
	h := newFakeHarness()
	h.song["slow1"] = fakeSongCall{delay: 2 * time.Second}
	h.song["slow2"] = fakeSongCall{delay: 2 * time.Second}
	withFakeLookups(t, h.lookups())

	start := time.Now()
	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"slow1", "slow2"}, 30*time.Millisecond, searchLookups,
	)
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("aggregation blocked for %v, must return near the timeout", elapsed)
	}
	if len(gotSongs) != 0 {
		t.Errorf("timeout must not deliver songs, got %+v", gotSongs)
	}
	sm := statusMap(statuses)
	if sm["slow1"].Status != sourceStatusTimeout || sm["slow2"].Status != sourceStatusTimeout {
		t.Errorf("want both timeout, got %+v", statuses)
	}
}

// ---- 超时晚到：晚到结果不得写入本次响应 -------------------------------------

func TestAggregateLateArrivalAfterTimeoutIsDiscarded(t *testing.T) {
	h := newFakeHarness()
	lateStarted := make(chan struct{})
	lateFinished := make(chan struct{})
	h.song["fast"] = fakeSongCall{songs: songs("fast-song")}
	h.song["late"] = fakeSongCall{delay: 120 * time.Millisecond, started: lateStarted, finished: lateFinished}
	withFakeLookups(t, h.lookups())

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"fast", "late"}, 25*time.Millisecond, searchLookups,
	)

	// 已成功平台的结果必须完整保留。
	if len(gotSongs) != 1 || gotSongs[0].Name != "fast-song" || gotSongs[0].Source != "fast" {
		t.Fatalf("fast source result mismatch: %+v", gotSongs)
	}
	sm := statusMap(statuses)
	if sm["fast"].Status != sourceStatusOK {
		t.Errorf("fast = %+v, want ok", sm["fast"])
	}
	if sm["late"].Status != sourceStatusTimeout {
		t.Errorf("late = %+v, want timeout", sm["late"])
	}

	// 等待晚到 goroutine 真正结束，再确认它没有把结果写进已返回的聚合数据。
	select {
	case <-lateStarted:
	case <-time.After(time.Second):
		t.Fatal("late source goroutine never started")
	}
	select {
	case <-lateFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("late source goroutine never finished")
	}
	// 再次快照：本次响应持有的切片不应被晚到结果污染。
	if len(gotSongs) != 1 {
		t.Errorf("late arrival mutated response songs: %+v", gotSongs)
	}
}

// ---- 并发合并：多平台并发写入互不覆盖、不丢失 -------------------------------

func TestAggregateConcurrentMergeLosesNothing(t *testing.T) {
	h := newFakeHarness()
	sourceNames := []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7"}
	const perSource = 25
	for _, src := range sourceNames {
		names := make([]string, perSource)
		for i := range names {
			names[i] = src + "-song"
		}
		// 不同延迟制造真实并发交错。
		h.song[src] = fakeSongCall{delay: time.Duration(2+(src[1]%5)) * time.Millisecond, songs: songs(names...)}
	}
	withFakeLookups(t, h.lookups())

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", sourceNames, time.Second, searchLookups,
	)

	if len(gotSongs) != len(sourceNames)*perSource {
		t.Fatalf("merged songs = %d, want %d (lost or duplicated writes)", len(gotSongs), len(sourceNames)*perSource)
	}
	counts := map[string]int{}
	for _, song := range gotSongs {
		if song.Source == "" {
			t.Fatal("song without source tag after merge")
		}
		counts[song.Source]++
	}
	for _, src := range sourceNames {
		if counts[src] != perSource {
			t.Errorf("source %q contributed %d songs, want %d", src, counts[src], perSource)
		}
	}
	sm := statusMap(statuses)
	for _, src := range sourceNames {
		if sm[src].Status != sourceStatusOK {
			t.Errorf("source %q status = %+v, want ok", src, sm[src])
		}
	}
}

// ---- 请求隔离：两次聚合互不影响 ---------------------------------------------

func TestAggregateRequestsAreIsolated(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("first")}
	h.song["qq"] = fakeSongCall{delay: 200 * time.Millisecond, songs: songs("second")}
	withFakeLookups(t, h.lookups())

	// 第一次请求：qq 超时，只拿到 netease。
	firstSongs, _, _, firstStatuses := aggregateKeywordSearch(
		"keyword", "song", []string{"netease", "qq"}, 20*time.Millisecond, searchLookups,
	)
	if len(firstSongs) != 1 || statusMap(firstStatuses)["qq"].Status != sourceStatusTimeout {
		t.Fatalf("first request mismatch: songs=%+v statuses=%+v", firstSongs, firstStatuses)
	}

	// 第二次请求使用宽松上限：不应继承第一次的 timeout 状态，qq 正常交付。
	secondSongs, _, _, secondStatuses := aggregateKeywordSearch(
		"keyword", "song", []string{"netease", "qq"}, time.Second, searchLookups,
	)
	if len(secondSongs) != 2 {
		t.Fatalf("second request should contain both sources, got %+v", secondSongs)
	}
	if statusMap(secondStatuses)["qq"].Status != sourceStatusOK {
		t.Fatalf("second request qq = %+v, want ok (state leaked across requests)", secondStatuses)
	}
}

func TestAggregatePanicContainedAsError(t *testing.T) {
	lookups := SearchLookups{
		Song: func(source string) service.SearchFunc {
			switch source {
			case "panic-src":
				return func(keyword string) ([]model.Song, error) {
					panic("kaboom")
				}
			case "good":
				return func(keyword string) ([]model.Song, error) {
					return songs("alive"), nil
				}
			default:
				return nil
			}
		},
		Playlist: func(source string) service.SearchPlaylistFunc { return nil },
		Album:    func(source string) service.SearchPlaylistFunc { return nil },
	}
	withFakeLookups(t, lookups)

	gotSongs, _, _, statuses := aggregateKeywordSearch(
		"keyword", "song", []string{"panic-src", "good"}, time.Second, searchLookups,
	)
	if len(gotSongs) != 1 || gotSongs[0].Source != "good" {
		t.Fatalf("good source must survive panic, got %+v", gotSongs)
	}
	sm := statusMap(statuses)
	if sm["panic-src"].Status != sourceStatusError || !strings.Contains(sm["panic-src"].Error, "kaboom") {
		t.Errorf("panic source = %+v, want error containing kaboom", sm["panic-src"])
	}
}

// ---- HTTP 层：两个路由都返回 200、sources 与部分成功语义 ---------------------

type searchHTTPResponse struct {
	Code int `json:"code"`
	Data struct {
		Type      string           `json:"type"`
		Songs     []model.Song     `json:"songs"`
		Playlists []model.Playlist `json:"playlists"`
		Albums    []model.Playlist `json:"albums"`
		Sources   []SourceStatus   `json:"sources"`
	} `json:"data"`
}

func performSearchRequestRaw(t *testing.T, target string) (*searchHTTPResponse, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/v1/music/search", UnifiedSearch)
	router.GET("/music/search", UnifiedSearch)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, target, nil)
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200; body = %s", target, recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.Bytes()
	var response searchHTTPResponse
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("decode response for %s: %v; body = %s", target, err, recorder.Body.String())
	}
	return &response, body
}

func performSearchRequest(t *testing.T, target string) *searchHTTPResponse {
	t.Helper()
	response, _ := performSearchRequestRaw(t, target)
	return response
}

func TestSearchRoutesReturnSourcesAndPartialSuccess(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("keep-1", "keep-2")}
	h.song["qq"] = fakeSongCall{err: errors.New("boom")}
	h.song["slow"] = fakeSongCall{delay: 300 * time.Millisecond, songs: songs("late")}
	withFakeLookups(t, h.lookups())

	targets := []string{
		"/api/v1/music/search?q=test&sources=netease&sources=qq&sources=slow&timeout_ms=40",
		"/music/search?q=test&sources=netease&sources=qq&sources=slow&timeout_ms=40",
	}
	for _, target := range targets {
		response := performSearchRequest(t, target)
		if response.Code != 200 {
			t.Errorf("%s: code = %d, want 200", target, response.Code)
		}
		if len(response.Data.Songs) != 2 {
			t.Errorf("%s: songs = %+v, want only the successful source's 2 songs", target, response.Data.Songs)
		}
		sm := statusMap(response.Data.Sources)
		if sm["netease"].Status != sourceStatusOK {
			t.Errorf("%s: netease = %+v, want ok", target, sm["netease"])
		}
		if sm["qq"].Status != sourceStatusError || sm["qq"].Error != "boom" {
			t.Errorf("%s: qq = %+v, want error/boom", target, sm["qq"])
		}
		if sm["slow"].Status != sourceStatusTimeout {
			t.Errorf("%s: slow = %+v, want timeout", target, sm["slow"])
		}
	}
}

func TestSearchRouteAllFailuresStill200WithAttribution(t *testing.T) {
	h := newFakeHarness()
	h.song["a"] = fakeSongCall{err: errors.New("err-a")}
	h.song["b"] = fakeSongCall{delay: 300 * time.Millisecond}
	withFakeLookups(t, h.lookups())

	response := performSearchRequest(t, "/api/v1/music/search?q=test&sources=a&sources=b&timeout_ms=30")
	if len(response.Data.Songs) != 0 {
		t.Errorf("want empty songs, got %+v", response.Data.Songs)
	}
	sm := statusMap(response.Data.Sources)
	if sm["a"].Status != sourceStatusError || sm["b"].Status != sourceStatusTimeout {
		t.Errorf("attribution mismatch: %+v", response.Data.Sources)
	}
}

func TestSearchRouteDefaultTimeoutAndSourceFields(t *testing.T) {
	h := newFakeHarness()
	h.song["netease"] = fakeSongCall{songs: songs("x")}
	withFakeLookups(t, h.lookups())

	// 不传 timeout_ms，验证缺省值下请求正常且响应包含原有字段与 sources。
	response, body := performSearchRequestRaw(t, "/music/search?q=test&sources=netease")
	if response.Data.Type != "song" {
		t.Errorf("type = %q, want song", response.Data.Type)
	}
	// 原有字段结构保持兼容：数组字段在线上必须是 [] 而不是 null 或缺省。
	bodyText := string(body)
	for _, field := range []string{`"songs":[`, `"playlists":[]`, `"albums":[]`, `"sources":[`} {
		if !strings.Contains(bodyText, field) {
			t.Errorf("response missing compatible field %q: %s", field, bodyText)
		}
	}
	if len(response.Data.Sources) != 1 || response.Data.Sources[0].Source != "netease" ||
		response.Data.Sources[0].Status != sourceStatusOK {
		t.Errorf("sources mismatch: %+v", response.Data.Sources)
	}
	if len(response.Data.Songs) != 1 || response.Data.Songs[0].Source != "netease" {
		t.Errorf("song tagging mismatch: %+v", response.Data.Songs)
	}
}

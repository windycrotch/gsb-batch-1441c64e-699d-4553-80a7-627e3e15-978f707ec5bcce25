package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func newReadyContext(t *testing.T) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	return c, rec
}

func TestHealthz(t *testing.T) {
	w := &Web{}
	c, rec := newReadyContext(t)
	w.Healthz(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", rec.Code)
	}
}

func TestReadyzWithoutChecks(t *testing.T) {
	w := &Web{}
	c, rec := newReadyContext(t)
	w.Readyz(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200, body=%s", rec.Code, rec.Body.String())
	}
}

func TestReadyzWithPassingCheck(t *testing.T) {
	w := &Web{}
	w.AddReadinessCheck(func(context.Context) error { return nil })
	c, rec := newReadyContext(t)
	w.Readyz(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", rec.Code)
	}
}

func TestReadyzWithFailingCheck(t *testing.T) {
	w := &Web{}
	w.AddReadinessCheck(func(context.Context) error { return errors.New("shard down") })
	c, rec := newReadyContext(t)
	w.Readyz(c)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503, body=%s", rec.Code, rec.Body.String())
	}
}

// TestReadyzFlipsImmediatelyOnShutdown — после начала остановки Readyz
// отвечает 503, даже если зависимости здоровы; Healthz остаётся 200.
func TestReadyzFlipsImmediatelyOnShutdown(t *testing.T) {
	t.Setenv("SHUTDOWN_DRAIN_WINDOW", "0s")
	w := &Web{}
	w.BeginShutdown("test")

	if !w.Draining() {
		t.Fatal("BeginShutdown must set draining")
	}

	c, rec := newReadyContext(t)
	w.Readyz(c)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after shutdown = %d, want 503", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "shutting_down" {
		t.Fatalf("readyz body = %v, want status=shutting_down", body)
	}

	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w.Healthz(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("healthz after shutdown = %d, want 200 (process still alive)", rec2.Code)
	}
}

// TestBeginShutdownIdempotent — повторный вызов безопасен и не теряет
// состояние активных WS (реестр уже пуст).
func TestBeginShutdownIdempotent(t *testing.T) {
	w := &Web{}
	w.BeginShutdown("first")
	w.BeginShutdown("second")
	if !w.Draining() {
		t.Fatal("must stay draining")
	}
}

// ─── Реальный HTTP + WebSocket lifecycle ───────────────────────────────────

// newTestEngine собирает минимальный gin-движок с теми же health-маршрутами
// и draining-middleware, что и боевой Handler, плюс один «рабочий» маршрут.
func newTestEngine(w *Web) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(w.requestContextMiddleware())
	r.Use(w.drainingMiddleware())
	r.GET("/healthz", w.Healthz)
	r.GET("/readyz", w.Readyz)
	r.GET("/metrics", func(c *gin.Context) { c.String(http.StatusOK, "metrics") })
	r.GET("/v1/work", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/ws/echo", func(c *gin.Context) {
		// respId используется для проверки освобождения limiter-состояния.
		c.Set("respId", uint64(123))
		conn, err := w.upgradeWebSocket(c)
		if err != nil {
			if errors.Is(err, errWSShuttingDown) {
				c.AbortWithStatus(http.StatusServiceUnavailable)
				return
			}
			return
		}
		defer w.releaseWS(conn)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(mt, data)
		}
	})
	return r
}

// recordingWS — клиент, который принимает close-кадры сервера.
type recordingWS struct {
	conn     *websocket.Conn
	mu       sync.Mutex
	closeCde int
	gotClose bool
	done     chan struct{}
}

func dialEcho(t *testing.T, url string) *recordingWS {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(url, "http") + "/ws/echo"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	r := &recordingWS{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				r.mu.Lock()
				if ce, ok := err.(*websocket.CloseError); ok {
					r.closeCde, r.gotClose = ce.Code, true
				}
				r.mu.Unlock()
				return
			}
		}
	}()
	return r
}

// TestLifecycleRealServer — на реальном httptest-сервере:
//   - до остановки /readyz 200, /healthz 200, /v1/work 200;
//   - после BeginShutdown /readyz 503, /healthz 200, /v1/work 503;
//   - активный WebSocket получает close-кадр CloseGoingAway;
//   - новый WS-upgrade отклоняется;
//   - limiter-состояние respId освобождено.
func TestLifecycleRealServer(t *testing.T) {
	w := &Web{}
	w.Allow(123) // сеем limiter, чтобы потом проверить очистку

	srv := httptest.NewServer(newTestEngine(w))
	defer srv.Close()

	get := func(path string) int {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := get("/readyz"); code != 200 {
		t.Fatalf("readyz before shutdown = %d, want 200", code)
	}
	if code := get("/v1/work"); code != 200 {
		t.Fatalf("work before shutdown = %d, want 200", code)
	}

	ws := dialEcho(t, srv.URL)
	waitFor(t, "ws registered", func() bool { return w.wsRegistry.size() == 1 })

	w.BeginShutdown("test")

	// /readyz и обычные маршруты сразу недоступны для нового трафика.
	if code := get("/readyz"); code != 503 {
		t.Fatalf("readyz after shutdown = %d, want 503", code)
	}
	if code := get("/healthz"); code != 200 {
		t.Fatalf("healthz after shutdown = %d, want 200", code)
	}
	if code := get("/v1/work"); code != 503 {
		t.Fatalf("work after shutdown = %d, want 503", code)
	}

	// Активный WS должен получить close-кадр.
	select {
	case <-ws.done:
	case <-time.After(3 * time.Second):
		t.Fatal("active websocket was not closed on shutdown")
	}
	ws.mu.Lock()
	gotClose, closeCode := ws.gotClose, ws.closeCde
	ws.mu.Unlock()
	if !gotClose || closeCode != websocket.CloseGoingAway {
		t.Fatalf("ws close code = %d (gotClose=%v), want %d", closeCode, gotClose, websocket.CloseGoingAway)
	}

	// Новый upgrade отклоняется с HTTP 503.
	_, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/echo", nil)
	if err == nil {
		t.Fatal("websocket upgrade must be rejected during shutdown")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rejected upgrade status = %v, want 503", resp)
	}

	// Реестр пуст, limiter для respId освобождён.
	waitFor(t, "ws unregistered", func() bool { return w.wsRegistry.size() == 0 })
	if w.limiters.entryFor(123) != nil {
		t.Fatal("limiter entry for 123 must be released when its websocket closes on shutdown")
	}

	// ShutdownGrace (как в Close) полностью очищает состояние.
	w.ShutdownGrace()
	if w.limiters.size() != 0 {
		t.Fatalf("limiter store size after ShutdownGrace = %d, want 0", w.limiters.size())
	}
}

// TestShutdownGraceReleasesLimiters — после ShutdownGrace первый запрос
// respId получает полный burst (граница рестарта).
func TestShutdownGraceReleasesLimiters(t *testing.T) {
	w := &Web{}
	for i := 0; i < 10; i++ {
		w.Allow(55)
	}
	if w.Allow(55) {
		t.Fatal("burst must be exhausted before shutdown")
	}

	w.BeginShutdown("test")
	w.ShutdownGrace()

	for i := 0; i < 10; i++ {
		if !w.Allow(55) {
			t.Fatalf("after restart respId 55 must get full burst (request %d)", i)
		}
	}
}

// TestCloseClosesInFlightAfterGrace — запрос, всё ещё выполняющийся после
// grace period, принудительно завершается (клиент видит обрыв).
func TestCloseClosesInFlightAfterGrace(t *testing.T) {
	t.Setenv("SHUTDOWN_GRACE", "150ms")
	t.Setenv("SHUTDOWN_DRAIN_WINDOW", "0s")

	release := make(chan struct{})
	started := make(chan struct{})
	cancelled := make(chan struct{})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	w := &Web{Gin: r}
	r.Use(w.requestContextMiddleware())
	r.GET("/hang", func(c *gin.Context) {
		close(started)
		select {
		case <-release: // нормальное завершение в пределах grace period
		case <-c.Request.Context().Done(): // принудительное завершение
			close(cancelled)
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	srv := httptest.NewUnstartedServer(r)
	srv.Start()
	w.srv = srv.Config
	// Не даём httptest.Close зависнуть на обработчике, который не
	// завершится сам (он ждёт release/отмены).
	defer close(release)
	defer srv.Close()

	go func() {
		resp, err := http.Get(srv.URL + "/hang")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	done := make(chan error, 1)
	go func() { done <- w.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close() = %v, want nil after grace deadline", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after grace period elapsed")
	}

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("in-flight request context was not cancelled at the grace deadline")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

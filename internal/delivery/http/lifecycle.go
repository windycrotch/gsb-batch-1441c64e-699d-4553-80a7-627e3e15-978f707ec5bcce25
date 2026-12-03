package web

import (
	"errors"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/ikermy/air-logger/v2/pkg/logger"
)

// ─── Состояние жизненного цикла ──────────────────────────────────────────────
//
// Остановка процесса проходит в две фазы:
//
//  1. BeginShutdown(): /readyz немедленно отвечает 503 (новый трафик больше не
//     принимается), /healthz продолжает отвечать 200 (процесс жив). Новые
//     WebSocket-upgrade отклоняются, а уже установленные соединения получают
//     close-кадр CloseGoingAway и освобождают своё limiter-состояние.
//  2. Grace period: HTTP-сервер перестаёт принимать новые соединения, а
//     запросы в полёте успевают завершиться. По истечении grace period
//     Close() принудительно закрывает оставшиеся соединения и полностью
//     очищает limiter-состояние, чтобы оно не переиспользовалось процессом
//     после рестарта.

type lifecycleState struct {
	mu       sync.RWMutex
	draining bool
}

func (l *lifecycleState) isDraining() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.draining
}

// beginDraining переводит состояние в draining и сообщает, был ли это первый
// переход (для идемпотентности побочных эффектов).
func (l *lifecycleState) beginDraining() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.draining {
		return false
	}
	l.draining = true
	return true
}

// ─── Реестр активных WebSocket-соединений ───────────────────────────────────

// wsRegistry хранит активные WebSocket-соединения и связанный с ними respId.
// При остановке это позволяет:
//   - отправить клиенту close-кадр CloseGoingAway и закрыть сокет;
//   - освободить limiter-состояние respId, которое держало соединение.
type wsRegistry struct {
	mu     sync.Mutex
	conns  map[*websocket.Conn]*wsMeta
	closed bool // после shutdown новые соединения не регистрируются
}

type wsMeta struct {
	respID uint64
	hasID  bool
}

func newWSRegistry() *wsRegistry {
	return &wsRegistry{conns: make(map[*websocket.Conn]*wsMeta)}
}

// register регистрирует соединение и сообщает, принято ли оно. Если
// реестр уже закрыт (началась остановка), регистрация отклоняется: вызывать
// обязан немедленно закрыть соединение, иначе оно не попадёт в closeAll.
func (r *wsRegistry) register(conn *websocket.Conn, respID uint64, hasID bool) bool {
	if conn == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.conns[conn] = &wsMeta{respID: respID, hasID: hasID}
	return true
}

func (r *wsRegistry) unregister(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	r.mu.Lock()
	delete(r.conns, conn)
	r.mu.Unlock()
}

func (r *wsRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

// closeAll помечает реестр закрытым, отправляет всем зарегистрированным
// соединениям close-кадр CloseGoingAway, закрывает их и возвращает respId,
// для которых были соединения. Идемпотентен.
func (r *wsRegistry) closeAll(reason string) []uint64 {
	r.mu.Lock()
	r.closed = true
	conns := make(map[*websocket.Conn]*wsMeta, len(r.conns))
	for c, m := range r.conns {
		conns[c] = m
	}
	r.conns = make(map[*websocket.Conn]*wsMeta)
	r.mu.Unlock()

	var respIDs []uint64
	for conn, meta := range conns {
		if meta.hasID {
			respIDs = append(respIDs, meta.respID)
		}
		deadline := time.Now().Add(time.Second)
		msg := websocket.FormatCloseMessage(websocket.CloseGoingAway, reason)
		if err := conn.WriteControl(websocket.CloseMessage, msg, deadline); err != nil {
			logger.Debug("ws shutdown: не удалось отправить close-кадр: %v", err)
		}
		_ = conn.Close()
	}
	return respIDs
}

// ─── Методы Web для lifecycle ──────────────────────────────────────────────

// Draining сообщает, что процесс остановлен для нового трафика.
func (w *Web) Draining() bool {
	return w.lifecycle.isDraining()
}

// BeginShutdown переводит процесс в состояние остановки.
//
// После возврата из этого метода:
//   - Readyz отвечает 503 (не готов принимать новый трафик);
//   - Healthz продолжает отвечать 200 (процесс жив);
//   - новые HTTP-запросы (кроме health-эндпоинтов) отклоняются с 503;
//   - новые WebSocket upgrades отклоняются;
//   - уже установленные WebSocket-соединения получают close-кадр и
//     освобождают своё limiter-состояние.
//
// Метод идемпотентен.
func (w *Web) BeginShutdown(reason string) {
	if !w.lifecycle.beginDraining() {
		return
	}
	if reason == "" {
		reason = "server is shutting down"
	}
	w.initRuntime()
	logger.Info("web: начало остановки, прекращаю приём нового трафика")

	closedRespIDs := w.wsRegistry.closeAll(reason)
	if len(closedRespIDs) > 0 {
		for _, id := range closedRespIDs {
			w.limiters.release(id)
		}
		logger.Info("web: закрыто WebSocket-соединений: %d", len(closedRespIDs))
	}
}

// ShutdownGrace освобождает оставшееся состояние после завершения grace
// period: к этому моменту новые запросы не принимаются, в полёте либо
// завершились, либо принудительно закрыты. Полная очистка limiter-хранилища
// гарантирует, что после рестарта тот же respId получит полный burst, а не
// унаследованные токены.
func (w *Web) ShutdownGrace() {
	w.initRuntime()
	if remaining := w.wsRegistry.closeAll("server is shutting down"); len(remaining) > 0 {
		logger.Info("web: принудительно закрыто оставшихся WebSocket-соединений: %d", len(remaining))
	}
	w.limiters.releaseAll()
}

// ─── Middleware ────────────────────────────────────────────────────────────

// drainingMiddleware отклоняет новые запросы после начала остановки.
// /healthz, /readyz и /metrics освобождаются от проверки: readiness-проба
// сама возвращает 503 через Readyz, а liveness и метрики должны оставаться
// доступными на протяжении всего grace period.
func (w *Web) drainingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !w.Draining() || isHealthPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		c.Header("Connection", "close")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"status": "shutting_down",
			"error":  "server is shutting down and not accepting new requests",
		})
	}
}

func isHealthPath(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/metrics":
		return true
	}
	return false
}

// ─── Grace period ──────────────────────────────────────────────────────────

// shutdownGracePeriod — сколько времени запросам в полёте разрешено
// завершиться до принудительного закрытия при остановке процесса.
// Переопределяется через SHUTDOWN_GRACE (например, "30s").
func shutdownGracePeriod() time.Duration {
	if raw := os.Getenv("SHUTDOWN_GRACE"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 10 * time.Second
}

// shutdownDrainWindow — окно между началом остановки и закрытием слушателя.
// В это время /readyz уже отвечает 503, новые запросы отклоняются с 503,
// но пробы готовности ещё могут подключиться и увидеть это состояние.
// Переопределяется через SHUTDOWN_DRAIN_WINDOW.
func shutdownDrainWindow(grace time.Duration) time.Duration {
	d := time.Second
	if raw := os.Getenv("SHUTDOWN_DRAIN_WINDOW"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed >= 0 {
			d = parsed
		}
	}
	if d > grace {
		d = grace
	}
	return d
}

// ─── Регистрация WebSocket-соединений ──────────────────────────────────────

// registerWSConnection запоминает соединение и respId из контекста, чтобы
// при остановке отправить close-кадр и освободить limiter-состояние.
// Возвращает false, если остановка уже началась: в этом случае вызывающий
// обязан закрыть соединение. Гонка «draining проверён до upgrade, а
// регистрация случилась после closeAll» закрывается флагом closed в реестре.
func (w *Web) registerWSConnection(c *gin.Context, conn *websocket.Conn) bool {
	w.initRuntime()
	var respID uint64
	hasID := false
	if v, ok := c.Get("respId"); ok {
		if id, okID := v.(uint64); okID && id != 0 {
			respID = id
			hasID = true
		}
	}
	return w.wsRegistry.register(conn, respID, hasID)
}

// releaseWS снимает соединение с учёта и закрывает его. Используется в
// defer каждого WS-хендлера вместо прямого conn.Close().
func (w *Web) releaseWS(conn *websocket.Conn) {
	w.initRuntime()
	w.wsRegistry.unregister(conn)
	if err := conn.Close(); err != nil {
		logger.Debug("ws: ошибка закрытия соединения: %v", err)
	}
}

// isShutdownErr — true для ошибки, которая возникает при штатном закрытии
// http-сервера и не должна логироваться как фатальная.
func isShutdownErr(err error) bool {
	return err != nil && errors.Is(err, http.ErrServerClosed)
}

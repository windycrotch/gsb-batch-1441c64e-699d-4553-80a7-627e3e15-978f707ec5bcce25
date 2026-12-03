package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hs-server/internal/game"
	"hs-server/internal/mobileproto"
	"hs-server/internal/session"
)

// serveOnManager 在 goroutine 中承载一条连接，返回其退出信号；
// 退出即意味着 serveWithIdleTimeout 的 defer 已完成名额归还。
func serveOnManager(t *testing.T, server net.Conn, mgr *session.Manager, idle time.Duration) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		serveWithIdleTimeout(server, mgr, testService(t), nil, 1<<20, idle)
		close(done)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("连接结束后名额未在期限内归还")
	}
}

// waitForOnline 轮询等待接纳 goroutine 真正占用名额：
// net.Pipe 的服务端在独立 goroutine 中运行，不能假设 New 已先于断言执行。
func waitForOnline(t *testing.T, mgr *session.Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.Snapshot().Online == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待在线数=%d 超时，实际快照=%+v", want, mgr.Snapshot())
}

func assertQuota(t *testing.T, mgr *session.Manager, wantOnline, wantRemaining int, wantAccepted, wantReleased int64) {
	t.Helper()
	got := mgr.Snapshot()
	if got.Online != wantOnline || got.Remaining != wantRemaining {
		t.Fatalf("名额快照 online/remaining 不符: got %d/%d want %d/%d",
			got.Online, got.Remaining, wantOnline, wantRemaining)
	}
	if got.Online+got.Remaining != got.Max {
		t.Fatalf("在线+剩余 != 上限: %+v", got)
	}
	if got.Accepted != wantAccepted || got.Released != wantReleased {
		t.Fatalf("累计计数不符: got accepted=%d released=%d want %d/%d",
			got.Accepted, got.Released, wantAccepted, wantReleased)
	}
}

// TestQuotaAcceptedOnConnectAndReleasedOnIdleTimeout：连接被接纳即占用名额，
// 空闲超时退出后名额必须归还，且之后新连接能正常获得名额。
func TestQuotaAcceptedOnConnectAndReleasedOnIdleTimeout(t *testing.T) {
	server, client := net.Pipe()
	mgr := session.NewManager(2)
	done := serveOnManager(t, server, mgr, 120*time.Millisecond)
	defer client.Close()

	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 1, 1, 0)

	// 一帧握手成功后停止发送，完整帧已续期一次，随后进入空闲等待。
	wire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	_ = client.SetDeadline(time.Now().Add(time.Second))
	if _, err := client.Write(wire); err != nil {
		t.Fatalf("握手帧写入失败: %v", err)
	}
	if _, err := client.Read(make([]byte, 100)); err != nil {
		t.Fatalf("握手应答读取失败: %v", err)
	}
	assertQuota(t, mgr, 1, 1, 1, 0)

	waitDone(t, done, 2*time.Second)
	assertQuota(t, mgr, 0, 2, 1, 1)

	// 空闲超时归还后，再次建立连接应能正常获得名额。
	server2, client2 := net.Pipe()
	done2 := serveOnManager(t, server2, mgr, 120*time.Millisecond)
	defer client2.Close()
	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 1, 2, 1)
	_ = client2.Close()
	waitDone(t, done2, 2*time.Second)
	assertQuota(t, mgr, 0, 2, 2, 2)
}

// TestQuotaReleasedOnReadError：客户端直接断开导致读错误，
// 名额同样必须归还，不能因为退出路径不同而泄漏。
func TestQuotaReleasedOnReadError(t *testing.T) {
	server, client := net.Pipe()
	mgr := session.NewManager(1)
	done := serveOnManager(t, server, mgr, time.Second)

	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 0, 1, 0)
	_ = client.Close()
	waitDone(t, done, 2*time.Second)
	assertQuota(t, mgr, 0, 1, 1, 1)
}

// TestQuotaReleasedOnWriteFrameFailure：客户端在服务端写回帧时已不可写，
// 写帧失败路径退出后名额必须归还，随后新连接仍可被接纳。
func TestQuotaReleasedOnWriteFrameFailure(t *testing.T) {
	server, client := net.Pipe()
	mgr := session.NewManager(1)
	done := serveOnManager(t, server, mgr, time.Second)
	waitForOnline(t, mgr, 1)

	wire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	// 先写入完整帧再立刻关闭读端：服务端读到帧后写回应答必然失败。
	if _, err := client.Write(wire); err != nil {
		t.Fatalf("握手帧写入失败: %v", err)
	}
	_ = client.Close()
	waitDone(t, done, 2*time.Second)
	assertQuota(t, mgr, 0, 1, 1, 1)

	server2, client2 := net.Pipe()
	done2 := serveOnManager(t, server2, mgr, time.Second)
	defer client2.Close()
	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 0, 2, 1)
	_ = client2.Close()
	waitDone(t, done2, 2*time.Second)
	assertQuota(t, mgr, 0, 1, 2, 2)
}

// TestQuotaRejectsAtCapacityAndReadmitsAfterRelease：达到上限时新连接被拒绝，
// 已有连接结束后名额重新可接纳。被拒绝的连接不得计入累计接纳数。
func TestQuotaRejectsAtCapacityAndReadmitsAfterRelease(t *testing.T) {
	server, client := net.Pipe()
	mgr := session.NewManager(1)
	done := serveOnManager(t, server, mgr, time.Second)
	defer client.Close()

	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 0, 1, 0)

	rejectedServer, rejectedClient := net.Pipe()
	rejectedDone := make(chan struct{})
	go func() {
		serveWithIdleTimeout(rejectedServer, mgr, testService(t), nil, 1<<20, time.Second)
		close(rejectedDone)
	}()
	// 满额时 New 立即返回 ErrCapacity，serve 直接退出并关闭连接。
	waitDone(t, rejectedDone, 2*time.Second)
	_ = rejectedClient.Close()
	assertQuota(t, mgr, 1, 0, 1, 0)

	// 已有连接结束，名额归还后同上限下应重新可接纳。
	_ = client.Close()
	waitDone(t, done, 2*time.Second)
	assertQuota(t, mgr, 0, 1, 1, 1)

	server2, client2 := net.Pipe()
	done2 := serveOnManager(t, server2, mgr, time.Second)
	defer client2.Close()
	waitForOnline(t, mgr, 1)
	assertQuota(t, mgr, 1, 0, 2, 1)
	_ = client2.Close()
	waitDone(t, done2, 2*time.Second)
	assertQuota(t, mgr, 0, 1, 2, 2)
}

// TestQuotaSnapshotConcurrentWithConnections：快照读取与连接建立/结束并发时，
// 每一份快照都必须自洽，最终接纳与归还一一对应、名额全部回收。
func TestQuotaSnapshotConcurrentWithConnections(t *testing.T) {
	const max = 4
	mgr := session.NewManager(max)
	svc := testService(t)
	var readers, workers sync.WaitGroup
	stop := make(chan struct{})

	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					got := mgr.Snapshot()
					if got.Online < 0 || got.Online > max || got.Remaining < 0 || got.Remaining > max {
						t.Errorf("快照越界: %+v", got)
						return
					}
					if got.Online+got.Remaining != max {
						t.Errorf("在线+剩余 != 上限: %+v", got)
						return
					}
					if got.Released > got.Accepted {
						t.Errorf("归还数超过接纳数: %+v", got)
						return
					}
				}
			}
		}()
	}

	for w := 0; w < max; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 25; i++ {
				server, client := net.Pipe()
				exited := make(chan struct{})
				go func() {
					serveWithIdleTimeout(server, mgr, svc, nil, 1<<20, 50*time.Millisecond)
					close(exited)
				}()
				// 偶数轮主动断开（读错误路径），奇数轮保持打开等待空闲超时，
				// 两类终止路径在并发下都必须完成名额归还。
				if i%2 == 0 {
					_ = client.Close()
				}
				select {
				case <-exited:
				case <-time.After(2 * time.Second):
					t.Errorf("第 %d 条连接未及时退出", i)
				}
				_ = client.Close()
			}
		}()
	}

	workers.Wait()
	close(stop)
	readers.Wait()

	got := mgr.Snapshot()
	if got.Online != 0 || got.Remaining != max {
		t.Fatalf("并发结束后名额未全部回收: %+v", got)
	}
	if got.Accepted != got.Released {
		t.Fatalf("并发结束后接纳与归还不匹配: %+v", got)
	}
}

// TestAdminSessionQuotaEndpoint 验证管理接口暴露的名额快照字段、鉴权与未接入行为。
func TestAdminSessionQuotaEndpoint(t *testing.T) {
	svc := testService(t)
	mgr := session.NewManager(2)
	serverConn, clientConn := net.Pipe()
	done := serveOnManager(t, serverConn, mgr, time.Second)
	defer clientConn.Close()
	waitForOnline(t, mgr, 1)

	token := strings.Repeat("x", 32)
	handler := game.AdminHandlerWithManager(svc, token, mgr)

	request := func(auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/admin/session-quota", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if w := request(""); w.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应拒绝, got %d", w.Code)
	}
	w := request("Bearer " + token)
	if w.Code != http.StatusOK {
		t.Fatalf("快照请求失败: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Online        int   `json:"online"`
		Max           int   `json:"max"`
		Remaining     int   `json:"remaining"`
		AcceptedTotal int64 `json:"accepted_total"`
		ReleasedTotal int64 `json:"released_total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("快照 JSON 无效: %v (%s)", err, w.Body.String())
	}
	if body.Online != 1 || body.Max != 2 || body.Remaining != 1 ||
		body.AcceptedTotal != 1 || body.ReleasedTotal != 0 {
		t.Fatalf("快照字段不符: %+v", body)
	}

	_ = clientConn.Close()
	waitDone(t, done, 2*time.Second)
	w = request("Bearer " + token)
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Online != 0 || body.Remaining != 2 ||
		body.AcceptedTotal != 1 || body.ReleasedTotal != 1 {
		t.Fatalf("归还后快照不符: %+v", body)
	}

	// 旧构造函数未接入管理器时，端点明确返回 503 而不是伪造全零数据。
	fallback := game.AdminHandler(svc, token)
	r := httptest.NewRequest(http.MethodGet, "/admin/session-quota", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	fallback.ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未接入管理器应返回 503, got %d", rec.Code)
	}
}

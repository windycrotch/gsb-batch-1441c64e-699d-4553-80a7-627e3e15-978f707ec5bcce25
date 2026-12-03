package session

import (
	"sync"
	"testing"
	"time"
)

func TestManagerCapacityAndLifecycle(t *testing.T) {
	m := NewManager(1)
	s, err := m.New("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.New("127.0.0.1"); err != ErrCapacity {
		t.Fatalf("expected ErrCapacity, got %v", err)
	}
	if !m.Touch(s.ID) || !m.Remove(s.ID) || m.Len() != 0 {
		t.Fatalf("session lifecycle failed")
	}
}

func TestExpireIdleReleasesCapacity(t *testing.T) {
	m := NewManager(1)
	if _, err := m.New("127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if removed := m.ExpireIdle(time.Now().Add(-time.Hour)); removed != 0 {
		t.Fatal("新会话不应过期")
	}
	if removed := m.ExpireIdle(time.Now().Add(time.Hour)); removed != 1 {
		t.Fatal("过期会话未回收")
	}
	if _, err := m.New("127.0.0.1"); err != nil {
		t.Fatal("回收后容量仍被占用")
	}
}

// TestSnapshotCountersAndQuota 覆盖主路径：接纳占用名额、归还释放名额，
// 累计接纳/归还次数与在线数、剩余名额在每一步都自洽。
func TestSnapshotCountersAndQuota(t *testing.T) {
	const max = 3
	m := NewManager(max)

	assertSnapshot := func(wantOnline int, wantAccepted, wantReleased int64) {
		t.Helper()
		got := m.Snapshot()
		if got.Max != max {
			t.Fatalf("上限不符: got %d want %d", got.Max, max)
		}
		if got.Online != wantOnline {
			t.Fatalf("在线数不符: got %d want %d", got.Online, wantOnline)
		}
		if got.Remaining != max-wantOnline {
			t.Fatalf("剩余名额不符: got %d want %d", got.Remaining, max-wantOnline)
		}
		if got.Online+got.Remaining != got.Max {
			t.Fatalf("在线+剩余 != 上限: %+v", got)
		}
		if got.Accepted != wantAccepted || got.Released != wantReleased {
			t.Fatalf("累计计数不符: got accepted=%d released=%d, want %d/%d",
				got.Accepted, got.Released, wantAccepted, wantReleased)
		}
		if got.Remaining < 0 || got.Online > got.Max {
			t.Fatalf("快照越界: %+v", got)
		}
	}

	assertSnapshot(0, 0, 0)

	first, err := m.New("10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	assertSnapshot(1, 1, 0)

	second, err := m.New("10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	assertSnapshot(2, 2, 0)

	third, err := m.New("10.0.0.3")
	if err != nil {
		t.Fatal(err)
	}
	assertSnapshot(3, 3, 0)

	// 达到上限：拒绝接纳，不占用名额、不增加累计接纳数。
	if _, err := m.New("10.0.0.4"); err != ErrCapacity {
		t.Fatalf("满额应拒绝, got %v", err)
	}
	assertSnapshot(3, 3, 0)

	// 已有连接结束后名额归还，新连接应能再次获得名额。
	if !m.Remove(second.ID) {
		t.Fatal("已有会话归还失败")
	}
	assertSnapshot(2, 3, 1)

	fourth, err := m.New("10.0.0.5")
	if err != nil {
		t.Fatalf("归还后应可重新接纳: %v", err)
	}
	assertSnapshot(3, 4, 1)

	// 不同终止路径（主动断开、空闲过期）都走同一归还口径。
	if !m.Remove(first.ID) {
		t.Fatal("第一个会话归还失败")
	}
	assertSnapshot(2, 4, 2)
	if removed := m.ExpireIdle(time.Now().Add(time.Hour)); removed != 2 {
		t.Fatalf("空闲清理数量不符: %d", removed)
	}
	assertSnapshot(0, 4, 4)

	// 全部归还后剩余名额必须回到真实可接纳数量。
	if _, err := m.New("10.0.0.6"); err != nil {
		t.Fatalf("名额未真实归还: %v", err)
	}
	assertSnapshot(1, 5, 4)
	// third/fourth 已被前面的 ExpireIdle 清理，旧标识的重复归还必须幂等且不计数。
	if m.Remove(third.ID) {
		t.Fatal("已清理会话的 Remove 应返回 false 而非再次归还")
	}
	if m.Remove(fourth.ID) {
		t.Fatal("已清理会话的 Remove 应返回 false 而非再次归还")
	}
	assertSnapshot(1, 5, 4)
}

// TestRemoveIdempotent 模拟同一会话标识的清理与断开先后作用：
// 归还只能计一次，重复归还不得把累计归还数或剩余名额算错。
func TestRemoveIdempotent(t *testing.T) {
	m := NewManager(2)
	s, err := m.New("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	// ExpireIdle 先清理，连接结束时 defer Remove 再作用一次。
	if removed := m.ExpireIdle(time.Now().Add(time.Hour)); removed != 1 {
		t.Fatal("空闲清理未生效")
	}
	if m.Remove(s.ID) {
		t.Fatal("已清理的会话不应再次归还成功")
	}
	if m.Remove(s.ID) {
		t.Fatal("重复归还必须保持幂等")
	}
	got := m.Snapshot()
	if got.Online != 0 || got.Remaining != 2 || got.Accepted != 1 || got.Released != 1 {
		t.Fatalf("重复归还把计数算错: %+v", got)
	}

	// 反过来：先 Remove 再 ExpireIdle 同样只计一次。
	other, err := m.New("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Remove(other.ID) || m.Remove(other.ID) {
		t.Fatal("主动归还幂等性异常")
	}
	if removed := m.ExpireIdle(time.Now().Add(time.Hour)); removed != 0 {
		t.Fatal("已归还的会话不应再被空闲清理计数")
	}
	got = m.Snapshot()
	if got.Online != 0 || got.Remaining != 2 || got.Accepted != 2 || got.Released != 2 {
		t.Fatalf("反向重复归还计数错误: %+v", got)
	}
}

// TestManagerConcurrentSnapshotConsistency 在并发接纳/归还/读取下，
// 验证快照永远自洽：剩余不为负、在线不超上限、在线+剩余=上限。
func TestManagerConcurrentSnapshotConsistency(t *testing.T) {
	const max = 8
	m := NewManager(max)
	var readers, workers sync.WaitGroup
	stop := make(chan struct{})

	// 读快照的 goroutine：每一份快照都必须自洽。
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					got := m.Snapshot()
					if got.Online < 0 || got.Online > got.Max || got.Remaining < 0 {
						t.Errorf("快照越界: %+v", got)
						return
					}
					if got.Online+got.Remaining != got.Max {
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

	// 接纳后立刻归还的工作 goroutine：成功接纳与成功归还必须一一对应。
	for w := 0; w < 8; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 200; i++ {
				s, err := m.New("127.0.0.1")
				if err == ErrCapacity {
					continue
				}
				if err != nil {
					t.Errorf("接纳异常: %v", err)
					return
				}
				m.Remove(s.ID)
			}
		}()
	}

	// 制造与断开竞争的空闲清理路径。
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := 0; i < 50; i++ {
			m.ExpireIdle(time.Now().Add(-time.Hour))
		}
	}()

	workers.Wait()
	close(stop)
	readers.Wait()

	got := m.Snapshot()
	if got.Online != 0 {
		t.Fatalf("结束后仍有占用: %+v", got)
	}
	if got.Remaining != max {
		t.Fatalf("名额未全部归还: %+v", got)
	}
	if got.Accepted != got.Released {
		t.Fatalf("接纳与归还不匹配: accepted=%d released=%d", got.Accepted, got.Released)
	}
}

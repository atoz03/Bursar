package main

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestNotifyPollBackoff(t *testing.T) {
	var b notifyPollBackoff
	steps := []struct {
		name      string
		processed int
		woken     bool
		dueIn     time.Duration
		want      time.Duration
	}{
		{"首次空轮询放慢一档", 0, false, 0, 15 * time.Second},
		{"继续空轮询", 0, false, 0, 30 * time.Second},
		{"保持最慢一档", 0, false, 0, 30 * time.Second},
		{"取到通知后回到最短间隔", 3, false, 0, 5 * time.Second},
		{"再次空轮询", 0, false, 0, 15 * time.Second},
		{"被唤醒但没有取到（事务未提交）", 0, true, 0, 5 * time.Second},
		{"空轮询", 0, false, 0, 15 * time.Second},
		{"有更早到期的重试", 0, false, 12 * time.Second, 12 * time.Second},
		{"重试晚于本档间隔时不提前", 0, false, 10 * time.Minute, 30 * time.Second},
		{"即将到期时不低于 1 秒", 0, false, time.Millisecond, time.Second},
	}
	for _, s := range steps {
		if got := b.next(s.processed, s.woken, s.dueIn); got != s.want {
			t.Fatalf("%s: %s want %s", s.name, got, s.want)
		}
	}
}

// pollRecorder 记录每次轮询的时刻，并决定返回多少条通知、最早的重试还有多久到期。
type pollRecorder struct {
	mu      sync.Mutex
	start   time.Time
	at      []time.Duration
	pending int
	dueIn   time.Duration
}

func (r *pollRecorder) poll(context.Context) (int, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = append(r.at, time.Since(r.start))
	n := r.pending
	r.pending = 0
	return n, r.dueIn
}

func (r *pollRecorder) set(pending int, dueIn time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending, r.dueIn = pending, dueIn
}

// take 等循环处理完当前时刻的事件，返回并清空已记录的轮询时刻。
func (r *pollRecorder) take() []time.Duration {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.at
	r.at = nil
	return out
}

// 在虚拟时钟上运行真实的循环，核对每次轮询发生的时刻。
func TestAdminNotificationWorkerSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(Config{}, nil)
		ctx, stop := context.WithCancel(t.Context())
		r := &pollRecorder{start: time.Now()}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runAdminNotificationWorker(ctx, r.poll)
		}()
		expect := func(when string, want ...time.Duration) {
			t.Helper()
			if got := r.take(); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s：轮询时刻 %v want %v", when, got, want)
			}
		}

		// 空闲：5 秒后首次轮询，之后间隔 15、30、30 秒……两分钟内 5 次（固定 5 秒轮询为 24 次）。
		time.Sleep(2 * time.Minute)
		expect("空闲两分钟", 5*time.Second, 20*time.Second, 50*time.Second, 80*time.Second, 110*time.Second)

		// 唤醒立即处理，不等当前间隔；处理到通知后回到 5 秒，再逐档放慢。
		r.set(1, 0)
		s.wakeAdminNotificationWorker()
		expect("唤醒", 120*time.Second)
		time.Sleep(21 * time.Second)
		expect("处理后回到最短间隔", 125*time.Second, 140*time.Second)

		// 唤醒时数据还没提交：5 秒后再取一次即可取到。
		s.wakeAdminNotificationWorker()
		expect("未提交时被唤醒", 141*time.Second)
		r.set(2, 0)
		time.Sleep(6 * time.Second)
		expect("提交后", 146*time.Second)

		// 短时间内大量唤醒会合并：最多是正在处理的一次加排队的一次。
		for range 50 {
			s.wakeAdminNotificationWorker()
		}
		if got := len(r.take()); got < 1 || got > 2 {
			t.Fatalf("50 次唤醒触发了 %d 次轮询", got)
		}

		// 已放慢到 30 秒档时，失败重试仍在到期时发出。
		time.Sleep(time.Minute)
		r.take()
		r.set(0, 4*time.Second)
		woken := time.Since(r.start)
		s.wakeAdminNotificationWorker()
		time.Sleep(5 * time.Second)
		expect("等待不越过重试到期时间", woken, woken+4*time.Second)

		stop()
		<-done
	})
}

func TestNotificationQueuedHookWakesWorker(t *testing.T) {
	store := &Store{}
	s := NewServer(Config{}, store)
	store.notificationQueued()
	store.notificationQueued()
	select {
	case <-s.notifyWakeCh:
	default:
		t.Fatal("事务内入队后应唤醒通知投递")
	}
	select {
	case <-s.notifyWakeCh:
		t.Fatal("多次唤醒应合并")
	default:
	}
}

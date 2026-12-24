package service

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/google/uuid"
)

const (
	callLogFlushInterval = time.Second
	maxPendingLogWrites  = 4096
)

type pendingLogWrite struct {
	item    repository.Log
	upsert  bool
	final   bool
	waiters []chan struct{}
}

// LogService 通过单写入 worker + 按 log ID 合并（coalescing）+ 有界队列的方式持久化调用日志：
// - NewCallLog / Add 非阻塞入队，高并发下把单请求 8~12 次中间写库压缩为 1~2 次，队列满时优先丢弃中间态防 OOM；
// - Save 覆盖该 ID 未落盘的中间态并等待本次终态写入完成，写库失败有界重试并记录失败计数。
type LogService struct {
	repo      *repository.Repository
	mu        sync.Mutex
	order     []string
	pending   map[string]*pendingLogWrite
	notify    chan struct{}
	closed    bool
	closeOnce sync.Once
	wg        sync.WaitGroup
	dropped   atomic.Int64
	failed    atomic.Int64
}

type CallLog struct {
	service     *LogService
	identity    Identity
	id          string
	summary     string
	started     time.Time
	detail      map[string]any
	events      []map[string]any
	lastFlushed time.Time
	finished    bool
	mu          sync.Mutex
}

func NewLogService(repo *repository.Repository) *LogService {
	s := &LogService{
		repo:    repo,
		pending: make(map[string]*pendingLogWrite),
		notify:  make(chan struct{}, 1),
	}
	s.wg.Add(1)
	go s.worker()
	return s
}

func (s *LogService) worker() {
	defer s.wg.Done()
	for {
		op, ok := s.nextPending()
		if !ok {
			if _, open := <-s.notify; !open {
				// 排空关闭前残余日志
				for {
					rem, has := s.nextPending()
					if !has {
						return
					}
					s.writeOne(rem)
				}
			}
			continue
		}
		s.writeOne(op)
	}
}

func (s *LogService) nextPending() (*pendingLogWrite, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.order) > 0 {
		id := s.order[0]
		s.order[0] = ""
		s.order = s.order[1:]
		if len(s.order) == 0 {
			if cap(s.order) > 1024 {
				s.order = nil
			} else {
				s.order = s.order[:0]
			}
		}
		if op, ok := s.pending[id]; ok {
			delete(s.pending, id)
			return op, true
		}
	}
	return nil, false
}

func (s *LogService) Stats() (pending int, dropped int64, failed int64) {
	if s == nil {
		return 0, 0, 0
	}
	s.mu.Lock()
	pending = len(s.pending)
	s.mu.Unlock()
	return pending, s.dropped.Load(), s.failed.Load()
}

func (s *LogService) writeOne(op *pendingLogWrite) {
	var err error
	for attempt := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if op.upsert || op.final {
			err = s.repo.SaveLog(ctx, op.item)
		} else {
			err = s.repo.UpdateLog(ctx, op.item.ID, op.item.Summary, op.item.Detail)
			if err == repository.ErrNotFound {
				err = s.repo.SaveLog(ctx, op.item)
			}
		}
		cancel()
		if err == nil {
			break
		}
		if attempt == 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if err != nil {
		s.failed.Add(1)
		log.Printf("写入调用日志失败 (id=%s final=%v): %v", op.item.ID, op.final, err)
	}
	for _, ch := range op.waiters {
		close(ch)
	}
}

func (s *LogService) evictOneNonFinalLocked() bool {
	for i, id := range s.order {
		if existing, ok := s.pending[id]; ok && !existing.final {
			delete(s.pending, id)
			s.order[i] = ""
			s.dropped.Add(1)
			return true
		}
	}
	return false
}

func (s *LogService) enqueue(item repository.Log, upsert bool, final bool) (chan struct{}, bool) {
	var done chan struct{}
	if final {
		done = make(chan struct{})
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, final
	}
	if existing, ok := s.pending[item.ID]; ok {
		// 终态不可被非终态覆盖
		if existing.final && !final {
			s.mu.Unlock()
			return nil, false
		}
		existing.item = item
		existing.upsert = existing.upsert || upsert
		existing.final = existing.final || final
		if done != nil {
			existing.waiters = append(existing.waiters, done)
		}
	} else {
		if len(s.pending) >= maxPendingLogWrites {
			if !final {
				s.dropped.Add(1)
				s.mu.Unlock()
				return nil, false
			}
			// 队列满时优先淘汰最老的非终态中间日志，确保终态有界落盘
			if !s.evictOneNonFinalLocked() {
				s.mu.Unlock()
				return nil, true
			}
		}
		op := &pendingLogWrite{item: item, upsert: upsert, final: final}
		if done != nil {
			op.waiters = []chan struct{}{done}
		}
		s.pending[item.ID] = op
		s.order = append(s.order, item.ID)
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
	s.mu.Unlock()
	return done, false
}

// Close 优雅关闭后台日志队列，在超时预算内排空待写日志。
func (s *LogService) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.notify)
		s.mu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *LogService) List(ctx context.Context, startDate string, endDate string, page int, pageSize int) ([]repository.Log, int64, error) {
	return s.repo.Logs(ctx, startDate, endDate, page, pageSize)
}

func (s *LogService) Create(ctx context.Context, summary string, detail map[string]any) (repository.Log, error) {
	item := repository.Log{ID: uuid.NewString()[:32], Time: time.Now(), Summary: summary, Detail: detail}
	return item, s.repo.SaveLog(ctx, item)
}

func (s *LogService) NewCallLog(identity Identity, endpoint string, model string, summary string, requestText string, started time.Time) *CallLog {
	if started.IsZero() {
		started = time.Now()
	}
	stamp := started.Format("2006-01-02 15:04:05")
	events := []map[string]any{{"time": stamp, "elapsed_ms": int64(0), "message": "调用已接收"}}
	detail := map[string]any{"key_id": identity.ID, "key_name": identity.Name, "role": identity.Role, "endpoint": endpoint, "model": model, "started_at": stamp, "updated_at": stamp, "duration_ms": int64(0), "status": "running", "stage": "调用已接收", "events": events}
	if requestText != "" {
		value := []rune(requestText)
		if len(value) > 1000 {
			requestText = string(value[:999]) + "…"
		}
		detail["request_text"] = requestText
	}
	id := uuid.NewString()[:32]
	call := &CallLog{
		service:     s,
		identity:    identity,
		id:          id,
		summary:     summary,
		started:     started,
		detail:      detail,
		events:      events,
		lastFlushed: started,
	}
	s.enqueue(repository.Log{
		ID:      id,
		Time:    started,
		Summary: summary + "调用已接收",
		Detail:  cloneLogDetail(detail, events),
	}, true, false)
	return call
}

func (l *CallLog) Add(message string, detail map[string]any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.finished {
		l.mu.Unlock()
		return
	}
	now := time.Now()
	event := map[string]any{"time": now.Format("2006-01-02 15:04:05"), "elapsed_ms": time.Since(l.started).Milliseconds(), "message": message}
	if len(detail) > 0 {
		copied := make(map[string]any, len(detail))
		for k, v := range detail {
			copied[k] = v
		}
		event["detail"] = copied
	}
	l.events = append(l.events, event)
	l.detail["updated_at"], l.detail["duration_ms"], l.detail["stage"], l.detail["events"] = event["time"], event["elapsed_ms"], message, l.events
	shouldFlush := now.Sub(l.lastFlushed) >= callLogFlushInterval && l.id != ""
	if shouldFlush {
		l.lastFlushed = now
		item := repository.Log{
			ID:      l.id,
			Time:    l.started,
			Summary: l.summary + message,
			Detail:  cloneLogDetail(l.detail, l.events),
		}
		// 持 l.mu 入队（s.mu 永不反向获取 l.mu），严格保证非终态快照绝不会排在 Save 终态之后
		_, _ = l.service.enqueue(item, false, false)
	}
	l.mu.Unlock()
}

func (l *CallLog) Update(detail map[string]any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished {
		return
	}
	for key, value := range detail {
		l.detail[key] = value
	}
	l.detail["updated_at"], l.detail["duration_ms"] = time.Now().Format("2006-01-02 15:04:05"), time.Since(l.started).Milliseconds()
}

func (l *CallLog) Save(suffix string, status string, detail map[string]any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.finished {
		l.mu.Unlock()
		return
	}
	l.finished = true
	for key, value := range detail {
		l.detail[key] = value
	}
	now := time.Now()
	event := map[string]any{"time": now.Format("2006-01-02 15:04:05"), "elapsed_ms": time.Since(l.started).Milliseconds(), "message": suffix}
	l.events = append(l.events, event)
	l.detail["ended_at"], l.detail["updated_at"], l.detail["duration_ms"], l.detail["status"], l.detail["stage"], l.detail["events"] = event["time"], event["time"], event["elapsed_ms"], status, suffix, l.events
	item := repository.Log{
		ID:      l.id,
		Time:    l.started,
		Summary: l.summary + suffix,
		Detail:  cloneLogDetail(l.detail, l.events),
	}
	var (
		done           chan struct{}
		directFallback bool
	)
	if item.ID != "" {
		done, directFallback = l.service.enqueue(item, true, true)
	}
	l.mu.Unlock()

	if directFallback {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := l.service.repo.SaveLog(ctx, item); err != nil {
			l.service.failed.Add(1)
			log.Printf("回退写入调用日志失败 (id=%s): %v", item.ID, err)
		}
		cancel()
		return
	}
	if done != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
}

func cloneLogDetail(detail map[string]any, events []map[string]any) map[string]any {
	out := make(map[string]any, len(detail))
	for k, v := range detail {
		out[k] = v
	}
	copiedEvents := make([]map[string]any, len(events))
	for i, ev := range events {
		item := make(map[string]any, len(ev))
		for k, v := range ev {
			item[k] = v
		}
		copiedEvents[i] = item
	}
	out["events"] = copiedEvents
	return out
}

func (s *LogService) Delete(ctx context.Context, ids []string) (int64, error) {
	return s.repo.DeleteLogs(ctx, ids)
}

func (s *LogService) CleanupExpired(ctx context.Context, cutoff time.Time) error {
	return s.repo.DeleteLogsBefore(ctx, cutoff)
}

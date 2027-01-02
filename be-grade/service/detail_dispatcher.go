package service

import (
	"context"
	"runtime/debug"
	"sync"
	"time"

	"github.com/asynccnu/ccnubox-be/be-grade/domain"
	"github.com/asynccnu/ccnubox-be/be-grade/events/producer"
	"github.com/asynccnu/ccnubox-be/be-grade/events/topic"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger"
	"github.com/asynccnu/ccnubox-be/common/pkg/saramax"
)

type DetailDispatcher struct {
	producer producer.Producer
	l        logger.Logger
	workers  int
	queue    chan string

	mu      sync.Mutex
	pending map[string]domain.NeedDetailGrade
	stop    <-chan struct{}
	done    chan struct{}
}

func NewDetailDispatcher(p producer.Producer, l logger.Logger) *DetailDispatcher {
	return &DetailDispatcher{
		producer: p, l: l, workers: 2,
		queue:   make(chan string, 256),
		pending: make(map[string]domain.NeedDetailGrade),
	}
}

// Start 仅首次调用的上下文决定生命周期，所有发送协程退出后关闭返回的通道，不支持重启。
func (d *DetailDispatcher) Start(ctx context.Context) <-chan struct{} {
	if d == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done != nil {
		return d.done
	}
	d.stop = ctx.Done()
	d.done = make(chan struct{})
	var wg sync.WaitGroup
	for range d.workers {
		wg.Go(func() { d.run(ctx) })
	}
	go func() {
		wg.Wait()
		// 停机不再补发，释放尚未出队的成绩快照。
		d.mu.Lock()
		d.pending = nil
		d.queue = nil
		d.mu.Unlock()
		close(d.done)
	}()
	return d.done
}

// 队列只存学号，覆盖待发快照时保留原顺序。丢弃的详情依赖后续刷新补发。
func (d *DetailDispatcher) enqueue(need domain.NeedDetailGrade) bool {
	if d == nil || d.producer == nil {
		return false
	}
	d.mu.Lock()
	select {
	case <-d.stop:
		d.mu.Unlock()
		d.warnDrop(need.StudentID, "详情派发已停止")
		return false
	default:
	}
	if _, ok := d.pending[need.StudentID]; !ok {
		if len(d.pending) >= cap(d.queue) {
			d.mu.Unlock()
			d.warnDrop(need.StudentID, "详情待发队列已满")
			return false
		}
		// 队列长度不超过待发学号数，锁内确认有空位后写入不会阻塞。
		d.queue <- need.StudentID
	}
	d.pending[need.StudentID] = need
	d.mu.Unlock()
	return true
}

func (d *DetailDispatcher) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-d.queue:
			d.mu.Lock()
			need := d.pending[id]
			delete(d.pending, id)
			d.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			d.send(ctx, need)
		}
	}
}

func (d *DetailDispatcher) send(ctx context.Context, need domain.NeedDetailGrade) {
	if d == nil || d.producer == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			d.logSendError(ctx, saramax.LogKeySendFailed+" 发送成绩详情事件 panic",
				logger.String("sid", need.StudentID), logger.Any("panic", r), logger.String("stack", string(debug.Stack())))
		}
	}()
	// 超时约束 SendGuard 等待令牌，进入 Sarama 同步发送后只能等网络超时。
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := d.producer.SendMessage(ctx, topic.GradeDetailEvent, need); err != nil {
		d.logSendError(ctx, saramax.LogKeySendFailed+" service: send detail event failed",
			logger.String("sid", need.StudentID), logger.Error(err))
	}
}

func (d *DetailDispatcher) warnDrop(studentID, reason string) {
	if d.l != nil {
		d.l.Warn(saramax.LogKeySendFailed+" "+reason, logger.String("sid", studentID))
	}
}

func (d *DetailDispatcher) logSendError(ctx context.Context, msg string, fields ...logger.Field) {
	if d.l != nil {
		d.l.WithContext(ctx).Error(msg, fields...)
	}
}

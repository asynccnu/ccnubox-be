package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/asynccnu/ccnubox-be/be-feed/domain"
	"github.com/asynccnu/ccnubox-be/be-feed/events/producer"
	"github.com/asynccnu/ccnubox-be/be-feed/events/topic"
	"github.com/asynccnu/ccnubox-be/be-feed/pkg/jpush"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/cache"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/model"
	feedv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/feed/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger"
	"github.com/asynccnu/ccnubox-be/common/pkg/saramax"
)

// FeedEventService
type FeedEventService interface {
	GetFeedEvents(ctx context.Context, studentId string) (feedEvents []domain.FeedEventVO, fail []domain.FeedEvent, err error)
	RetryFeedFailEvents(ctx context.Context, studentID string, events []domain.FeedEvent, push PushService) []ErrWithData
	ReadFeedEvent(ctx context.Context, studentID string, id int64) error
	ClearFeedEvent(ctx context.Context, studentId string, feedId int64, status string) error
	InsertEventList(ctx context.Context, feedEvents []domain.FeedEvent) error
	PublicFeedEvent(ctx context.Context, isAll bool, event domain.FeedEvent) (feedv1.PublishStatus, error)
}

// 定义错误结构体
var (
	GET_FEED_EVENT_ERROR    = errorx.FormatErrorFunc(feedv1.ErrorGetFeedEventError("获取feed失败"))
	CLEAR_FEED_EVENT_ERROR  = errorx.FormatErrorFunc(feedv1.ErrorGetFeedEventError("清除feed失败")) // 修正了文案
	PUBLIC_FEED_EVENT_ERROR = errorx.FormatErrorFunc(feedv1.ErrorPublicFeedEventError("发布feed失败"))
)

type feedEventService struct {
	feedEventDAO      dao.FeedEventDAO
	feedFailEventDAO  dao.FeedFailEventDAO
	feedEventCache    cache.FeedEventCache
	feedUserConfigDAO dao.FeedUserConfigDAO
	feedProducer      producer.Producer
	l                 logger.Logger
}

func NewFeedEventService(
	feedEventDAO dao.FeedEventDAO,
	feedEventCache cache.FeedEventCache,
	feedUserConfigDAO dao.FeedUserConfigDAO,
	feedFailEventDAO dao.FeedFailEventDAO,
	feedProducer producer.Producer,
	l logger.Logger,
) FeedEventService {
	return &feedEventService{
		feedEventCache:    feedEventCache,
		feedEventDAO:      feedEventDAO,
		feedUserConfigDAO: feedUserConfigDAO,
		feedFailEventDAO:  feedFailEventDAO,
		feedProducer:      feedProducer,
		l:                 l,
	}
}

// GetFeedEvents 根据查询条件查找 Feed 事件
func (s *feedEventService) GetFeedEvents(ctx context.Context, studentId string) (
	feedEvents []domain.FeedEventVO, fail []domain.FeedEvent, err error,
) {
	l := s.l.WithContext(ctx)

	events, err := s.feedEventDAO.GetFeedEventsByStudentId(ctx, studentId)
	if err != nil {
		return []domain.FeedEventVO{}, []domain.FeedEvent{}, GET_FEED_EVENT_ERROR(errorx.Errorf("service: dao get feed events failed, studentId: %s, err: %w", studentId, err))
	}
	// 转换 Model 为 VO
	feedEvents = convFeedEventFromModelToDomainVO(events)

	// 历史失败消息仍由读取触发异步重推；这里只读取，不消费。
	// 此处错误非致命，记录日志并跳过。
	failEvents, err := s.feedFailEventDAO.ListDueFeedFailEvents(ctx, studentId, legacyPushRetryLeaseSeconds, legacyPushRetryBatchSize)
	if err != nil {
		l.Warn("service: get feed fail events ignored", logger.String("studentId", studentId), logger.Error(err))
		return feedEvents, []domain.FeedEvent{}, nil
	}

	fail = convFeedFailEventFromModelToDomain(failEvents)

	return feedEvents, fail, nil
}

const (
	// Lease must exceed the entire bounded batch and the final state-write
	// window. JPush honors request cancellation (HTTP timeout 15 seconds).
	legacyPushRetryLeaseSeconds = int64(120)
	legacyPushRetryBatchTimeout = 45 * time.Second
	legacyPushRetryConcurrency  = 10
	legacyPushRetryBatchSize    = 100
)

// RetryFeedFailEvents only handles historical feed_fail_events. New messages
// already use the durable feed_push_deliveries worker. A failed or abandoned
// attempt leaves the row available to a later request after its lease expires.
// Provider-side duplicates still remain possible after an ambiguous response
// or crash after send/ack: this historical table has no persisted JPush CID.
func (s *feedEventService) RetryFeedFailEvents(ctx context.Context, studentID string, events []domain.FeedEvent, push PushService) []ErrWithData {
	ctx, cancel := context.WithTimeout(ctx, legacyPushRetryBatchTimeout)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []ErrWithData
	sem := make(chan struct{}, legacyPushRetryConcurrency)

launch:
	for _, event := range events {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break launch
		}
		wg.Add(1)
		go func(event domain.FeedEvent) {
			defer wg.Done()
			defer func() { <-sem }()
			err := s.retryFeedFailEvent(ctx, studentID, &event, push)
			if err != nil {
				mu.Lock()
				failures = append(failures, ErrWithData{FeedEvent: &event, Err: err})
				mu.Unlock()
			}
		}(event)
	}
	wg.Wait()
	return failures
}

func (s *feedEventService) retryFeedFailEvent(ctx context.Context, studentID string, event *domain.FeedEvent, push PushService) error {
	if event.StudentId != studentID || event.ID <= 0 {
		return errors.New("legacy push retry recipient or id mismatch")
	}
	claimedAt, claimed, err := s.feedFailEventDAO.ClaimFeedFailEvent(ctx, studentID, event.ID, legacyPushRetryLeaseSeconds)
	if err != nil || !claimed {
		return err
	}
	// Preparation can return nil for a disabled subscription or missing
	// device token. Neither is a successful provider send: retain the row
	// for a later eligible request instead of silently consuming it.
	// Use the existing durable worker's expiry decision for old reminder rows
	// too. An expired reminder must not wait forever for a device token.
	if !libraryPushExpired(&model.FeedEvent{Type: event.Type, ExtendFields: event.ExtendFields}, time.Now()) {
		prepared, _, err := push.PreparePushForDelivery(ctx, event)
		if err != nil || prepared == nil {
			return err
		}
		err = push.PushPreparedMSGWithCID(ctx, event, prepared, "")
		if err != nil && !errors.Is(err, jpush.ErrPushExpired) {
			// Do not delete or immediately release the record. A later request
			// can retry after the lease/backoff window, including after a crash.
			return err
		}
	}
	// Even after request timeout the final state write gets a short bounded
	// chance; a failed write still leaves the record for recovery.
	stateCtx, cancel := pushDeliveryStateContext(ctx)
	defer cancel()
	return s.feedFailEventDAO.CompleteFeedFailEvent(stateCtx, studentID, event.ID, claimedAt)
}

func (s *feedEventService) ReadFeedEvent(ctx context.Context, studentID string, id int64) error {
	if err := s.feedEventDAO.MarkFeedEventRead(ctx, studentID, id); err != nil {
		return errorx.Errorf("service: mark feed event read failed, sid: %s, id: %d, err: %w", studentID, id, err)
	}
	return nil
}

// ClearFeedEvent 清除指定用户的所有 Feed 事件
func (s *feedEventService) ClearFeedEvent(ctx context.Context, studentId string, feedEventId int64, status string) error {
	l := s.l.WithContext(ctx)
	if studentId == "" {
		return CLEAR_FEED_EVENT_ERROR(errorx.Errorf("service: student id is required"))
	}
	if feedEventId == 0 && status == "" {
		l.Info("service: clear feed event skip, missing params", logger.String("studentId", studentId))
		return nil
	}

	err := s.feedEventDAO.RemoveFeedEvent(ctx, studentId, feedEventId, status)
	if err != nil {
		return CLEAR_FEED_EVENT_ERROR(errorx.Errorf("service: dao remove feed event failed, studentId: %s, feedId: %d, status: %s, err: %w", studentId, feedEventId, status, err))
	}

	return nil
}

func (s *feedEventService) InsertEventList(ctx context.Context, feedEvents []domain.FeedEvent) error {
	for i := range feedEvents {
		if err := domain.ValidateFeedEventForStorage(feedEvents[i]); err != nil {
			return err
		}
	}
	_, _, err := s.feedEventDAO.StoreFeedEvents(ctx, convFeedEventsFromDomainToModel(feedEvents))
	if err != nil {
		return errorx.Errorf("service: store feed event batch failed: %w", err)
	}
	return nil
}

func (s *feedEventService) PublicFeedEvent(ctx context.Context, isAll bool, event domain.FeedEvent) (feedv1.PublishStatus, error) {
	if isAll && strings.TrimSpace(event.DedupeKey) == "" {
		return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(errorx.New("broadcast requires a stable dedupe_key"))
	}
	if strings.TrimSpace(event.DedupeKey) == "" {
		dedupeKey, err := newFeedEventDedupeKey()
		if err != nil {
			return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(err)
		}
		event.DedupeKey = dedupeKey
	}
	// 内部定时任务同样校验，避免把无法入库的消息发送到 Kafka 阻塞分区。
	validationEvent := event
	if isAll {
		validationEvent.StudentId = "broadcast"
	}
	if err := domain.ValidateFeedEventForStorage(validationEvent); err != nil {
		return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(err)
	}
	if strings.EqualFold(event.Type, "library") {
		enabled, err := s.feedUserConfigDAO.IsLibraryEnabled(ctx, event.StudentId)
		if err != nil {
			return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(errorx.Errorf("service: check library preference failed, sid: %s, err: %w", event.StudentId, err))
		}
		if !enabled {
			return feedv1.PublishStatus_SUPPRESSED_BY_ALLOW_LIST, nil
		}
	}

	if isAll {
		const batchSize = 50
		broadcastAt := time.Now()
		var lastId int64 = 0

		for {
			studentIds, newLastId, err := s.feedUserConfigDAO.GetStudentIdsByCursor(ctx, lastId, batchSize)
			if err != nil {
				return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(errorx.Errorf("service: get student ids by cursor failed, lastId: %d, err: %w", lastId, err))
			}

			if len(studentIds) == 0 {
				return feedv1.PublishStatus_ACCEPTED, nil
			}

			// 一次查询本批收件人是否已有该 key 的消息；失败后用相同 key 补发时，
			// 已落库的前缀不再重复发送到 Kafka。
			existing, err := s.feedEventDAO.DedupeKeyExistsBatch(ctx, studentIds, event.DedupeKey)
			if err != nil {
				return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(err)
			}
			for i := range studentIds {
				// Older queued official broadcasts must also exclude graduated users.
				if strings.EqualFold(event.Type, "muxi") && !domain.IsCurrentStudent(studentIds[i], broadcastAt) {
					continue
				}
				if err := ctx.Err(); err != nil {
					return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(err)
				}
				event.StudentId = studentIds[i]
				if existing[studentIds[i]] {
					continue
				}
				if err := s.feedProducer.SendMessage(ctx, topic.FeedEvent, event); err != nil {
					// 失败立即停止，不继续扫剩余用户向故障中的 Kafka 发送请求。
					s.l.WithContext(ctx).Error(saramax.LogKeySendFailed+" 群发中断，剩余收件人未推送，需用相同 dedupe_key 重跑",
						logger.String("studentId", event.StudentId), logger.String("dedupe_key", event.DedupeKey), logger.Error(err))
					return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(errorx.Errorf("service: broadcast failed, sid: %s, dedupe_key: %s: %w", event.StudentId, event.DedupeKey, err))
				}
			}

			lastId = newLastId
		}
	}

	duplicate, err := s.feedEventDAO.DedupeKeyExists(ctx, event.StudentId, event.DedupeKey)
	if err != nil {
		return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(err)
	}
	if duplicate {
		return feedv1.PublishStatus_DUPLICATE, nil
	}

	err = s.feedProducer.SendMessage(ctx, topic.FeedEvent, event)
	if err != nil {
		s.l.WithContext(ctx).Error(saramax.LogKeySendFailed+" 单条推送失败，消息未进入 Kafka",
			logger.String("studentId", event.StudentId), logger.String("dedupe_key", event.DedupeKey), logger.Error(err))
		return feedv1.PublishStatus_ACCEPTED, PUBLIC_FEED_EVENT_ERROR(errorx.Errorf("service: send single message failed, studentId: %s, err: %w", event.StudentId, err))
	}
	return feedv1.PublishStatus_ACCEPTED, nil
}

func newFeedEventDedupeKey() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errorx.Errorf("service: generate feed event id failed: %w", err)
	}
	return "message:" + hex.EncodeToString(random[:]), nil
}

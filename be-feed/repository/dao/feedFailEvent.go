package dao

import (
	"context"
	"database/sql"
	"errors"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/model"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"gorm.io/gorm"
)

// FeedFailEventDAO 接口定义
type FeedFailEventDAO interface {
	GetFeedFailEventsByStudentId(ctx context.Context, studentId string) ([]model.FeedFailEvent, error)
	DelFeedFailEventsByStudentId(ctx context.Context, studentId string, ids []int64) error
	InsertFeedFailEventList(ctx context.Context, events []model.FeedFailEvent) error
	ListDueFeedFailEvents(ctx context.Context, studentId string, leaseSeconds int64, limit int) ([]model.FeedFailEvent, error)
	ClaimFeedFailEvent(ctx context.Context, studentId string, id, leaseSeconds int64) (int64, bool, error)
	CompleteFeedFailEvent(ctx context.Context, studentId string, id, claimedAt int64) error
}

type feedFailEventDAO struct {
	gorm *gorm.DB
}

func NewFeedFailEventDAO(db *gorm.DB) FeedFailEventDAO {
	return &feedFailEventDAO{gorm: db}
}

// GetFeedFailEventsByStudentId 获取指定 StudentId 的失败 FeedEvent 列表
func (dao *feedFailEventDAO) GetFeedFailEventsByStudentId(ctx context.Context, studentId string) ([]model.FeedFailEvent, error) {
	var resp []model.FeedFailEvent
	err := withFeedSubscription(dao.gorm.WithContext(ctx).Model(&model.FeedFailEvent{}), "feed_fail_events").
		Select("feed_fail_events.*").
		Where("feed_fail_events.student_id = ?", studentId).
		Find(&resp).Error
	if err != nil {
		return nil, errorx.Errorf("dao: get feed fail events failed, sid: %s, err: %w", studentId, err)
	}
	return resp, nil
}

// DelFeedFailEventsByStudentId 只消费本次读取的失败消息，仍保留当前订阅关闭的类型。
func (dao *feedFailEventDAO) DelFeedFailEventsByStudentId(ctx context.Context, studentId string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	err := withFailFeedSubscription(dao.gorm.WithContext(ctx).Model(&model.FeedFailEvent{}), studentId).
		Where("student_id = ? AND id IN ?", studentId, ids).
		Delete(&model.FeedFailEvent{}).
		Error
	if err != nil {
		return errorx.Errorf("dao: delete feed fail events failed, sid: %s, err: %w", studentId, err)
	}
	return nil
}

// InsertFeedFailEventList 批量插入失败的 FeedEvent
func (dao *feedFailEventDAO) InsertFeedFailEventList(ctx context.Context, events []model.FeedFailEvent) error {
	if len(events) == 0 {
		return nil
	}
	err := dao.gorm.WithContext(ctx).Create(events).Error
	if err != nil {
		return errorx.Errorf("dao: batch insert feed fail events failed, count: %d, err: %w", len(events), err)
	}
	return nil
}

// legacyRetryClock returns constant SQL expressions, never user input.
// The service runs on MySQL; SQLite is supported for isolated tests.
func legacyRetryClock(db *gorm.DB) (string, error) {
	switch db.Dialector.Name() {
	case "mysql":
		return "UNIX_TIMESTAMP()", nil
	case "sqlite":
		return "CAST(strftime('%s','now') AS INTEGER)", nil
	default:
		return "", errors.New("unsupported legacy push retry database")
	}
}

// ListDueFeedFailEvents excludes rows already in flight/cooling down, caps each
// asynchronous batch, and prioritizes the oldest untouched rows over retries.
func (dao *feedFailEventDAO) ListDueFeedFailEvents(ctx context.Context, studentId string, leaseSeconds int64, limit int) ([]model.FeedFailEvent, error) {
	if leaseSeconds <= 0 || limit <= 0 {
		return nil, errors.New("invalid legacy push retry bounds")
	}
	db := dao.gorm.WithContext(ctx)
	clock, err := legacyRetryClock(db)
	if err != nil {
		return nil, err
	}
	var resp []model.FeedFailEvent
	err = withFeedSubscription(db.Model(&model.FeedFailEvent{}), "feed_fail_events").
		Select("feed_fail_events.*").
		Where("feed_fail_events.student_id = ?", studentId).
		Where("feed_fail_events.updated_at <= "+clock+" - ?", leaseSeconds).
		Order("feed_fail_events.updated_at ASC, feed_fail_events.id ASC").
		Limit(limit).Find(&resp).Error
	if err != nil {
		return nil, errorx.Errorf("dao: list due legacy push retries: %w", err)
	}
	return resp, nil
}

// ClaimFeedFailEvent leases only eligible historical failures. updated_at is a
// Unix-second timestamp; no schema migration is needed because the current
// producer no longer writes this legacy table. Use database time so different
// replicas cannot prematurely reclaim a row due to application clock skew.
// A row written by an older producer must also age by leaseSeconds before retry.
func (dao *feedFailEventDAO) ClaimFeedFailEvent(ctx context.Context, studentId string, id, leaseSeconds int64) (int64, bool, error) {
	if leaseSeconds <= 0 {
		return 0, false, errors.New("invalid legacy push retry lease")
	}
	db := dao.gorm.WithContext(ctx)
	clock, err := legacyRetryClock(db)
	if err != nil {
		return 0, false, err
	}
	var now int64
	var claimed bool
	// Pin the clock read and conditional update to one DB transaction.
	// No provider calls are made while holding this transaction.
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw("SELECT " + clock).Scan(&now).Error; err != nil {
			return errorx.Errorf("dao: read legacy push retry clock: %w", err)
		}
		result := withFailFeedSubscription(tx.Model(&model.FeedFailEvent{}), studentId).
			Where("student_id = ? AND id = ? AND updated_at <= ?", studentId, id, now-leaseSeconds).
			UpdateColumn("updated_at", now)
		if result.Error != nil {
			return errorx.Errorf("dao: claim legacy push retry: %w", result.Error)
		}
		claimed = result.RowsAffected == 1
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return now, claimed, nil
}

// CompleteFeedFailEvent consumes a successfully handled record only while it
// still belongs to this attempt. An older retry cannot delete a reclaimed row.
// Do not re-check the subscription: downstream handling has already completed.
func (dao *feedFailEventDAO) CompleteFeedFailEvent(ctx context.Context, studentId string, id, claimedAt int64) error {
	result := dao.gorm.WithContext(ctx).
		Where("student_id = ? AND id = ? AND updated_at = ?", studentId, id, claimedAt).
		Delete(&model.FeedFailEvent{})
	if result.Error != nil {
		return errorx.Errorf("dao: complete legacy push retry: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return sql.ErrNoRows
	}
	return nil
}

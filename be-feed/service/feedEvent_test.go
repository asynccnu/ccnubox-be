package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/be-feed/domain"
	"github.com/asynccnu/ccnubox-be/be-feed/events/producer"
	"github.com/asynccnu/ccnubox-be/be-feed/pkg/jpush"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/model"
	feedv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/feed/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"github.com/asynccnu/ccnubox-be/common/pkg/testx"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type broadcastProducer struct {
	producer.Producer
	calls  []domain.FeedEvent
	failAt int
}

func (p *broadcastProducer) SendMessage(_ context.Context, _ string, event domain.FeedEvent) error {
	p.calls = append(p.calls, event)
	if len(p.calls) == p.failAt {
		return errors.New("Kafka unavailable")
	}
	return nil
}

type broadcastUsers struct{ dao.FeedUserConfigDAO }

func (broadcastUsers) GetStudentIdsByCursor(_ context.Context, lastID int64, _ int) ([]string, int64, error) {
	if lastID == 0 {
		prefix := fmt.Sprintf("%d", time.Now().Year()-1)
		return []string{prefix + "0001", prefix + "0002", prefix + "0003"}, 3, nil
	}
	return nil, 3, nil
}

type broadcastEvents struct {
	dao.FeedEventDAO
	stored map[string]bool
	err    error
}

func (d broadcastEvents) DedupeKeyExists(_ context.Context, studentID, key string) (bool, error) {
	return d.stored[studentID+":"+key], d.err
}

func (d broadcastEvents) DedupeKeyExistsBatch(_ context.Context, studentIDs []string, key string) (map[string]bool, error) {
	if d.err != nil {
		return nil, d.err
	}
	existing := make(map[string]bool, len(studentIDs))
	for _, studentID := range studentIDs {
		if d.stored[studentID+":"+key] {
			existing[studentID] = true
		}
	}
	return existing, nil
}

type libraryPublishUsers struct {
	dao.FeedUserConfigDAO
	enabled bool
}

func (d libraryPublishUsers) IsLibraryEnabled(context.Context, string) (bool, error) {
	return d.enabled, nil
}

func TestSinglePublishDedupeByRecipientAndKey(t *testing.T) {
	for _, eventType := range []string{"muxi", "grade", "holiday", "energy", "feedback", "library"} {
		t.Run(eventType, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				studentID string
				key       string
				duplicate bool
			}{
				{name: "stored message", studentID: "a", key: "announcement", duplicate: true},
				{name: "different recipient", studentID: "b", key: "announcement"},
				{name: "different key", studentID: "a", key: "another"},
				{name: "generated key", studentID: "a"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := &broadcastProducer{}
					s := &feedEventService{feedProducer: p,
						feedEventDAO:      broadcastEvents{stored: map[string]bool{"a:announcement": true}},
						feedUserConfigDAO: libraryPublishUsers{enabled: true}}
					event := domain.FeedEvent{StudentId: tc.studentID, Type: eventType, DedupeKey: tc.key}
					status, err := s.PublicFeedEvent(context.Background(), false, event)
					if err != nil {
						t.Fatal(err)
					}
					if tc.duplicate {
						if status != feedv1.PublishStatus_DUPLICATE || len(p.calls) != 0 {
							t.Fatalf("duplicate was sent: status=%v calls=%+v", status, p.calls)
						}
						return
					}
					if status != feedv1.PublishStatus_ACCEPTED || len(p.calls) != 1 {
						t.Fatalf("new message was not sent: status=%v calls=%+v", status, p.calls)
					}
					sent := p.calls[0]
					if sent.StudentId != tc.studentID || sent.DedupeKey == "" || (tc.key != "" && sent.DedupeKey != tc.key) {
						t.Fatalf("unexpected event: %+v", sent)
					}
				})
			}
		})
	}
}

func TestPublishStopsOnDedupeLookupFailure(t *testing.T) {
	for _, broadcast := range []bool{false, true} {
		t.Run(fmt.Sprintf("broadcast=%t", broadcast), func(t *testing.T) {
			p := &broadcastProducer{}
			s := &feedEventService{feedProducer: p, feedUserConfigDAO: broadcastUsers{},
				feedEventDAO: broadcastEvents{err: errors.New("database unavailable")}}
			event := domain.FeedEvent{StudentId: "a", Type: "muxi", DedupeKey: "announcement"}
			if _, err := s.PublicFeedEvent(context.Background(), broadcast, event); err == nil {
				t.Fatal("dedupe lookup failure was ignored")
			}
			if len(p.calls) != 0 {
				t.Fatalf("sent without dedupe check: %+v", p.calls)
			}
		})
	}
}

func TestLibraryPublishStillHonorsPreferenceBeforeDedupe(t *testing.T) {
	p := &broadcastProducer{}
	s := &feedEventService{feedProducer: p, feedUserConfigDAO: libraryPublishUsers{enabled: false}}
	status, err := s.PublicFeedEvent(context.Background(), false, domain.FeedEvent{StudentId: "a", Type: "library", DedupeKey: "reminder"})
	if err != nil || status != feedv1.PublishStatus_SUPPRESSED_BY_ALLOW_LIST || len(p.calls) != 0 {
		t.Fatalf("status=%v err=%v calls=%+v", status, err, p.calls)
	}
}

func TestTargetedPublishRetrySkipsStoredRecipients(t *testing.T) {
	p := &broadcastProducer{failAt: 2}
	stored := map[string]bool{}
	s := &feedEventService{feedProducer: p, feedEventDAO: broadcastEvents{stored: stored},
		l: zapx.NewZapLogger(zap.NewNop())}
	event := domain.FeedEvent{Type: "muxi", DedupeKey: "muxi:targeted"}
	publish := func() error {
		for _, studentID := range []string{"a", "b", "c"} {
			event.StudentId = studentID
			if _, err := s.PublicFeedEvent(context.Background(), false, event); err != nil {
				return err
			}
		}
		return nil
	}
	if err := publish(); err == nil {
		t.Fatal("targeted publish hid partial failure")
	}
	if len(p.calls) != 2 || p.calls[1].StudentId != "b" {
		t.Fatalf("continued after failure: %+v", p.calls)
	}
	// Kafka 消费者已将第一位收件人的消息落库，再用原 key 重跑整个白名单。
	stored["a:"+event.DedupeKey] = true
	p.calls = nil
	p.failAt = 0
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 2 || p.calls[0].StudentId != "b" || p.calls[1].StudentId != "c" {
		t.Fatalf("resent stored recipient: %+v", p.calls)
	}
	for _, sent := range p.calls {
		if sent.DedupeKey != event.DedupeKey {
			t.Fatalf("retry changed dedupe key: %+v", sent)
		}
	}
}

func TestBroadcastStopsOnFailureAndReusesDedupeKey(t *testing.T) {
	p := &broadcastProducer{failAt: 2}
	stored := map[string]bool{}
	s := &feedEventService{feedProducer: p, feedUserConfigDAO: broadcastUsers{}, feedEventDAO: broadcastEvents{stored: stored},
		l: zapx.NewZapLogger(zap.NewNop())}
	event := domain.FeedEvent{Type: "muxi", DedupeKey: "announcement"}
	if _, err := s.PublicFeedEvent(context.Background(), true, event); err == nil {
		t.Fatal("broadcast hid partial failure")
	}
	if len(p.calls) != 2 || p.calls[1].StudentId != fmt.Sprintf("%d0002", time.Now().Year()-1) {
		t.Fatalf("continued after failure: %+v", p.calls)
	}
	stored[fmt.Sprintf("%d0001:announcement", time.Now().Year()-1)] = true
	p.calls = nil
	p.failAt = 0
	if _, err := s.PublicFeedEvent(context.Background(), true, event); err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 2 || p.calls[0].StudentId != fmt.Sprintf("%d0002", time.Now().Year()-1) || p.calls[1].StudentId != fmt.Sprintf("%d0003", time.Now().Year()-1) {
		t.Fatalf("resent completed prefix: %+v", p.calls)
	}
	for _, sent := range p.calls {
		if sent.DedupeKey != event.DedupeKey {
			t.Fatal("retry changed dedupe key")
		}
	}
}

func TestBroadcastRejectsMissingKeyBeforeSending(t *testing.T) {
	p := &broadcastProducer{}
	s := &feedEventService{feedProducer: p, l: zapx.NewZapLogger(zap.NewNop())}
	if _, err := s.PublicFeedEvent(context.Background(), true, domain.FeedEvent{Type: "muxi"}); err == nil {
		t.Fatal("broadcast accepted missing dedupe key")
	}
	if len(p.calls) != 0 {
		t.Fatal("sent invalid broadcast")
	}
}

func TestLegacyOfficialBroadcastSkipsGraduatedAndMalformedIDs(t *testing.T) {
	p := &broadcastProducer{}
	current := fmt.Sprintf("%d0001", time.Now().Year()-1)
	users := &officialUsersStub{batches: [][]string{{"19990001", "bad"}, {current, "20990001"}}}
	s := &feedEventService{feedProducer: p, feedUserConfigDAO: users, feedEventDAO: broadcastEvents{stored: map[string]bool{}}, l: zapx.NewZapLogger(zap.NewNop())}
	if _, err := s.PublicFeedEvent(context.Background(), true, domain.FeedEvent{Type: "muxi", DedupeKey: "legacy"}); err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 1 || p.calls[0].StudentId != current || len(users.cursors) != 3 {
		t.Fatalf("events=%+v cursors=%v", p.calls, users.cursors)
	}
}

func newFeedServiceTestDB(t *testing.T, config *gorm.Config) *gorm.DB {
	t.Helper()
	if db := testx.MySQL(t); db != nil {
		if config.Logger != nil {
			db = db.Session(&gorm.Session{Logger: config.Logger})
		}
		return db
	}
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared&_busy_timeout=5000", t.Name())), config)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestGetFeedEventsHidesHistoryAndLegacyFailuresUntilEnabled(t *testing.T) {
	db := newFeedServiceTestDB(t, &gorm.Config{})
	serializeLegacySQLiteDB(t, db)
	if err := db.AutoMigrate(&model.FeedEvent{}, &model.FeedFailEvent{}, &model.FeedUserConfig{}, &model.FeedPushDelivery{}); err != nil {
		t.Fatal(err)
	}
	const sid = "20260001"
	config := model.FeedUserConfig{StudentId: sid, PushConfig: 0}
	if err := db.Create(&config).Error; err != nil {
		t.Fatal(err)
	}
	event := model.FeedEvent{StudentId: sid, Type: "GrAdE", DedupeKey: "old", ExtendFields: model.ExtendFields{}}
	failed := model.FeedFailEvent{StudentId: sid, Type: "GrAdE", ExtendFields: model.ExtendFields{}}
	if err := db.Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&failed).Error; err != nil {
		t.Fatal(err)
	}
	ageLegacyFailure(t, db, failed.ID)
	delivery := model.FeedPushDelivery{FeedEventID: event.ID, StudentId: sid, Status: model.PushDeliverySuppressed}
	if err := db.Create(&delivery).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, dao.NewFeedUserConfigDAO(db), dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	ctx := context.Background()
	consumed := false
	for _, enabled := range []bool{false, true, false, true} {
		bits := uint16(0)
		if enabled {
			bits = 1 << model.GradePos
		}
		if err := db.Model(&config).Update("push_config", bits).Error; err != nil {
			t.Fatal(err)
		}
		events, fail, err := svc.GetFeedEvents(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if !enabled && (len(events) != 0 || len(fail) != 0) {
			t.Fatalf("disabled leaked events=%v fail=%v", events, fail)
		}
		if enabled && (len(events) != 1 || events[0].Type != "grade") {
			t.Fatalf("history not restored: %v", events)
		}
		wantFail := 0
		if enabled && !consumed {
			wantFail = 1
			consumed = true
		}
		if len(fail) != wantFail {
			t.Fatalf("legacy failures=%d, want=%d", len(fail), wantFail)
		}
		if errs := svc.RetryFeedFailEvents(ctx, sid, fail, &legacyPushStub{}); len(errs) > 0 {
			t.Fatalf("retry errors=%v", errs)
		}
		for _, event := range fail {
			if event.Type != "grade" {
				t.Fatalf("failure type=%s", event.Type)
			}
		}
	}
	var count int64
	if err := db.Unscoped().Model(&model.FeedFailEvent{}).Where("deleted_at IS NOT NULL").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("legacy failure not consumed: %d %v", count, err)
	}
	if err := db.First(&delivery, delivery.ID).Error; err != nil || delivery.Status != model.PushDeliverySuppressed {
		t.Fatalf("cancelled delivery restored: %+v err=%v", delivery, err)
	}
}

type failEventsAfterReadDAO struct {
	dao.FeedFailEventDAO
	afterRead func() error
}

func (d *failEventsAfterReadDAO) ListDueFeedFailEvents(ctx context.Context, studentId string, leaseSeconds int64, limit int) ([]model.FeedFailEvent, error) {
	events, err := d.FeedFailEventDAO.ListDueFeedFailEvents(ctx, studentId, leaseSeconds, limit)
	if err != nil {
		return nil, err
	}
	if d.afterRead != nil {
		if err := d.afterRead(); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func TestGetFeedEventsOnlyConsumesReadFailures(t *testing.T) {
	db := newFeedServiceTestDB(t, &gorm.Config{})
	serializeLegacySQLiteDB(t, db)
	if err := db.AutoMigrate(&model.FeedEvent{}, &model.FeedFailEvent{}, &model.FeedUserConfig{}, &model.FeedPushDelivery{}); err != nil {
		t.Fatal(err)
	}
	const sid = "20260001"
	config := model.FeedUserConfig{StudentId: sid, PushConfig: 1 << model.GradePos}
	if err := db.Create(&config).Error; err != nil {
		t.Fatal(err)
	}
	failures := []model.FeedFailEvent{
		{StudentId: sid, Type: "grade"},
		{StudentId: sid, Type: "muxi"},
		{StudentId: "20260002", Type: "grade"},
	}
	if err := db.Create(&failures).Error; err != nil {
		t.Fatal(err)
	}
	for _, failure := range failures {
		ageLegacyFailure(t, db, failure.ID)
	}
	ctx := context.Background()
	configDAO := dao.NewFeedUserConfigDAO(db)
	failDAO := &failEventsAfterReadDAO{FeedFailEventDAO: dao.NewFeedFailEventDAO(db)}
	newFailure := model.FeedFailEvent{StudentId: sid, Type: "grade"}
	// 固定交错顺序：读取 grade 后开启 muxi，并插入一条同类型新记录，再执行消费删除。
	failDAO.afterRead = func() error {
		if _, err := configDAO.ChangeConfigBits(ctx, sid, map[int]bool{model.MuxiPos: true}, nil); err != nil {
			return err
		}
		if err := db.Create(&newFailure).Error; err != nil {
			return err
		}
		ageLegacyFailure(t, db, newFailure.ID)
		return nil
	}
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, configDAO, failDAO, nil, zapx.NewZapLogger(zap.NewNop()))
	_, failed, err := svc.GetFeedEvents(ctx, sid)
	if err != nil || len(failed) != 1 || failed[0].ID != failures[0].ID {
		t.Fatalf("consumed failures=%v err=%v", failed, err)
	}
	if errs := svc.RetryFeedFailEvents(ctx, sid, failed, &legacyPushStub{}); len(errs) > 0 {
		t.Fatalf("retry errors=%v", errs)
	}
	var remaining []model.FeedFailEvent
	if err := db.Order("id ASC").Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	wantIDs := []int64{failures[1].ID, failures[2].ID, newFailure.ID}
	if len(remaining) != len(wantIDs) {
		t.Fatalf("unread failures=%v wantIDs=%v", remaining, wantIDs)
	}
	for i := range wantIDs {
		if remaining[i].ID != wantIDs[i] {
			t.Fatalf("remaining[%d]=%d want=%d", i, remaining[i].ID, wantIDs[i])
		}
	}
	failDAO.afterRead = nil
	_, failed, err = svc.GetFeedEvents(ctx, sid)
	if err != nil || len(failed) != 2 {
		t.Fatalf("next read failures=%v err=%v", failed, err)
	}
	if errs := svc.RetryFeedFailEvents(ctx, sid, failed, &legacyPushStub{}); len(errs) > 0 {
		t.Fatalf("retry errors=%v", errs)
	}
	var count int64
	if err := db.Model(&model.FeedFailEvent{}).Where("student_id = ?", sid).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unconsumed failures=%d err=%v", count, err)
	}
}

func TestAllowListReadRespectsZeroPartialAndSoftDeletedConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bits    uint16
		deleted bool
	}{
		{name: "zero"}, {name: "partial", bits: 48}, {name: "deleted", bits: model.DefaultPushConfig, deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFeedServiceTestDB(t, &gorm.Config{})
			if err := db.AutoMigrate(&model.FeedUserConfig{}); err != nil {
				t.Fatal(err)
			}
			config := model.FeedUserConfig{StudentId: "20260001", PushConfig: tc.bits}
			if err := db.Create(&config).Error; err != nil {
				t.Fatal(err)
			}
			if tc.deleted {
				if err := db.Delete(&config).Error; err != nil {
					t.Fatal(err)
				}
			}
			svc := NewFeedUserConfigService(nil, dao.NewFeedUserConfigDAO(db), nil)
			got, err := svc.FindOrCreateAllowList(context.Background(), config.StudentId)
			if err != nil {
				t.Fatal(err)
			}
			wantFeedbackAndLibrary := !tc.deleted && tc.bits == 48
			if got.Grade || got.Energy || got.Holiday || got.Muxi || got.FeedBack != wantFeedbackAndLibrary || got.Library == nil || *got.Library != wantFeedbackAndLibrary {
				t.Fatalf("config=%+v", got)
			}
		})
	}
}

func TestGetFeedEventsRetainsLegacyUntilAcknowledged(t *testing.T) {
	db := newFeedServiceTestDB(t, &gorm.Config{})
	if err := db.AutoMigrate(&model.FeedEvent{}, &model.FeedFailEvent{}, &model.FeedUserConfig{}); err != nil {
		t.Fatal(err)
	}
	const sid = "20260001"
	failure := model.FeedFailEvent{StudentId: sid, Type: "grade"}
	if err := db.Create(&failure).Error; err != nil {
		t.Fatal(err)
	}
	ageLegacyFailure(t, db, failure.ID)
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	_, failed, err := svc.GetFeedEvents(context.Background(), sid)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failures=%v err=%v", failed, err)
	}
	var count int64
	if err := db.Model(&model.FeedFailEvent{}).Where("id = ?", failure.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("legacy failure must persist before any successful retry: count=%d err=%v", count, err)
	}
}

type legacyPushStub struct {
	PushService
	calls            atomic.Int32
	err              error
	started, release chan struct{}
}

func (s *legacyPushStub) PreparePushForDelivery(context.Context, *domain.FeedEvent) (*PreparedPush, string, error) {
	return &PreparedPush{tokens: []string{"device"}}, "", nil
}

func (s *legacyPushStub) PushPreparedMSGWithCID(ctx context.Context, _ *domain.FeedEvent, _ *PreparedPush, _ string) error {
	if s.calls.Add(1) == 1 && s.started != nil {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.err
}

func ageLegacyFailure(t *testing.T, db *gorm.DB, id int64) {
	t.Helper()
	if err := db.Model(&model.FeedFailEvent{}).Where("id = ?", id).UpdateColumn("updated_at", time.Now().Add(-5*time.Minute).Unix()).Error; err != nil {
		t.Fatal(err)
	}
}

func newLegacyRetryTest(t *testing.T) (*gorm.DB, FeedEventService, model.FeedFailEvent, []domain.FeedEvent) {
	t.Helper()
	db := newFeedServiceTestDB(t, &gorm.Config{})
	serializeLegacySQLiteDB(t, db)
	if err := db.AutoMigrate(&model.FeedEvent{}, &model.FeedFailEvent{}, &model.FeedUserConfig{}); err != nil {
		t.Fatal(err)
	}
	row := model.FeedFailEvent{StudentId: "20260001", Type: "grade"}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	ageLegacyFailure(t, db, row.ID)
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	_, fail, err := svc.GetFeedEvents(context.Background(), row.StudentId)
	if err != nil || len(fail) != 1 {
		t.Fatalf("failures=%v err=%v", fail, err)
	}
	return db, svc, row, fail
}

func assertLegacyFailureCount(t *testing.T, db *gorm.DB, id int64, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(&model.FeedFailEvent{}).Where("id = ?", id).Count(&count).Error; err != nil || count != want {
		t.Fatalf("pending=%d want=%d err=%v", count, want, err)
	}
}

func TestLegacyRetryFailurePreservedAndRetriesAfterLease(t *testing.T) {
	db, svc, row, fail := newLegacyRetryTest(t)
	push := &legacyPushStub{err: errors.New("provider unavailable")}
	ctx := context.Background()
	if errs := svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 1 {
		t.Fatalf("errors=%v", errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 1)
	if errs := svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 0 || push.calls.Load() != 1 {
		t.Fatalf("duplicate attempt; calls=%d errors=%v", push.calls.Load(), errs)
	}
	ageLegacyFailure(t, db, row.ID)
	push.err = nil
	// This second service instance represents another request after recovery.
	recovered := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	_, again, err := recovered.GetFeedEvents(ctx, row.StudentId)
	if err != nil || len(again) != 1 {
		t.Fatalf("failed to recover pending row: %v %v", again, err)
	}
	if errs := recovered.RetryFeedFailEvents(ctx, row.StudentId, again, push); len(errs) != 0 || push.calls.Load() != 2 {
		t.Fatalf("retry calls=%d errors=%v", push.calls.Load(), errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 0)
}

func TestLegacyRetryConcurrentRequestsHaveSingleClaim(t *testing.T) {
	db, svc, row, fail := newLegacyRetryTest(t)
	ctx := context.Background()
	push := &legacyPushStub{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan []ErrWithData, 1)
	go func() { done <- svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push) }()
	select {
	case <-push.started:
	case <-time.After(time.Second):
		t.Fatal("first push not reached")
	}
	defer func() {
		select {
		case <-push.release:
		default:
			close(push.release)
		}
	}()
	assertLegacyFailureCount(t, db, row.ID, 1)
	other := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	_, same, err := other.GetFeedEvents(ctx, row.StudentId)
	if err != nil || len(same) != 0 {
		t.Fatalf("leased record should not appear in subsequent read: %v err=%v", same, err)
	}
	// A different replica could already have listed the row before our claim.
	if errs := other.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 0 || push.calls.Load() != 1 {
		t.Fatalf("duplicate claim: calls=%d errors=%v", push.calls.Load(), errs)
	}
	close(push.release)
	select {
	case errs := <-done:
		if len(errs) != 0 {
			t.Fatalf("retry errors=%v", errs)
		}
	case <-time.After(time.Second):
		t.Fatal("retry didn't complete")
	}
	assertLegacyFailureCount(t, db, row.ID, 0)
}

func TestLegacyRetryExpiredIsTerminal(t *testing.T) {
	db, svc, row, fail := newLegacyRetryTest(t)
	push := &legacyPushStub{err: jpush.ErrPushExpired}
	if errs := svc.RetryFeedFailEvents(context.Background(), row.StudentId, fail, push); len(errs) != 0 {
		t.Fatalf("errors=%v", errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 0)
}

func TestLegacyRetryOldLeaseCannotAcknowledgeReclaimedRow(t *testing.T) {
	db, _, row, _ := newLegacyRetryTest(t)
	ctx := context.Background()
	repo := dao.NewFeedFailEventDAO(db)
	// Existing in-flight worker has an expired lease. Simulate a crash
	// without waiting two minutes, then a new worker takes ownership.
	oldClaim := time.Now().Add(-5 * time.Minute).Unix()
	if err := db.Model(&model.FeedFailEvent{}).Where("id = ?", row.ID).UpdateColumn("updated_at", oldClaim).Error; err != nil {
		t.Fatal(err)
	}
	claimedAt, claimed, err := repo.ClaimFeedFailEvent(ctx, row.StudentId, row.ID, legacyPushRetryLeaseSeconds)
	if err != nil || !claimed || claimedAt <= oldClaim {
		t.Fatalf("claim=%d %v %v", claimedAt, claimed, err)
	}
	if err := repo.CompleteFeedFailEvent(ctx, row.StudentId, row.ID, oldClaim); err == nil {
		t.Fatal("old attempt acknowledged new claim")
	}
	assertLegacyFailureCount(t, db, row.ID, 1)
	if err := repo.CompleteFeedFailEvent(ctx, row.StudentId, row.ID, claimedAt); err != nil {
		t.Fatal(err)
	}
	assertLegacyFailureCount(t, db, row.ID, 0)
}

type failedLegacyAckDAO struct{ dao.FeedFailEventDAO }

func (d failedLegacyAckDAO) CompleteFeedFailEvent(context.Context, string, int64, int64) error {
	return errors.New("ack database unavailable")
}

func TestLegacyRetryFailedAckStillLeavesRecoverableRecord(t *testing.T) {
	db, _, row, fail := newLegacyRetryTest(t)
	ctx := context.Background()
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, failedLegacyAckDAO{dao.NewFeedFailEventDAO(db)}, nil, zapx.NewZapLogger(zap.NewNop()))
	push := &legacyPushStub{}
	if errs := svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 1 || push.calls.Load() != 1 {
		t.Fatalf("calls=%d errors=%v", push.calls.Load(), errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 1)
}

func TestLegacyRetryRechecksSubscriptionAtClaim(t *testing.T) {
	db, svc, row, fail := newLegacyRetryTest(t)
	ctx := context.Background()
	config := model.FeedUserConfig{StudentId: row.StudentId, PushConfig: 0}
	if err := db.Create(&config).Error; err != nil {
		t.Fatal(err)
	}
	push := &legacyPushStub{}
	if errs := svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 0 || push.calls.Load() != 0 {
		t.Fatalf("disabled push calls=%d errors=%v", push.calls.Load(), errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 1)
}

func serializeLegacySQLiteDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	if db.Dialector.Name() == "sqlite" {
		// SQLite shared-memory tables cannot support concurrent writes like
		// MySQL. Serialize individual SQL operations, while keeping the
		// actual push calls and overlapping requests concurrent.
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		sqlDB.SetMaxOpenConns(1)
	}
}

type afterClaimLegacyDAO struct {
	dao.FeedFailEventDAO
	afterClaim func() error
}

func (d afterClaimLegacyDAO) ClaimFeedFailEvent(ctx context.Context, sid string, id, lease int64) (int64, bool, error) {
	at, claimed, err := d.FeedFailEventDAO.ClaimFeedFailEvent(ctx, sid, id, lease)
	if err == nil && claimed && d.afterClaim != nil {
		err = d.afterClaim()
	}
	return at, claimed, err
}

func TestLegacyRetryRetainsSuppressedAfterClaim(t *testing.T) {
	for _, disable := range []bool{true, false} {
		t.Run(fmt.Sprintf("disable_after_claim=%t", disable), func(t *testing.T) {
			db, _, row, fail := newLegacyRetryTest(t)
			if err := db.AutoMigrate(&model.FeedUserToken{}); err != nil {
				t.Fatal(err)
			}
			repo := afterClaimLegacyDAO{FeedFailEventDAO: dao.NewFeedFailEventDAO(db)}
			if disable {
				repo.afterClaim = func() error {
					return db.Create(&model.FeedUserConfig{StudentId: row.StudentId, PushConfig: 0}).Error
				}
			}
			client := &deliveryPushClient{}
			push := NewPushService(client, dao.NewFeedUserConfigDAO(db), dao.NewUserFeedTokenDAO(db))
			svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, repo, nil, zapx.NewZapLogger(zap.NewNop()))
			if errs := svc.RetryFeedFailEvents(context.Background(), row.StudentId, fail, push); len(errs) != 0 {
				t.Fatalf("errors=%v", errs)
			}
			if len(client.pushes) != 0 {
				t.Fatal("suppressed retry pushed")
			}
			assertLegacyFailureCount(t, db, row.ID, 1)
		})
	}
}

func TestLegacyRetryDueListOldestFirstAndBounded(t *testing.T) {
	db, _, row, _ := newLegacyRetryTest(t)
	older := model.FeedFailEvent{StudentId: row.StudentId, Type: "grade"}
	fresh := model.FeedFailEvent{StudentId: row.StudentId, Type: "grade"}
	if err := db.Create(&older).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&fresh).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.FeedFailEvent{}).Where("id = ?", older.ID).UpdateColumn("updated_at", time.Now().Add(-10*time.Minute).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	repo := dao.NewFeedFailEventDAO(db)
	got, err := repo.ListDueFeedFailEvents(context.Background(), row.StudentId, legacyPushRetryLeaseSeconds, 1)
	if err != nil || len(got) != 1 || got[0].ID != older.ID {
		t.Fatalf("oldest due=%+v err=%v", got, err)
	}
	got, err = repo.ListDueFeedFailEvents(context.Background(), row.StudentId, legacyPushRetryLeaseSeconds, 100)
	if err != nil || len(got) != 2 || got[0].ID != older.ID || got[1].ID != row.ID {
		t.Fatalf("due=%+v err=%v (fresh must be excluded)", got, err)
	}
}

func TestLegacyRetryPastLibraryReminderNeverCallsProvider(t *testing.T) {
	db, _, row, _ := newLegacyRetryTest(t)
	ctx := context.Background()
	if err := db.Model(&row).Updates(map[string]any{
		"type":          "library",
		"extend_fields": model.ExtendFields{"notification_type": "START_30", "start_at": "1"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	ageLegacyFailure(t, db, row.ID)
	if err := db.Create(&model.FeedUserConfig{StudentId: row.StudentId, PushConfig: 1 << model.LibraryPos}).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewFeedEventService(dao.NewFeedEventDAO(db), nil, nil, dao.NewFeedFailEventDAO(db), nil, zapx.NewZapLogger(zap.NewNop()))
	_, fail, err := svc.GetFeedEvents(ctx, row.StudentId)
	if err != nil || len(fail) != 1 {
		t.Fatalf("failures=%v err=%v", fail, err)
	}
	push := &legacyPushStub{}
	if errs := svc.RetryFeedFailEvents(ctx, row.StudentId, fail, push); len(errs) != 0 || push.calls.Load() != 0 {
		t.Fatalf("expired pushes=%d errors=%v", push.calls.Load(), errs)
	}
	assertLegacyFailureCount(t, db, row.ID, 0)
}

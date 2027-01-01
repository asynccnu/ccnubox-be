package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/be-feed/domain"
	"github.com/asynccnu/ccnubox-be/be-feed/pkg/jpush"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/model"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"go.uber.org/zap"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestLibraryPushExpired(t *testing.T) {
	// 固定时钟，精确覆盖截止前一秒、截止时刻和截止后一秒。
	now := time.Unix(1700000000, 0)
	future := strconv.FormatInt(now.Unix()+1, 10)
	past := strconv.FormatInt(now.Unix()-1, 10)

	reminders := []struct {
		name             string
		eventType        string
		notificationType string
		field            string
	}{
		{"TEAM_INVITATION", "library", "TEAM_INVITATION", "expires_at"},
		{"normalized_invitation", "LiBrArY", " team_invitation ", "expires_at"},
		{"START_30", "library", "START_30", "start_at"},
		{"END_10", "library", "END_10", "end_at"},
		{"AWAY_60", "library", "AWAY_60", "end_at"},
		{"AWAY_80", "library", "AWAY_80", "end_at"},
		{"normalized_START_30", "LiBrArY", " \tstart_30\n", "start_at"},
		{"normalized_END_10", "LiBrArY", " \tend_10\n", "end_at"},
		{"normalized_AWAY_60", "LiBrArY", " \taway_60\n", "end_at"},
		{"normalized_AWAY_80", "LiBrArY", " \taway_80\n", "end_at"},
	}
	deadlines := []struct {
		name    string
		value   string
		missing bool
		want    bool
	}{
		{name: "future", value: future},
		{name: "at_deadline", value: strconv.FormatInt(now.Unix(), 10), want: true},
		{name: "past", value: past, want: true},
		{name: "missing", missing: true, want: true},
		{name: "empty", value: "", want: true},
		{name: "invalid", value: "invalid", want: true},
		{name: "overflow", value: "9223372036854775808", want: true},
		{name: "zero", value: "0", want: true},
		{name: "negative", value: "-1", want: true},
	}
	for _, reminder := range reminders {
		t.Run(reminder.name, func(t *testing.T) {
			for _, deadline := range deadlines {
				t.Run(deadline.name, func(t *testing.T) {
					// 另一时间字段与预期相反，防止误选字段或回退到另一字段。
					other := future
					if !deadline.want {
						other = past
					}
					fields := model.ExtendFields{
						"notification_type": reminder.notificationType,
						"start_at":          other,
						"end_at":            other,
					}
					if deadline.missing {
						delete(fields, reminder.field)
					} else {
						fields[reminder.field] = deadline.value
					}
					event := model.FeedEvent{Type: reminder.eventType, ExtendFields: fields}
					if got := libraryPushExpired(&event, now); got != deadline.want {
						t.Fatalf("libraryPushExpired(%+v) = %v, want %v", event, got, deadline.want)
					}
				})
			}
		})
	}

	// 普通通知、事实类消息及未知通知类型不受时间字段限制。
	unaffected := []struct {
		name             string
		eventType        string
		notificationType string
	}{
		{"ordinary", "muxi", ""},
		{"ordinary_START_30", "muxi", "START_30"},
		{"ordinary_END_10", "muxi", "END_10"},
		{"ordinary_AWAY_60", "muxi", "AWAY_60"},
		{"ordinary_AWAY_80", "muxi", "AWAY_80"},
		{"RESERVATION_DISCOVERED", "library", "RESERVATION_DISCOVERED"},
		{"BREACH", "library", "BREACH"},
		{"BLACKLISTED", "library", "BLACKLISTED"},
		{"TEAM_SUCCESS", "library", "TEAM_SUCCESS"},
		{"unknown", "library", "UNKNOWN"},
		{"missing_notification_type", "library", ""},
	}
	for _, tt := range unaffected {
		t.Run(tt.name, func(t *testing.T) {
			for _, deadline := range deadlines {
				t.Run(deadline.name, func(t *testing.T) {
					fields := model.ExtendFields{}
					if tt.notificationType != "" {
						fields["notification_type"] = tt.notificationType
					}
					if !deadline.missing {
						fields["start_at"] = deadline.value
						fields["end_at"] = deadline.value
					}
					event := model.FeedEvent{Type: tt.eventType, ExtendFields: fields}
					if libraryPushExpired(&event, now) {
						t.Fatalf("libraryPushExpired(%+v) = true, want false", event)
					}
				})
			}
		})
	}
}

type invitationDeliveryDAO struct {
	dao.PushDeliveryDAO
	dao.FeedUserConfigDAO
	event *model.FeedEvent
	cid   string
	state string
}

func (d *invitationDeliveryDAO) Claim(context.Context, int64) (bool, error) { return true, nil }
func (d *invitationDeliveryDAO) GetPushConfig(context.Context, string) (dao.PushConfigSnapshot, error) {
	return dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}, nil
}
func (d *invitationDeliveryDAO) GetFeedEvent(context.Context, int64) (*model.FeedEvent, error) {
	return d.event, nil
}
func (d *invitationDeliveryDAO) SaveCID(_ context.Context, _ int64, cid string) error {
	d.cid = cid
	return nil
}
func (d *invitationDeliveryDAO) MarkSent(context.Context, int64) error { d.state = "sent"; return nil }
func (d *invitationDeliveryDAO) MarkSuppressed(context.Context, int64) error {
	d.state = "suppressed"
	return nil
}
func (d *invitationDeliveryDAO) MarkRetry(context.Context, int64, int, int64, string, bool) error {
	d.state = "retry"
	return nil
}

type invitationDeliveryPush struct {
	PushService
	repo                *invitationDeliveryDAO
	expireDuringCID     bool
	err                 error
	cidCalls, pushCalls int
	targetCalls         int
	seenCID             string
	onCID               func()
}

func (p *invitationDeliveryPush) LoadPushTargets(_ context.Context, studentIDs []string) (*PushTargets, error) {
	p.targetCalls++
	targets := &PushTargets{users: make(map[string]pushTarget, len(studentIDs))}
	for _, studentID := range studentIDs {
		targets.users[studentID] = pushTarget{config: dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}, tokens: []string{"device"}}
	}
	return targets, nil
}
func (p *invitationDeliveryPush) GetPushCID(context.Context) (string, error) {
	p.cidCalls++
	if p.onCID != nil {
		p.onCID()
	}
	if p.expireDuringCID {
		p.repo.event.ExtendFields["expires_at"] = "1"
	}
	return "fixed-cid", nil
}
func (p *invitationDeliveryPush) PushPreparedMSGWithCID(_ context.Context, _ *domain.FeedEvent, _ *PreparedPush, cid string) error {
	p.pushCalls++
	p.seenCID = cid
	return p.err
}

func TestInvitationDeliveryExpiresAndReusesCID(t *testing.T) {
	for _, tc := range []struct {
		name              string
		past, duringCID   bool
		pushErr           error
		wantState         string
		wantPush, wantCID int
	}{
		{name: "past", past: true, wantState: "suppressed"},
		{name: "crosses_deadline", duringCID: true, wantState: "suppressed", wantCID: 1},
		{name: "subsecond_sentinel", pushErr: jpush.ErrPushExpired, wantState: "suppressed", wantPush: 1, wantCID: 1},
		{name: "sent", wantState: "sent", wantPush: 1, wantCID: 1},
		{name: "retry_same_cid", pushErr: errors.New("network error"), wantState: "retry", wantPush: 1, wantCID: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := time.Now().Add(time.Minute).Unix()
			if tc.past {
				deadline = 1
			}
			repo := &invitationDeliveryDAO{event: &model.FeedEvent{Type: "library", StudentId: "A", Source: "library", OccurredAt: 1, ExtendFields: model.ExtendFields{"notification_type": "TEAM_INVITATION", "team_id": "1", "expires_at": strconv.FormatInt(deadline, 10)}}}
			push := &invitationDeliveryPush{repo: repo, expireDuringCID: tc.duringCID, err: tc.pushErr}
			svc := &pushDeliveryService{dao: repo, gate: repo, push: push, log: zapx.NewZapLogger(zap.NewNop())}
			delivery := model.FeedPushDelivery{FeedEventID: 1, StudentId: "A"}
			delivery.ID = 1
			if err := svc.dispatchBatch(context.Background(), []model.FeedPushDelivery{delivery}); err != nil {
				t.Fatal(err)
			}
			if repo.state != tc.wantState || push.pushCalls != tc.wantPush || push.cidCalls != tc.wantCID || push.targetCalls != 1 {
				t.Fatalf("state=%s push=%d cid=%d targets=%d", repo.state, push.pushCalls, push.cidCalls, push.targetCalls)
			}
			if tc.wantState == "retry" {
				delivery.CID = repo.cid
				push.err = nil
				if err := svc.dispatchBatch(context.Background(), []model.FeedPushDelivery{delivery}); err != nil {
					t.Fatal(err)
				}
				if repo.state != "sent" || push.cidCalls != 1 || push.seenCID != "fixed-cid" || push.targetCalls != 2 {
					t.Fatal("CID changed on retry")
				}
			}
		})
	}
}

type invitationPushClient struct {
	jpush.PushClient
	data jpush.PushData
}

func (c *invitationPushClient) Push(_ context.Context, _ []string, data jpush.PushData) error {
	c.data = data
	return nil
}

func TestInvitationPushCarriesFixedDeadline(t *testing.T) {
	client := &invitationPushClient{}
	svc := &pushService{pushClient: client}
	event := &domain.FeedEvent{Type: "LIBRARY", Source: "library", OccurredAt: 1, ExtendFields: map[string]string{"notification_type": "TEAM_INVITATION", "team_id": "1", "expires_at": "123"}}
	if err := svc.PushPreparedMSGWithCID(context.Background(), event, &PreparedPush{tokens: []string{"device"}}, "cid"); err != nil {
		t.Fatal(err)
	}
	// 历史消息的类型大小写不一致，下发给极光的 content_type 统一取小写规范形式。
	if client.data.ExpiresAt == nil || client.data.ExpiresAt.Unix() != 123 || client.data.Cid != "cid" || client.data.ContentType != "library" {
		t.Fatalf("data=%+v", client.data)
	}
}

type deliveryPushClient struct {
	mu       sync.Mutex
	cidCalls int
	pushes   []jpush.PushData
	targets  [][]string
	pushErr  error
	onPush   func()
}

func (c *deliveryPushClient) GetCID(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cidCalls++
	return "stable-cid", nil
}
func (c *deliveryPushClient) Push(_ context.Context, tokens []string, data jpush.PushData) error {
	c.mu.Lock()
	c.targets = append(c.targets, append([]string(nil), tokens...))
	c.pushes = append(c.pushes, data)
	c.mu.Unlock()
	if c.onPush != nil {
		c.onPush()
	}
	return c.pushErr
}

type failingLibraryGate struct{ dao.FeedUserConfigDAO }

func (g *failingLibraryGate) GetPushConfig(context.Context, string) (dao.PushConfigSnapshot, error) {
	return dao.PushConfigSnapshot{}, errors.New("subscription gate unavailable")
}

type deliveryFaultDAO struct {
	dao.PushDeliveryDAO
	claimFalse bool
	saveErr    bool
	sentErr    bool
}

func (d *deliveryFaultDAO) Claim(ctx context.Context, id int64) (bool, error) {
	if d.claimFalse {
		return false, nil
	}
	return d.PushDeliveryDAO.Claim(ctx, id)
}
func (d *deliveryFaultDAO) SaveCID(ctx context.Context, id int64, cid string) error {
	if d.saveErr {
		return errors.New("save cid failed")
	}
	return d.PushDeliveryDAO.SaveCID(ctx, id, cid)
}
func (d *deliveryFaultDAO) MarkSent(ctx context.Context, id int64) error {
	if d.sentErr {
		return errors.New("mark sent failed")
	}
	return d.PushDeliveryDAO.MarkSent(ctx, id)
}

func TestPushAllowedSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name, label string
		config      dao.PushConfigSnapshot
		want        bool
	}{
		{"ordinary_missing", "muxi", dao.PushConfigSnapshot{}, true},
		{"library_missing", "library", dao.PushConfigSnapshot{}, false},
		{"explicit_zero", "muxi", dao.PushConfigSnapshot{Exists: true}, false},
		{"deleted", "muxi", dao.PushConfigSnapshot{Exists: true, Deleted: true, Config: model.DefaultPushConfig}, false},
		{"enabled", "library", dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}, true},
		{"unknown", "OTHER", dao.PushConfigSnapshot{}, false},
		{"case_insensitive", "LIBRARY", dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := pushAllowed(tt.label, tt.config); got != tt.want {
				t.Fatalf("pushAllowed=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestPushDeliveryPersistenceBranches(t *testing.T) {
	for _, scenario := range []string{"sent", "claim_false", "missing_event", "no_token", "disabled", "expired", "save_cid_error", "push_error", "mark_sent_error", "cancelled", "recipient_mismatch", "library_closed_before_send", "library_gate_error"} {
		t.Run(scenario, func(t *testing.T) {
			db := newFeedServiceTestDB(t, &gorm.Config{})
			var err error
			if err = db.AutoMigrate(&model.FeedEvent{}, &model.FeedPushDelivery{}, &model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			sid := "20260001"
			event := model.FeedEvent{StudentId: sid, Type: "muxi", Title: "通知", ExtendFields: model.ExtendFields{}}
			if scenario == "expired" || scenario == "library_closed_before_send" || scenario == "library_gate_error" {
				event.Type = "library"
				event.ExtendFields = model.ExtendFields{"notification_type": "START_30", "start_at": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)}
				if scenario == "expired" {
					event.ExtendFields["start_at"] = "1"
				}
			}
			if scenario == "recipient_mismatch" {
				event.StudentId = "different"
			}
			if scenario != "missing_event" {
				if err = db.Create(&event).Error; err != nil {
					t.Fatal(err)
				}
			}
			delivery := model.FeedPushDelivery{FeedEventID: event.ID, StudentId: sid, Status: model.PushDeliveryPending}
			if scenario == "missing_event" {
				delivery.FeedEventID = 999
			}
			if err = db.Create(&delivery).Error; err != nil {
				t.Fatal(err)
			}
			if scenario != "no_token" {
				if err = db.Create(&model.FeedUserToken{StudentId: sid, Token: "target"}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "disabled" || scenario == "library_closed_before_send" || scenario == "library_gate_error" {
				value := uint16(0)
				if scenario == "library_closed_before_send" || scenario == "library_gate_error" {
					value = model.DefaultPushConfig
				}
				if err = db.Create(&model.FeedUserConfig{StudentId: sid, PushConfig: value}).Error; err != nil {
					t.Fatal(err)
				}
			}
			client := &deliveryPushClient{}
			if scenario == "push_error" {
				client.pushErr = errors.New("push failed")
			}
			if scenario == "library_closed_before_send" {
				client.onPush = func() { t.Error("library closed but JPush called") }
			}
			fault := &deliveryFaultDAO{PushDeliveryDAO: dao.NewPushDeliveryDAO(db), claimFalse: scenario == "claim_false", saveErr: scenario == "save_cid_error", sentErr: scenario == "mark_sent_error"}
			push := NewPushService(client, dao.NewFeedUserConfigDAO(db), dao.NewUserFeedTokenDAO(db))
			svc := NewPushDeliveryService(fault, dao.NewFeedUserConfigDAO(db), push, nil, zapx.NewZapLogger(zap.NewNop())).(*pushDeliveryService)
			if scenario == "library_gate_error" {
				svc.gate = &failingLibraryGate{FeedUserConfigDAO: dao.NewFeedUserConfigDAO(db)}
			}
			if scenario == "library_closed_before_send" {
				// 在获取 CID 之后关闭偏好，验证最终门禁。
				client.onPush = nil
				clientClose := &closingPushClient{deliveryPushClient: client, db: db, sid: sid}
				svc.push = NewPushService(clientClose, dao.NewFeedUserConfigDAO(db), dao.NewUserFeedTokenDAO(db))
			}
			if scenario == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				client.onPush = cancel
			}
			err = svc.dispatchBatch(ctx, []model.FeedPushDelivery{delivery})
			if scenario == "cancelled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("dispatch error=%v, want context cancellation", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err = db.First(&delivery, delivery.ID).Error; err != nil {
				t.Fatal(err)
			}
			wantStatus := model.PushDeliverySuppressed
			switch scenario {
			case "sent", "cancelled":
				wantStatus = model.PushDeliverySent
			case "claim_false":
				wantStatus = model.PushDeliveryPending
			case "save_cid_error", "push_error", "mark_sent_error", "recipient_mismatch", "library_gate_error":
				wantStatus = model.PushDeliveryPending
				if delivery.Attempts != 1 {
					t.Fatalf("attempts=%d", delivery.Attempts)
				}
			}
			if delivery.Status != wantStatus {
				t.Fatalf("status=%s, want %s", delivery.Status, wantStatus)
			}
			shouldPush := scenario == "sent" || scenario == "push_error" || scenario == "mark_sent_error" || scenario == "cancelled"
			if (len(client.pushes) != 0) != shouldPush {
				t.Fatalf("pushes=%v", client.pushes)
			}
			if scenario == "save_cid_error" && delivery.CID != "" {
				t.Fatalf("CID saved despite error: %q", delivery.CID)
			}
			if scenario == "mark_sent_error" {
				fault.sentErr = false
				if err = svc.dispatchBatch(context.Background(), []model.FeedPushDelivery{delivery}); err != nil {
					t.Fatal(err)
				}
				if client.cidCalls != 1 || len(client.pushes) != 2 || client.pushes[1].Cid != "stable-cid" {
					t.Fatalf("CID not reused: calls=%d pushes=%v", client.cidCalls, client.pushes)
				}
			}
		})
	}
}

type closingPushClient struct {
	*deliveryPushClient
	db  *gorm.DB
	sid string
}

func (c *closingPushClient) GetCID(ctx context.Context) (string, error) {
	cid, err := c.deliveryPushClient.GetCID(ctx)
	if err == nil {
		err = c.db.Model(&model.FeedUserConfig{}).Where("student_id = ?", c.sid).Update("push_config", 0).Error
	}
	return cid, err
}

func TestPreparePushReadOnly(t *testing.T) {
	db := newFeedServiceTestDB(t, &gorm.Config{})
	var err error
	if err = db.AutoMigrate(&model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ids := []string{"one", "two"}
	for _, id := range ids {
		if err = db.Create(&model.FeedUserToken{StudentId: id, Token: id + "-token"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	push := NewPushService(&deliveryPushClient{}, dao.NewFeedUserConfigDAO(db), dao.NewUserFeedTokenDAO(db))
	ordinary := &domain.FeedEvent{StudentId: "one", Type: "muxi"}
	library := &domain.FeedEvent{StudentId: "one", Type: "library"}
	prepared, reason, err := push.PreparePushForDelivery(ctx, ordinary)
	if err != nil || prepared == nil || reason != "" {
		t.Fatalf("ordinary missing config: prepared=%v reason=%s err=%v", prepared, reason, err)
	}
	prepared, reason, err = push.PreparePushForDelivery(ctx, library)
	if err != nil || prepared != nil || reason != "suppressed_by_allow_list" {
		t.Fatalf("library missing config: prepared=%v reason=%s err=%v", prepared, reason, err)
	}
	var count int64
	if err = db.Model(&model.FeedUserConfig{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("config was created: count=%d err=%v", count, err)
	}
	if err = db.Migrator().DropTable(&model.FeedUserConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = push.PreparePushForDelivery(ctx, ordinary); err == nil {
		t.Fatal("config query error was treated as default allow")
	}
}

type pushTargetReadLogger struct {
	gormlogger.Interface
	configs atomic.Int64
	tokens  atomic.Int64
}

func (l *pushTargetReadLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	sql, _ := fc()
	if strings.HasPrefix(sql, "SELECT") {
		if strings.Contains(sql, "feed_user_configs") {
			l.configs.Add(1)
		}
		if strings.Contains(sql, "feed_user_tokens") {
			l.tokens.Add(1)
		}
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

func TestPushDeliveryBatchTargetReads(t *testing.T) {
	for _, count := range []int{0, 1, 10, 21, 100} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			counter := &pushTargetReadLogger{Interface: gormlogger.Default.LogMode(gormlogger.Silent)}
			db := newFeedServiceTestDB(t, &gorm.Config{Logger: counter})
			var err error
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			// SQLite 单连接避免表锁干扰；MySQL 保留并发连接验证真实行为。
			if db.Dialector.Name() == "sqlite" {
				sqlDB.SetMaxOpenConns(1)
			}
			if err = db.AutoMigrate(&model.FeedEvent{}, &model.FeedPushDelivery{}, &model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
				t.Fatal(err)
			}
			for _, sid := range []string{"one", "two", "three"} {
				if err = db.Create(&model.FeedUserToken{StudentId: sid, Token: sid + "-token"}).Error; err != nil {
					t.Fatal(err)
				}
			}
			deliveries := make([]model.FeedPushDelivery, 0, count)
			for i := 0; i < count; i++ {
				sid := []string{"one", "two", "three"}[i%3]
				event := model.FeedEvent{StudentId: sid, Type: "muxi", Title: sid, DedupeKey: strconv.Itoa(i), ExtendFields: model.ExtendFields{}}
				if err = db.Create(&event).Error; err != nil {
					t.Fatal(err)
				}
				delivery := model.FeedPushDelivery{FeedEventID: event.ID, StudentId: sid, Status: model.PushDeliveryPending}
				if err = db.Create(&delivery).Error; err != nil {
					t.Fatal(err)
				}
				deliveries = append(deliveries, delivery)
			}
			counter.configs.Store(0)
			counter.tokens.Store(0)
			client := &deliveryPushClient{}
			wantSent := count

			configDAO := dao.NewFeedUserConfigDAO(db)
			push := NewPushService(client, configDAO, dao.NewUserFeedTokenDAO(db))
			svc := NewPushDeliveryService(dao.NewPushDeliveryDAO(db), configDAO, push, nil, zapx.NewZapLogger(zap.NewNop())).(*pushDeliveryService)
			if err = svc.dispatchBatch(context.Background(), deliveries); err != nil {
				t.Fatal(err)
			}
			groups := int64((count + pushDeliveryMaxConcurrency - 1) / pushDeliveryMaxConcurrency)
			wantConfigs := groups + int64(count)
			wantTokens := int64(0)
			for start := 0; start < count; start += pushDeliveryMaxConcurrency {
				wantTokens += int64(min(3, count-start))
			}
			if counter.configs.Load() != wantConfigs || counter.tokens.Load() != wantTokens {
				t.Fatalf("config reads=%d, token reads=%d, want %d/%d", counter.configs.Load(), counter.tokens.Load(), wantConfigs, wantTokens)
			}
			var sent int64
			if err = db.Model(&model.FeedPushDelivery{}).Where("status = ?", model.PushDeliverySent).Count(&sent).Error; err != nil {
				t.Fatal(err)
			}
			if sent != int64(wantSent) || len(client.pushes) != wantSent || client.cidCalls != wantSent {
				t.Fatalf("sent=%d pushes=%d cidCalls=%d, want %d", sent, len(client.pushes), client.cidCalls, wantSent)
			}
			var suppressed int64
			if err = db.Model(&model.FeedPushDelivery{}).Where("status = ?", model.PushDeliverySuppressed).Count(&suppressed).Error; err != nil || suppressed != int64(count-wantSent) {
				t.Fatalf("suppressed=%d, want %d, err=%v", suppressed, count-wantSent, err)
			}
			for i, data := range client.pushes {
				if len(client.targets[i]) != 1 || client.targets[i][0] != data.Title+"-token" {
					t.Fatalf("wrong recipient: title=%s, tokens=%v", data.Title, client.targets[i])
				}
			}
		})
	}
}

func TestPushDeliveryPrefetchFailureDoesNotClaim(t *testing.T) {
	for _, scenario := range []string{"config_error", "token_error", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			db := newFeedServiceTestDB(t, &gorm.Config{})
			var err error
			if err = db.AutoMigrate(&model.FeedPushDelivery{}, &model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
				t.Fatal(err)
			}
			delivery := model.FeedPushDelivery{StudentId: "one", Status: model.PushDeliveryPending}
			if err = db.Create(&delivery).Error; err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch scenario {
			case "config_error":
				err = db.Migrator().DropTable(&model.FeedUserConfig{})
			case "token_error":
				err = db.Migrator().DropTable(&model.FeedUserToken{})
			case "cancelled":
				// 在配置预取完成时取消，不能进入认领阶段。
				err = db.Callback().Query().After("gorm:query").Register("test:cancel_prefetch", func(tx *gorm.DB) {
					if tx.Statement.Table == "feed_user_configs" {
						cancel()
					}
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			client := &deliveryPushClient{}
			configDAO := dao.NewFeedUserConfigDAO(db)
			push := NewPushService(client, configDAO, dao.NewUserFeedTokenDAO(db))
			svc := NewPushDeliveryService(dao.NewPushDeliveryDAO(db), configDAO, push, nil, zapx.NewZapLogger(zap.NewNop())).(*pushDeliveryService)
			if err = svc.dispatchBatch(ctx, []model.FeedPushDelivery{delivery}); err == nil {
				t.Fatal("prefetch failure was ignored")
			}
			if err = db.First(&delivery, delivery.ID).Error; err != nil {
				t.Fatal(err)
			}
			if delivery.Status != model.PushDeliveryPending || delivery.Attempts != 0 || delivery.CID != "" || len(client.pushes) != 0 || client.cidCalls != 0 {
				t.Fatalf("prefetch failure changed delivery: %+v, pushes=%v", delivery, client.pushes)
			}
		})
	}
}

func TestPushTargetsSnapshotMatchesSinglePreparation(t *testing.T) {
	db := newFeedServiceTestDB(t, &gorm.Config{})
	var err error
	if err = db.AutoMigrate(&model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
		t.Fatal(err)
	}
	configs := []model.FeedUserConfig{
		{StudentId: "enabled", PushConfig: model.DefaultPushConfig},
		{StudentId: "disabled", PushConfig: 0},
		{StudentId: "deleted", PushConfig: model.DefaultPushConfig},
	}
	if err = db.Create(&configs).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Delete(&configs[2]).Error; err != nil {
		t.Fatal(err)
	}
	ids := []string{"enabled", "disabled", "deleted", "missing", "no_token", "enabled", "", " invalid "}
	for _, id := range ids[:4] {
		if err = db.Create(&model.FeedUserToken{StudentId: id, Token: id + "-token"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	push := NewPushService(&deliveryPushClient{}, dao.NewFeedUserConfigDAO(db), dao.NewUserFeedTokenDAO(db))
	targets, err := push.LoadPushTargets(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets.users) != 5 {
		t.Fatalf("prefetched users=%d, want 5", len(targets.users))
	}
	for _, id := range ids {
		for _, label := range []string{"muxi", "library", "LIBRARY", "unknown"} {
			event := &domain.FeedEvent{StudentId: id, Type: label}
			single, singleReason, singleErr := push.PreparePushForDelivery(ctx, event)
			batch, batchReason, batchErr := targets.prepare(event)
			if singleErr != nil || batchErr != nil || singleReason != batchReason || fmt.Sprint(single) != fmt.Sprint(batch) {
				t.Fatalf("%s/%s: single=%v/%s/%v, batch=%v/%s/%v", id, label, single, singleReason, singleErr, batch, batchReason, batchErr)
			}
		}
	}
	// 预取后准备阶段不再访问数据库；缺失快照不能冒充缺失配置。
	if err = db.Migrator().DropTable(&model.FeedUserConfig{}, &model.FeedUserToken{}); err != nil {
		t.Fatal(err)
	}
	if prepared, _, err := targets.prepare(&domain.FeedEvent{StudentId: "enabled", Type: "muxi"}); err != nil || prepared == nil {
		t.Fatalf("in-memory preparation failed: %v, %v", prepared, err)
	}
	if _, _, err := targets.prepare(&domain.FeedEvent{StudentId: "not_prefetched", Type: "muxi"}); err == nil {
		t.Fatal("missing snapshot was treated as missing config")
	}
	if empty, err := push.LoadPushTargets(ctx, []string{"", " invalid "}); err != nil || len(empty.users) != 0 {
		t.Fatalf("invalid users triggered reads: %v, %v", empty, err)
	}
}

type finalConfigGate struct {
	dao.FeedUserConfigDAO
	config dao.PushConfigSnapshot
	err    error
	reads  int
}

func (g *finalConfigGate) GetPushConfig(context.Context, string) (dao.PushConfigSnapshot, error) {
	g.reads++
	return g.config, g.err
}

func TestEveryTypeRequiresLatestConfigBeforeSend(t *testing.T) {
	for _, label := range domain.FeedTypes() {
		for _, scenario := range []string{"closed_after_prefetch", "closed_during_cid", "deleted", "query_error", "missing", "feedback_library_only", "enabled"} {
			t.Run(label+"/"+scenario, func(t *testing.T) {
				const sid = "20260001"
				repo := &invitationDeliveryDAO{event: &model.FeedEvent{StudentId: sid, Type: strings.ToUpper(label)}}
				gate := &finalConfigGate{config: dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}}
				push := &invitationDeliveryPush{repo: repo}
				want := "suppressed"
				switch scenario {
				case "closed_after_prefetch":
					gate.config.Config = 0
				case "closed_during_cid":
					push.onCID = func() { gate.config.Config = 0 }
				case "deleted":
					gate.config.Deleted = true
				case "query_error":
					gate.err = errors.New("latest config unavailable")
					want = "retry"
				case "missing":
					gate.config = dao.PushConfigSnapshot{}
					if label != "library" {
						want = "sent"
					}
				case "feedback_library_only":
					gate.config.Config = 48
					if label == "feedback" || label == "library" {
						want = "sent"
					}
				case "enabled":
					want = "sent"
				}
				// 预取快照始终允许，只有最终配置检查才能阻止过时快照发送。
				targets := &PushTargets{users: map[string]pushTarget{sid: {config: dao.PushConfigSnapshot{Exists: true, Config: model.DefaultPushConfig}, tokens: []string{"device"}}}}
				svc := &pushDeliveryService{dao: repo, gate: gate, push: push, log: zapx.NewZapLogger(zap.NewNop())}
				delivery := model.FeedPushDelivery{FeedEventID: 1, StudentId: sid}
				delivery.ID = 1
				if err := svc.dispatchOne(context.Background(), delivery, targets); err != nil {
					t.Fatal(err)
				}
				wantPush := 0
				if want == "sent" {
					wantPush = 1
				}
				if repo.state != want || push.pushCalls != wantPush || gate.reads != 1 || push.cidCalls != 1 || repo.cid != "fixed-cid" {
					t.Fatalf("state=%s want=%s pushes=%d reads=%d cidCalls=%d cid=%s", repo.state, want, push.pushCalls, gate.reads, push.cidCalls, repo.cid)
				}
			})
		}
	}
}

func TestTimeSensitiveReminderPushCarriesBusinessDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, eventType, notificationType, field string
		value, other                             string
		expired                                  bool
		want                                     int64
	}{
		{"start", "library", "START_30", "start_at", "123", "456", false, 123},
		{"end", "LiBrArY", " end_10 ", "end_at", "456", "123", false, 456},
		{"away60", "library", "AWAY_60", "end_at", "456", "123", false, 456},
		{"away80", "library", "AWAY_80", "end_at", "456", "123", false, 456},
		{"missing", "library", "START_30", "start_at", "", "456", true, 0},
		{"malformed", "library", "END_10", "end_at", "invalid", "123", true, 0},
		{"negative", "library", "AWAY_60", "end_at", "-1", "123", true, 0},
		{"ordinary", "grade", "START_30", "start_at", "123", "456", false, 0},
		{"fact", "library", "TEAM_SUCCESS", "end_at", "456", "123", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &invitationPushClient{}
			svc := &pushService{pushClient: client}
			fields := map[string]string{"notification_type": tc.notificationType, "start_at": tc.other, "end_at": tc.other}
			fields[tc.field] = tc.value
			event := &domain.FeedEvent{Type: tc.eventType, ExtendFields: fields}
			err := svc.PushPreparedMSGWithCID(context.Background(), event, &PreparedPush{tokens: []string{"device"}}, "cid")
			if tc.expired {
				if !errors.Is(err, jpush.ErrPushExpired) || client.data.Cid != "" {
					t.Fatalf("malformed deadline must not send: err=%v data=%+v", err, client.data)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if client.data.ExpiresAt != nil {
					t.Fatalf("ordinary notification inherited TTL: %+v", client.data)
				}
			} else if client.data.ExpiresAt == nil || client.data.ExpiresAt.Unix() != tc.want {
				t.Fatalf("deadline=%v, want %d", client.data.ExpiresAt, tc.want)
			}
			if client.data.Cid != "cid" {
				t.Fatal("did not preserve CID")
			}
		})
	}
}

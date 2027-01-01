package service

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/asynccnu/ccnubox-be/be-feed/domain"
	"github.com/asynccnu/ccnubox-be/be-feed/pkg/jpush"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/dao"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"github.com/asynccnu/ccnubox-be/common/tool"
)

type pushService struct {
	pushClient        jpush.PushClient // 用于推送的客户端
	userFeedConfigDAO dao.FeedUserConfigDAO
	feedTokenDAO      dao.FeedTokenDAO
}

type PushService interface {
	GetPushCID(context.Context) (string, error)
	LoadPushTargets(ctx context.Context, studentIDs []string) (*PushTargets, error)
	PreparePush(ctx context.Context, pushData *domain.FeedEvent) (*PreparedPush, error)
	PreparePushForDelivery(ctx context.Context, pushData *domain.FeedEvent) (*PreparedPush, string, error)
	PushPreparedMSGWithCID(ctx context.Context, pushData *domain.FeedEvent, prepared *PreparedPush, cid string) error
	PushMSG(ctx context.Context, pushData *domain.FeedEvent) error
	PushMSGWithCID(ctx context.Context, pushData *domain.FeedEvent, cid string) error
	PushMSGS(ctx context.Context, pushDatas []domain.FeedEvent) []ErrWithData
}

// PreparedPush 保存已通过 Token 和推送开关检查的接收目标。
type PreparedPush struct {
	tokens []string
}

// PushTargets 仅在一个准备分组内共享，配置和 token 均按只读快照使用。
type PushTargets struct {
	users map[string]pushTarget
}

type pushTarget struct {
	config dao.PushConfigSnapshot
	tokens []string
}

func (targets *PushTargets) prepare(pushData *domain.FeedEvent) (*PreparedPush, string, error) {
	if !tool.IsValidStudentID(pushData.StudentId) {
		return nil, "suppressed_no_target_or_disabled", nil
	}
	target, exists := targets.users[pushData.StudentId]
	if !exists {
		// 未预取不等于配置缺失，不能据此使用默认允许规则。
		return nil, "", errorx.Errorf("service: push target not prefetched, sid: %s", pushData.StudentId)
	}
	prepared, reason := preparePushTarget(pushData.Type, target)
	return prepared, reason, nil
}

func preparePushTarget(label string, target pushTarget) (*PreparedPush, string) {
	if !pushAllowed(label, target.config) {
		return nil, "suppressed_by_allow_list"
	}
	if len(target.tokens) == 0 {
		return nil, "suppressed_no_target_or_disabled"
	}
	return &PreparedPush{tokens: target.tokens}, ""
}

type ErrWithData struct {
	FeedEvent *domain.FeedEvent `json:"feed_event"`
	Err       error             `json:"err"`
}

func NewPushService(
	pushClient jpush.PushClient,
	userFeedConfigDAO dao.FeedUserConfigDAO,
	feedTokenDAO dao.FeedTokenDAO,
) PushService {
	return &pushService{
		pushClient:        pushClient,
		userFeedConfigDAO: userFeedConfigDAO,
		feedTokenDAO:      feedTokenDAO,
	}
}

func (s *pushService) PushMSGS(ctx context.Context, pushDatas []domain.FeedEvent) []ErrWithData {
	errs := make([]ErrWithData, 0)
	concurrencyLimit := 10
	semaphore := make(chan struct{}, concurrencyLimit)
	var wg sync.WaitGroup
	var mu sync.Mutex // 保护 errs 切片的并发安全

	for _, pushData := range pushDatas {
		wg.Add(1)
		semaphore <- struct{}{}

		go func(data domain.FeedEvent) {
			defer wg.Done()
			defer func() { <-semaphore }()

			err := s.PushMSG(ctx, &data)
			if err != nil {
				mu.Lock()
				errs = append(errs, ErrWithData{
					FeedEvent: &data,
					Err:       err,
				})
				mu.Unlock()
			}
		}(pushData)
	}
	wg.Wait()

	return errs
}

func (s *pushService) LoadPushTargets(ctx context.Context, studentIDs []string) (*PushTargets, error) {
	targets := &PushTargets{users: make(map[string]pushTarget)}
	ids := make([]string, 0, len(studentIDs))
	for _, id := range studentIDs {
		if !tool.IsValidStudentID(id) {
			continue
		}
		if _, exists := targets.users[id]; !exists {
			targets.users[id] = pushTarget{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return targets, nil
	}
	configs, err := s.userFeedConfigDAO.GetPushConfigs(ctx, ids)
	if err != nil {
		return nil, errorx.Errorf("service: load push configs failed: %w", err)
	}
	tokens, err := s.feedTokenDAO.GetTokensBatch(ctx, ids)
	if err != nil {
		return nil, errorx.Errorf("service: load push tokens failed: %w", err)
	}
	for _, id := range ids {
		targets.users[id] = pushTarget{config: configs[id], tokens: tokens[id]}
	}
	return targets, nil
}

func (s *pushService) GetPushCID(ctx context.Context) (string, error) {
	cid, err := s.pushClient.GetCID(ctx)
	if err != nil {
		return "", errorx.Errorf("service: get jpush cid failed: %w", err)
	}
	return cid, nil
}

// 推送单条消息
func (s *pushService) PushMSG(ctx context.Context, pushData *domain.FeedEvent) error {
	return s.PushMSGWithCID(ctx, pushData, "")
}

func (s *pushService) PushMSGWithCID(ctx context.Context, pushData *domain.FeedEvent, cid string) error {
	prepared, err := s.PreparePush(ctx, pushData)
	if err != nil || prepared == nil {
		return err
	}
	return s.PushPreparedMSGWithCID(ctx, pushData, prepared, cid)
}

func (s *pushService) PreparePush(ctx context.Context, pushData *domain.FeedEvent) (*PreparedPush, error) {
	prepared, _, err := s.PreparePushForDelivery(ctx, pushData)
	return prepared, err
}

func (s *pushService) PreparePushForDelivery(ctx context.Context, pushData *domain.FeedEvent) (*PreparedPush, string, error) {
	if !tool.IsValidStudentID(pushData.StudentId) {
		return nil, "suppressed_no_target_or_disabled", nil
	}
	config, err := s.userFeedConfigDAO.GetPushConfig(ctx, pushData.StudentId)
	if err != nil {
		return nil, "", errorx.Errorf("service: get push config failed, sid: %s, err: %w", pushData.StudentId, err)
	}
	if !pushAllowed(pushData.Type, config) {
		return nil, "suppressed_by_allow_list", nil
	}
	tokens, err := s.feedTokenDAO.GetTokens(ctx, pushData.StudentId)
	if err != nil {
		return nil, "", errorx.Errorf("service: get tokens failed for push, sid: %s, err: %w", pushData.StudentId, err)
	}
	prepared, reason := preparePushTarget(pushData.Type, pushTarget{config: config, tokens: tokens})
	return prepared, reason, nil
}

func pushAllowed(label string, config dao.PushConfigSnapshot) bool {
	return config.Allows(label)
}

func (s *pushService) PushPreparedMSGWithCID(ctx context.Context, pushData *domain.FeedEvent, prepared *PreparedPush, cid string) error {
	if prepared == nil || len(prepared.tokens) == 0 {
		return nil
	}
	if err := domain.ValidateLibraryTeamInvitation(*pushData); err != nil {
		return jpush.ErrPushExpired
	}
	expires, err := libraryPushDeadline(pushData.Type, pushData.ExtendFields)
	if err != nil {
		return err
	}
	err = s.pushClient.Push(ctx, prepared.tokens, jpush.PushData{
		ExpiresAt:   expires,
		ContentType: domain.NormalizeFeedType(pushData.Type),
		Extras:      pushData.ExtendFields,
		MsgContent:  pushData.Content,
		Title:       pushData.Title,
		Cid:         cid,
	})
	if err != nil {
		return errorx.Errorf("service: jpush client call failed, sid: %s, tokens_count: %d, err: %w", pushData.StudentId, len(prepared.tokens), err)
	}
	return nil
}

// libraryPushDeadline shares the business deadline used by the durable worker
// with the JPush request. Missing/invalid metadata must not grant infinite TTL.
// Ordinary and factual notifications retain the provider's usual retention.
func libraryPushDeadline(eventType string, fields map[string]string) (*time.Time, error) {
	if !strings.EqualFold(eventType, "library") {
		return nil, nil
	}
	var field string
	switch strings.ToUpper(strings.TrimSpace(fields["notification_type"])) {
	case "TEAM_INVITATION":
		field = "expires_at"
	case "START_30":
		field = "start_at"
	case "END_10", "AWAY_60", "AWAY_80":
		field = "end_at"
	default:
		return nil, nil
	}
	value, err := strconv.ParseInt(fields[field], 10, 64)
	if err != nil || value <= 0 {
		return nil, jpush.ErrPushExpired
	}
	at := time.Unix(value, 0)
	return &at, nil
}

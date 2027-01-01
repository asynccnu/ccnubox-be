package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/asynccnu/ccnubox-be/be-grade/conf"
	"github.com/asynccnu/ccnubox-be/be-grade/crawler"
	"github.com/asynccnu/ccnubox-be/be-grade/domain"
	"github.com/asynccnu/ccnubox-be/be-grade/events/producer"
	"github.com/asynccnu/ccnubox-be/be-grade/events/topic"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/model"
	classlistv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/classlist/v1"
	gradev1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/grade/v1"
	userv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/user/v1"
	"github.com/asynccnu/ccnubox-be/common/bizpkg/proxy"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger"
	"github.com/asynccnu/ccnubox-be/common/pkg/saramax"
	"github.com/asynccnu/ccnubox-be/common/tool"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrGetGrade = tool.FormatCCNUErrorFunc(gradev1.ErrorGetGradeError("获取成绩失败"), gradev1.ErrorGetGradeError(tool.CCNUAccountInitializationRequiredMarker))
)

const defaultGradeRefreshInterval = 5 * time.Minute

type GradeService interface {
	GetGradeByTerm(ctx context.Context, req *domain.GetGradeByTermReq) ([]domain.Grade, error)
	GetGradeScore(ctx context.Context, studentId string) ([]domain.TypeOfGradeScore, error)
	GetUpdateScore(ctx context.Context, studentId string) ([]domain.Grade, error)
	UpdateDetailScore(ctx context.Context, need domain.NeedDetailGrade) error
	GetDistinctGradeType(ctx context.Context, stuID string) ([]string, error)
}

type gradeService struct {
	userClient       userv1.UserServiceClient
	proxyClient      proxy.Client
	classlistClient  classlistv1.ClasserClient
	gradeDAO         dao.GradeDAO
	snapshotVerified bool
	l                logger.Logger
	sf               singleflight.Group
	producer         producer.Producer
	refreshMu        sync.Mutex
	nextRefresh      map[string]time.Time
	refreshInterval  time.Duration
}

func NewGradeService(gradeDAO dao.GradeDAO, l logger.Logger, userClient userv1.UserServiceClient, classlistClient classlistv1.ClasserClient, proxyClient proxy.Client, producer producer.Producer, cfg *conf.ServerConf) GradeService {
	g := &gradeService{
		gradeDAO:        gradeDAO,
		l:               l,
		userClient:      userClient,
		proxyClient:     proxyClient,
		producer:        producer,
		classlistClient: classlistClient,
		nextRefresh:     make(map[string]time.Time),
		refreshInterval: defaultGradeRefreshInterval,
	}

	// 旧配置未声明通知开关时保持可用；关闭通知也不能阻断基础成绩同步。
	g.snapshotVerified = true
	if cfg != nil && cfg.NotificationConf != nil && cfg.NotificationConf.SnapshotVerified != nil {
		g.snapshotVerified = *cfg.NotificationConf.SnapshotVerified
	}
	return g
}

func (s *gradeService) GetGradeByTerm(ctx context.Context, req *domain.GetGradeByTermReq) ([]domain.Grade, error) {
	var (
		grades    []model.Grade
		fetchdata FetchGrades
		err       error
	)
	l := s.l.WithContext(ctx)
	if req.Refresh {
		// 强制更新：拉取远程
		fetchdata, err = s.fetchGradesWithSingleFlight(ctx, req.StudentID)
		if err != nil {
			l.Warn("service: force refresh failed", logger.String("sid", req.StudentID), logger.Error(err))
			return nil, ErrGetGrade(errorx.Errorf("service: force refresh fetch failed, sid: %s, err: %w", req.StudentID, err))
		}
		grades = fetchdata.final
		return modelConvDomainAndFilter(grades, req.Terms, req.Kcxzmcs), nil

	} else {
		// 优先查本地缓存
		grades, err = s.gradeDAO.FindGrades(ctx, req.StudentID, 0, 0)
		if err != nil {
			return nil, ErrGetGrade(errorx.Errorf("service: read cached grades failed, sid: %s, err: %w", req.StudentID, err))
		}
		if len(grades) == 0 {
			// 本地无数据，从远程拉取
			fetchdata, err = s.fetchGradesWithSingleFlight(ctx, req.StudentID)
			if err != nil {
				return nil, ErrGetGrade(errorx.Errorf("service: cache miss and fetch failed, sid: %s, err: %w", req.StudentID, err))
			}
			grades = fetchdata.final
			return modelConvDomainAndFilter(grades, req.Terms, req.Kcxzmcs), nil
		}

		// 本地有数据，异步触发一次更新
		s.refreshGradesInBackground(req.StudentID)

		return modelConvDomainAndFilter(grades, req.Terms, req.Kcxzmcs), nil
	}
}

func (s *gradeService) GetGradeScore(ctx context.Context, studentId string) ([]domain.TypeOfGradeScore, error) {
	grades, err := s.gradeDAO.FindGrades(ctx, studentId, 0, 0)
	if err != nil {
		return nil, ErrGetGrade(errorx.Errorf("service: read cached grade score failed, sid: %s, err: %w", studentId, err))
	}
	if len(grades) == 0 {
		fetchdata, err := s.fetchGradesWithSingleFlight(ctx, studentId)
		if err != nil {
			return nil, ErrGetGrade(errorx.Errorf("service: get grade score fetch failed, sid: %s, err: %w", studentId, err))
		}
		return aggregateGradeScore(fetchdata.final), nil
	}

	s.refreshGradesInBackground(studentId)

	return aggregateGradeScore(grades), nil
}

func (s *gradeService) GetUpdateScore(ctx context.Context, studentId string) ([]domain.Grade, error) {
	grades, err := s.fetchGradesWithSingleFlight(ctx, studentId)
	if err != nil {
		return nil, ErrGetGrade(errorx.Errorf("service: get update score failed, sid: %s, err: %w", studentId, err))
	}
	if len(grades.notify) == 0 {
		return nil, nil
	}
	return modelConvDomain(grades.notify), nil
}

func (s *gradeService) UpdateDetailScore(ctx context.Context, need domain.NeedDetailGrade) error {
	var ug *crawler.UnderGrad
	return s.updateDetailScore(ctx, need, func(ctx context.Context, grade model.Grade) (crawler.Score, error) {
		var err error
		if ug == nil {
			ug, err = s.newUGWithCookie(ctx, need.StudentID)
			if err != nil {
				return crawler.Score{}, err
			}
		}
		detail, err := ug.GetDetail(ctx, grade.StudentId, grade.JxbId, grade.KcId, grade.Cj)
		if errors.Is(err, crawler.ErrCookieTimeout) {
			ug, err = s.newUGWithCookie(ctx, need.StudentID)
			if err != nil {
				return crawler.Score{}, err
			}
			return ug.GetDetail(ctx, grade.StudentId, grade.JxbId, grade.KcId, grade.Cj)
		}
		return detail, err
	})
}

func (s *gradeService) updateDetailScore(ctx context.Context, need domain.NeedDetailGrade,
	fetch func(context.Context, model.Grade) (crawler.Score, error)) error {
	if need.StudentID == "" || len(need.Grades) == 0 {
		// 消息本身缺字段，重投不会成功，交给消费器按阈值决定保留位点还是跳过。
		return saramax.Permanent(errorx.New("invalid grade detail event: student or grades missing"))
	}
	// 消息只用来定位课程，处理时重新读取当前成绩，不能把积压消息中的旧快照写回。
	current, err := s.gradeDAO.FindGrades(ctx, need.StudentID, 0, 0)
	if err != nil {
		return err
	}
	requested := make(map[string]bool, len(need.Grades))
	for _, grade := range need.Grades {
		// 空 jxb_id 无法定位课程，入空 key 反而可能误匹配存量脏数据，直接跳过。
		if grade.JxbId == "" {
			s.l.WithContext(ctx).Warn("detail event 携带空 jxb_id，已跳过", logger.String("sid", need.StudentID))
			continue
		}
		requested[grade.JxbId] = true
	}
	var failures, retryable []error
	for _, grade := range current {
		// 兼容积压的旧详情任务，伪教学班 ID 不能传给上游详情接口。
		if !grade.HasRealJxbID() || !requested[grade.JxbId] || (grade.RegularGradePercent != RegularGradePercentMSG && grade.FinalGradePercent != FinalGradePercentMAG) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		detail, err := fetch(ctx, grade)
		if err != nil {
			// 认证、详情解析等确定性错误参与跳过计数；网络故障继续重试。
			err = classifyDetailError(err)
			s.l.WithContext(ctx).Warn(saramax.LogKeyConsumeRetry+" service: fetch partial detail failed",
				logger.String("sid", grade.StudentId), logger.String("jxb_id", grade.JxbId), logger.String("kc", grade.Kcmc), logger.Error(err))
			failures = append(failures, err)
			if !saramax.IsPermanent(err) {
				retryable = append(retryable, err)
			}
			continue
		}
		if detail.Cjxm3 == 0 && detail.Cjxm1 == 0 && detail.Cjxm3bl != "" && detail.Cjxm1bl != "" {
			continue
		}
		grade.RegularGradePercent = detail.Cjxm3bl
		grade.RegularGrade = detail.Cjxm3
		grade.FinalGradePercent = detail.Cjxm1bl
		grade.FinalGrade = detail.Cjxm1
		// 成功一科就保存，重投后跳过已完成部分，避免每次重试重复爬取整个列表。
		if err := s.gradeDAO.UpdateGradeDetails(ctx, []model.Grade{grade}); err != nil {
			return err
		}
	}
	// 同一消息含临时失败时不能携带 Permanent 标记，否则会连同未恢复的课程一起跳过。
	if len(retryable) > 0 {
		return errors.Join(retryable...)
	}
	return errors.Join(failures...)
}

func classifyDetailError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, crawler.ErrDetailParse) || errors.Is(err, crawler.ErrCookieTimeout) ||
		tool.IsCCNUAccountInitializationRequired(err) || userv1.IsIncorrectPasswordError(err) ||
		userv1.IsUserNotFoundError(err) || status.Code(err) == codes.Unauthenticated || status.Code(err) == codes.PermissionDenied {
		return saramax.Permanent(err)
	}
	return err
}

func (s *gradeService) fetchGradesWithSingleFlight(ctx context.Context, studentId string) (FetchGrades, error) {
	if err := ctx.Err(); err != nil {
		return FetchGrades{}, err
	}
	results := s.sf.DoChan(studentId, func() (interface{}, error) {
		// Shared work is bounded independently of the first caller's deadline;
		// any waiter can leave without canceling the other waiters' refresh.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		system, err := tool.XKSystemForStudent(studentId)
		if err != nil {
			return nil, err
		}

		cookieResp, err := s.userClient.GetCookie(ctx, &userv1.GetCookieRequest{StudentId: studentId, Type: string(system)})
		if err != nil {
			return nil, errorx.Errorf("service: rpc get cookie failed, sid: %s, err: %w", studentId, err)
		}
		stu, err := s.newStudent(studentId, cookieResp.Cookie)
		if err != nil {
			return nil, err
		}

		remote, err := stu.GetGrades(ctx, cookieResp.Cookie, 0, 0, 300)
		if errors.Is(err, crawler.ErrCookieTimeout) {
			cookieResp, err = s.userClient.GetCookie(ctx, &userv1.GetCookieRequest{StudentId: studentId, Type: string(system)})
			if err != nil {
				return nil, errorx.Errorf("service: retry rpc get cookie failed, sid: %s, err: %w", studentId, err)
			}
			stu, err = s.newStudent(studentId, cookieResp.Cookie)
			if err != nil {
				return nil, err
			}
			remote, err = stu.GetGrades(ctx, cookieResp.Cookie, 0, 0, 300)
		}

		if err != nil {
			return nil, errorx.Errorf("service: crawler fetch failed, sid: %s, err: %w", studentId, err)
		}

		syncResult, err := s.gradeDAO.SyncGrades(ctx, dao.GradeSnapshot{
			StudentID: studentId, SourceSystem: string(system), Grades: remote.grades, Unscored: remote.unscored,
			Invalid: remote.invalid, Complete: remote.complete, SuppressNotifications: !s.snapshotVerified, ObservedAt: time.Now(),
		})
		if err != nil {
			return nil, errorx.Errorf("service: dao batch sync failed, sid: %s, err: %w", studentId, err)
		}

		if len(syncResult.Skipped) > 0 {
			s.l.WithContext(ctx).Warn("部分成绩身份或元数据异常，已保留待核验，其余课程正常同步",
				logger.String("sid", studentId), logger.Int("count", len(syncResult.Skipped)))
		}

		final, err := s.gradeDAO.FindGrades(ctx, studentId, 0, 0)
		if err != nil {
			return nil, errorx.Errorf("service: dao find final failed, sid: %s, err: %w", studentId, err)
		}

		// 异步获取详情的 MQ 触发
		var needDetailgrades []model.Grade
		for _, g := range final {
			// 任一边占比还是占位符就需要补抓：单边占位多来自部分成功的详情抓取。
			if g.HasRealJxbID() && (g.RegularGradePercent == RegularGradePercentMSG || g.FinalGradePercent == FinalGradePercentMAG) {
				needDetailgrades = append(needDetailgrades, g)
			}
		}

		if len(needDetailgrades) > 0 {
			err = s.producer.SendMessage(ctx, topic.GradeDetailEvent, domain.NeedDetailGrade{
				StudentID: studentId,
				Grades:    needDetailgrades,
			})
			if err != nil {
				// 基础成绩已提交，不能让详情发布失败隐藏本轮成绩变更。
				// 详情事件仍依赖后续刷新补发，不属于成绩通知 Outbox。
				s.l.WithContext(ctx).Error(saramax.LogKeySendFailed+" service: send detail event failed",
					logger.String("sid", studentId), logger.Error(err))
			}
		}

		s.markGradeRefresh(studentId, time.Now())
		return FetchGrades{notify: syncResult.Notify, final: final}, nil
	})

	select {
	case <-ctx.Done():
		return FetchGrades{}, ctx.Err()
	case result := <-results:
		if result.Err != nil {
			return FetchGrades{}, result.Err
		}
		fetchGrades, ok := result.Val.(FetchGrades)
		if !ok {
			return FetchGrades{}, errorx.Errorf("service: fetch result type assertion failed")
		}
		return fetchGrades, nil
	}
}

func (s *gradeService) refreshGradesInBackground(studentID string) {
	if !s.reserveGradeRefresh(studentID, time.Now()) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if _, err := s.fetchGradesWithSingleFlight(ctx, studentID); err != nil {
			s.l.WithContext(ctx).Warn("service: background grade refresh failed", logger.String("sid", studentID), logger.Error(err))
		}
	}()
}

func (s *gradeService) reserveGradeRefresh(studentID string, now time.Time) bool {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if next, ok := s.nextRefresh[studentID]; ok && now.Before(next) {
		return false
	}
	s.markGradeRefreshLocked(studentID, now)
	return true
}

func (s *gradeService) markGradeRefresh(studentID string, now time.Time) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.markGradeRefreshLocked(studentID, now)
}

func (s *gradeService) markGradeRefreshLocked(studentID string, now time.Time) {
	if s.nextRefresh == nil {
		s.nextRefresh = make(map[string]time.Time)
	}
	interval := s.refreshInterval
	if interval <= 0 {
		interval = defaultGradeRefreshInterval
	}
	s.nextRefresh[studentID] = now.Add(interval)
}

func (s *gradeService) newStudent(studentId, cookie string) (Student, error) {
	switch tool.ParseStudentType(studentId) {
	case tool.UnderGraduate:
		ug, err := s.newUG(cookie)
		if err != nil {
			return nil, errorx.Errorf("service: init undergraduate crawler failed, err: %w", err)
		}
		return &UndergraduateStudent{ug: ug}, nil
	case tool.PostGraduate:
		gc, err := crawler.NewGraduate(crawler.NewCrawlerClientWithCookieJar(30*time.Second, nil, s.proxyClient))
		if err != nil {
			return nil, errorx.Errorf("service: init graduate crawler failed, err: %w", err)
		}
		return &GraduateStudent{gc: gc}, nil
	default:
		return nil, errorx.New("service: invalid student type")
	}
}

func (s *gradeService) newUGWithCookie(ctx context.Context, studentId string) (*crawler.UnderGrad, error) {
	cookieResp, err := s.userClient.GetCookie(ctx, &userv1.GetCookieRequest{StudentId: studentId, Type: string(tool.XKUndergraduate)})
	if err != nil {
		return nil, errorx.Errorf("service: newUG rpc cookie failed, sid: %s, err: %w", studentId, err)
	}
	if cookieResp == nil || cookieResp.Cookie == "" {
		return nil, saramax.Permanent(errorx.New("service: empty cookie for grade detail"))
	}
	return s.newUG(cookieResp.Cookie)
}

func (s *gradeService) newUG(cookie string) (*crawler.UnderGrad, error) {
	grad, err := crawler.NewUnderGrad(
		crawler.NewCrawlerClientWithCookieJar(
			30*time.Second,
			crawler.NewJarWithCookie(crawler.PG_URL, cookie),
			s.proxyClient,
		),
	)
	if err != nil {
		return nil, errorx.Errorf("service: newUnderGrad crawler init failed, err: %w", err)
	}
	return grad, nil
}

func (s *gradeService) GetDistinctGradeType(ctx context.Context, stuID string) ([]string, error) {
	l := s.l.WithContext(ctx)
	var res []string
	resp, err := s.classlistClient.GetClassNatures(ctx, &classlistv1.GetClassNaturesReq{StuId: stuID})
	if err != nil {
		l.Warn("service: rpc get class natures failed", logger.String("sid", stuID), logger.Error(err))
	}

	localNatures, err := s.gradeDAO.GetDistinctGradeType(ctx, stuID)
	if err != nil {
		return nil, errorx.Errorf("service: dao get distinct grade type failed, sid: %s, err: %w", stuID, err)
	}

	natureSet := make(map[string]struct{})
	if resp != nil {
		for _, nature := range resp.ClassNatures {
			natureSet[nature] = struct{}{}
		}
	}
	for _, nature := range localNatures {
		natureSet[nature] = struct{}{}
	}
	for nature := range natureSet {
		res = append(res, nature)
	}

	return res, nil
}

// Student 接口及实现
type Student interface {
	GetGrades(ctx context.Context, cookie string, xnm, xqm, showCount int64) (gradeSnapshot, error)
}

type UndergraduateStudent struct {
	ug *crawler.UnderGrad
}

func (u *UndergraduateStudent) GetGrades(ctx context.Context, cookie string, xnm, xqm, showCount int64) (gradeSnapshot, error) {
	snapshot, err := u.ug.GetGradeSnapshot(ctx, xnm, xqm, int(showCount))
	if err != nil {
		return gradeSnapshot{}, errorx.Errorf("crawler: ug get grade failed, err: %w", err)
	}

	// 详情页逐科抓取耗时且部分课程没有详情数据。列表先入库，详情由 GradeDetailEvent 异步补全。
	result, err := aggregateGradeSnapshot(snapshot.Grades, make(map[string]crawler.Score))
	result.complete = snapshot.Complete && len(result.invalid) == 0
	return result, err
}

type GraduateStudent struct {
	gc *crawler.Graduate
}

func (g *GraduateStudent) GetGrades(ctx context.Context, cookie string, xnm, xqm, showCount int64) (gradeSnapshot, error) {
	snapshot, err := g.gc.GetGraduateSnapshot(ctx, cookie, xnm, xqm, showCount)
	if err != nil {
		return gradeSnapshot{}, errorx.Errorf("crawler: graduate get grade failed, err: %w", err)
	}

	result, err := convertGraduateSnapshot(snapshot.Grades)
	result.complete = snapshot.Complete && len(result.invalid) == 0
	return result, err
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asynccnu/ccnubox-be/be-grade/conf"
	"github.com/asynccnu/ccnubox-be/be-grade/crawler"
	"github.com/asynccnu/ccnubox-be/be-grade/domain"
	"github.com/asynccnu/ccnubox-be/be-grade/events/topic"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/model"
	gradev1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/grade/v1"
	userv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/user/v1"
	"github.com/asynccnu/ccnubox-be/common/bizpkg/proxy"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"github.com/asynccnu/ccnubox-be/common/pkg/saramax"
	"github.com/asynccnu/ccnubox-be/common/tool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReserveGradeRefreshThrottlesByStudent(t *testing.T) {
	service := &gradeService{
		nextRefresh:     make(map[string]time.Time),
		refreshInterval: time.Minute,
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)

	if !service.reserveGradeRefresh("student-a", now) {
		t.Fatal("first refresh was not reserved")
	}
	if service.reserveGradeRefresh("student-a", now.Add(30*time.Second)) {
		t.Fatal("refresh inside interval was reserved")
	}
	if !service.reserveGradeRefresh("student-b", now.Add(30*time.Second)) {
		t.Fatal("different student's refresh was throttled")
	}
	if !service.reserveGradeRefresh("student-a", now.Add(time.Minute)) {
		t.Fatal("refresh after interval was not reserved")
	}
}

type cachedGradeDAO struct {
	findCalls int
}

func (d *cachedGradeDAO) FindGrades(context.Context, string, int64, int64) ([]model.Grade, error) {
	d.findCalls++
	return []model.Grade{{StudentId: "cached"}}, nil
}

func (d *cachedGradeDAO) SyncGrades(context.Context, dao.GradeSnapshot) (dao.GradeSyncResult, error) {
	return dao.GradeSyncResult{}, nil
}

func (d *cachedGradeDAO) UpdateGradeDetails(context.Context, []model.Grade) error { return nil }

func (d *cachedGradeDAO) GetDistinctGradeType(context.Context, string) ([]string, error) {
	return nil, nil
}

func TestGetGradeByTermRefreshDoesNotHideFetchErrorWithCache(t *testing.T) {
	dao := &cachedGradeDAO{}
	service := &gradeService{
		gradeDAO: dao,
		l:        zapx.NewZapLogger(zap.NewNop()),
	}

	grades, err := service.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{
		StudentID: "invalid-student-id",
		Refresh:   true,
	})

	if err == nil {
		t.Fatal("GetGradeByTerm() error = nil, want fetch error")
	}
	if !gradev1.IsGetGradeError(err) {
		t.Fatalf("GetGradeByTerm() error = %v, want GetGradeError", err)
	}
	if grades != nil {
		t.Fatalf("GetGradeByTerm() grades = %#v, want nil", grades)
	}
	if dao.findCalls != 0 {
		t.Fatalf("fallback FindGrades() calls = %d, want 0", dao.findCalls)
	}
}

func TestAggregateGradePreservesDetailRecordID(t *testing.T) {
	grades, err := aggregateGrade([]crawler.Grade{{
		CJ0708ID: "grade-record-id",
		XQMC:     "2020-2021-1",
		XS0101ID: "student-id",
		JX0404ID: "class-id",
	}}, map[string]crawler.Score{})

	if err != nil || len(grades) != 1 {
		t.Fatalf("aggregateGrade() count = %d err=%v", len(grades), err)
	}
	if grades[0].KcId != "grade-record-id" {
		t.Fatalf("aggregateGrade() KcId = %q, want %q", grades[0].KcId, "grade-record-id")
	}
}

func TestUndergraduateStudentFetchesOnlyGradeList(t *testing.T) {
	requestCount := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestCount++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(
				`{"code":0,"msg":"success","total":1,"data":[{"cj0708id":"grade-id","xs0101id":"student-id","jx0404id":"class-id","xqmc":"2025-2026-1","zcj":80}]}`,
			)),
			Request: req,
		}, nil
	})}
	ug, err := crawler.NewUnderGrad(client)
	if err != nil {
		t.Fatalf("NewUnderGrad() error = %v", err)
	}

	snapshot, err := (&UndergraduateStudent{ug: ug}).GetGrades(context.Background(), "unused-cookie", 0, 0, 300)
	if err != nil {
		t.Fatalf("GetGrades() error = %v", err)
	}
	grades := snapshot.grades
	if requestCount != 1 || !snapshot.complete {
		t.Fatalf("HTTP request count = %d, want 1 list request", requestCount)
	}
	if len(grades) != 1 || grades[0].KcId != "grade-id" {
		t.Fatalf("GetGrades() grades = %#v", grades)
	}
	if grades[0].RegularGradePercent != RegularGradePercentMSG || grades[0].FinalGradePercent != FinalGradePercentMAG {
		t.Fatalf("detail placeholders not set: %#v", grades[0])
	}
}

type detailGradeDAO struct {
	dao.GradeDAO
	grades []model.Grade
	writes []model.Grade
}

func (d *detailGradeDAO) FindGrades(context.Context, string, int64, int64) ([]model.Grade, error) {
	return append([]model.Grade(nil), d.grades...), nil
}
func (d *detailGradeDAO) UpdateGradeDetails(_ context.Context, grades []model.Grade) error {
	for _, grade := range grades {
		d.writes = append(d.writes, grade)
		for i := range d.grades {
			if d.grades[i].JxbId == grade.JxbId {
				d.grades[i] = grade
			}
		}
	}
	return nil
}

func TestUpdateDetailScorePropagatesPartialFailureAndResumes(t *testing.T) {
	d := &detailGradeDAO{grades: []model.Grade{
		{StudentId: "s", JxbId: "a", Cj: 90, ChangeVersion: 5, RegularGradePercent: RegularGradePercentMSG, FinalGradePercent: FinalGradePercentMAG},
		{StudentId: "s", JxbId: "b", Cj: 80, ChangeVersion: 2, RegularGradePercent: RegularGradePercentMSG, FinalGradePercent: FinalGradePercentMAG},
	}}
	s := &gradeService{snapshotVerified: true, gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop())}
	need := domain.NeedDetailGrade{StudentID: "s", Grades: []model.Grade{{JxbId: "a", Cj: 50, ChangeVersion: 1}, {JxbId: "b"}}}
	failure := errors.New("detail request failed")
	err := s.updateDetailScore(context.Background(), need, func(_ context.Context, grade model.Grade) (crawler.Score, error) {
		if grade.JxbId == "a" {
			if grade.Cj != 90 || grade.ChangeVersion != 5 {
				t.Fatalf("used stale message snapshot: %+v", grade)
			}
			return crawler.Score{Cjxm3: 90, Cjxm1: 90, Cjxm3bl: "30", Cjxm1bl: "70"}, nil
		}
		return crawler.Score{}, failure
	})
	if !errors.Is(err, failure) || len(d.writes) != 1 {
		t.Fatalf("err=%v writes=%v", err, d.writes)
	}
	calls := 0
	err = s.updateDetailScore(context.Background(), need, func(_ context.Context, grade model.Grade) (crawler.Score, error) {
		calls++
		if grade.JxbId != "b" {
			t.Fatal("retried already completed detail")
		}
		return crawler.Score{Cjxm3: 80, Cjxm1: 80, Cjxm3bl: "30", Cjxm1bl: "70"}, nil
	})
	if err != nil || calls != 1 || len(d.writes) != 2 {
		t.Fatalf("err=%v calls=%d writes=%v", err, calls, d.writes)
	}
}

func TestDetailFailuresAreClassifiedWithoutDroppingTransientCourses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"password", userv1.ErrorIncorrectPasswordError("账号密码错误"), true},
		{"initialization", tool.ErrCCNUAccountInitializationRequired, true},
		{"parse", crawler.ErrDetailParse, true},
		{"expired after refresh", crawler.ErrCookieTimeout, true},
		{"network", errors.New("connection reset"), false},
		{"timeout", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &detailGradeDAO{grades: []model.Grade{{StudentId: "s", JxbId: "a", RegularGradePercent: RegularGradePercentMSG}}}
			s := &gradeService{snapshotVerified: true, gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop())}
			need := domain.NeedDetailGrade{StudentID: "s", Grades: d.grades}
			err := s.updateDetailScore(context.Background(), need, func(context.Context, model.Grade) (crawler.Score, error) { return crawler.Score{}, tc.err })
			if !errors.Is(err, tc.err) || saramax.IsPermanent(err) != tc.permanent {
				t.Fatalf("err=%v permanent=%v", err, saramax.IsPermanent(err))
			}
		})
	}
	d := &detailGradeDAO{grades: []model.Grade{
		{StudentId: "s", JxbId: "a", RegularGradePercent: RegularGradePercentMSG},
		{StudentId: "s", JxbId: "b", RegularGradePercent: RegularGradePercentMSG},
	}}
	s := &gradeService{snapshotVerified: true, gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop())}
	err := s.updateDetailScore(context.Background(), domain.NeedDetailGrade{StudentID: "s", Grades: d.grades}, func(_ context.Context, g model.Grade) (crawler.Score, error) {
		if g.JxbId == "a" {
			return crawler.Score{}, crawler.ErrDetailParse
		}
		return crawler.Score{}, context.DeadlineExceeded
	})
	if saramax.IsPermanent(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mixed course failures must remain retryable: %v", err)
	}
}

type gradeSyncDAO struct {
	dao.GradeDAO
	result     dao.GradeSyncResult
	final      []model.Grade
	synced     []model.Grade
	syncCalls  int
	findCalls  int
	cacheEmpty bool
}

func (d *gradeSyncDAO) SyncGrades(_ context.Context, snapshot dao.GradeSnapshot) (dao.GradeSyncResult, error) {
	if !snapshot.Complete || snapshot.StudentID == "" || snapshot.SourceSystem == "" || snapshot.ObservedAt.IsZero() {
		return dao.GradeSyncResult{}, errors.New("incomplete snapshot")
	}
	grades := snapshot.Grades
	d.syncCalls++
	d.synced = append([]model.Grade(nil), grades...)
	return d.result, nil
}

func (d *gradeSyncDAO) FindGrades(context.Context, string, int64, int64) ([]model.Grade, error) {
	d.findCalls++
	if d.cacheEmpty && d.findCalls == 1 {
		return nil, nil
	}
	return d.final, nil
}

type gradeCookieClient struct{ userv1.UserServiceClient }

func (gradeCookieClient) GetCookie(context.Context, *userv1.GetCookieRequest, ...grpc.CallOption) (*userv1.GetCookieResponse, error) {
	return &userv1.GetCookieResponse{Cookie: "test-cookie"}, nil
}

type gradeProxyClient struct{ body string }

func (c gradeProxyClient) NewProxyClient(...proxy.Option) *proxy.HttpClient {
	return &proxy.HttpClient{Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(c.body)), Request: req}, nil
	})}}
}

type detailProducerFunc func(context.Context, string, domain.NeedDetailGrade) error

func (f detailProducerFunc) SendMessage(ctx context.Context, name string, need domain.NeedDetailGrade) error {
	return f(ctx, name, need)
}

func (detailProducerFunc) Close() error { return nil }

func newTestDetailDispatcher(t *testing.T, sent chan<- domain.NeedDetailGrade) *DetailDispatcher {
	t.Helper()
	p := detailProducerFunc(func(ctx context.Context, name string, need domain.NeedDetailGrade) error {
		if sent != nil {
			select {
			case sent <- need:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return errors.New("detail queue unavailable")
	})
	d := NewDetailDispatcher(p, zapx.NewZapLogger(zap.NewNop()))
	done := d.Start(t.Context())
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("detail workers did not stop")
		}
		if len(sent) != 0 {
			t.Errorf("unexpected extra detail events: %d", len(sent))
		}
	})
	return d
}

func waitDetailEvent(t *testing.T, sent <-chan domain.NeedDetailGrade) domain.NeedDetailGrade {
	t.Helper()
	select {
	case need := <-sent:
		return need
	case <-time.After(time.Second):
		t.Fatal("missing detail event")
		return domain.NeedDetailGrade{}
	}
}

// select 求值 Done 时，DoChan 已登记当前调用方。
// 借此确认等待者已加入正在执行的刷新，无需依赖定时休眠。
type waitObservedContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

type blockingGradeCookieClient struct {
	userv1.UserServiceClient
	calls   atomic.Int32
	started chan context.Context
	release chan struct{}
}

func (c *blockingGradeCookieClient) GetCookie(ctx context.Context, _ *userv1.GetCookieRequest, _ ...grpc.CallOption) (*userv1.GetCookieResponse, error) {
	c.calls.Add(1)
	c.started <- ctx
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.release:
		return &userv1.GetCookieResponse{Cookie: "test-cookie"}, nil
	}
}

func TestGradeSingleFlightCanceledLeaderDoesNotCancelWaiter(t *testing.T) {
	const student = "2023212345"
	c := &blockingGradeCookieClient{started: make(chan context.Context, 2), release: make(chan struct{})}
	d := &gradeSyncDAO{final: []model.Grade{{StudentId: student, Kcmc: "fixture"}}}
	s := &gradeService{gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: c,
		proxyClient: gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}}
	type traceKey struct{}
	leader, cancel := context.WithCancel(context.WithValue(context.Background(), traceKey{}, "trace-fixture"))
	defer cancel()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(c.release) }) }
	defer release()
	first := make(chan error, 1)
	go func() { _, err := s.fetchGradesWithSingleFlight(leader, student); first <- err }()
	var shared context.Context
	select {
	case shared = <-c.started:
	case <-time.After(time.Second):
		t.Fatal("fetch did not start")
	}
	if deadline, ok := shared.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
		t.Fatal("shared work is not bounded")
	}
	if shared.Value(traceKey{}) != "trace-fixture" {
		t.Fatal("shared work lost request context values")
	}
	waitCtx := &waitObservedContext{Context: context.Background(), waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() {
		result, err := s.fetchGradesWithSingleFlight(waitCtx, student)
		if err == nil && len(result.final) != 1 {
			err = errors.New("missing grade")
		}
		second <- err
	}()
	select {
	case <-waitCtx.waiting:
	case <-time.After(time.Second):
		t.Fatal("waiter cannot observe its own context while coalesced")
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled leader did not return promptly")
	}
	if shared.Err() != nil {
		t.Fatalf("shared fetch canceled: %v", shared.Err())
	}
	release()
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("waiter error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter blocked")
	}
	if c.calls.Load() != 1 || d.syncCalls != 1 {
		t.Fatalf("cookie calls=%d sync=%d", c.calls.Load(), d.syncCalls)
	}
}

func TestGradeSingleFlightWithoutDispatcher(t *testing.T) {
	const student = "2023212345"
	grade := model.Grade{StudentId: student, JxbId: "class", Cj: 80, RegularGradePercent: RegularGradePercentMSG}
	d := &gradeSyncDAO{
		final:  []model.Grade{grade, {StudentId: student, JxbId: "unchanged"}},
		result: dao.GradeSyncResult{Notify: []model.Grade{grade}},
	}
	proxy := gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}
	s := NewGradeService(d, zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, proxy, nil, nil).(*gradeService)
	got, err := s.fetchGradesWithSingleFlight(t.Context(), student)
	if err != nil || len(got.final) != 2 || got.final[0].Cj != grade.Cj || len(got.notify) != 1 || got.notify[0].JxbId != grade.JxbId {
		t.Fatalf("未配置详情派发器时刷新结果异常: %+v, err=%v", got, err)
	}
	if s.reserveGradeRefresh(student, time.Now()) {
		t.Fatal("未记录刷新时间")
	}
}

func TestGradeSingleFlightRecoversWithoutLogger(t *testing.T) {
	d := &panicOnceGradeDAO{}
	proxy := gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}
	s := NewGradeService(d, nil, gradeCookieClient{}, nil, proxy, nil, nil).(*gradeService)
	_, err := s.fetchGradesWithSingleFlight(t.Context(), "2023212345")
	if d.syncCalls != 1 || err == nil || !strings.Contains(err.Error(), "service: grade refresh panic") {
		t.Fatalf("未将 DAO panic 转为刷新错误: sync=%d, err=%v", d.syncCalls, err)
	}
}

func TestGradeSingleFlightReleasesKeyWhileDetailSendBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const student = "2023212345"
		l := zapx.NewZapLogger(zap.NewNop())
		started := make(chan context.Context, 2)
		release := make(chan struct{})
		p := detailProducerFunc(func(ctx context.Context, name string, need domain.NeedDetailGrade) error {
			if name != topic.GradeDetailEvent || need.StudentID != student {
				t.Errorf("unexpected detail event: %s %+v", name, need)
			}
			started <- ctx
			<-release // 模拟 Sarama 忽略取消，直到测试清理才放行。
			return nil
		})
		details := NewDetailDispatcher(p, l)
		ctx, cancel := context.WithCancel(t.Context())
		done := details.Start(ctx)
		defer func() {
			cancel()
			close(release)
			<-done
		}()

		d := &gradeSyncDAO{}
		s := NewGradeService(d, l, gradeCookieClient{}, nil, gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}, details, nil).(*gradeService)
		for i := range 2 {
			score := float32(80 + i)
			d.final = []model.Grade{{StudentId: student, JxbId: "class", Cj: score, RegularGradePercent: RegularGradePercentMSG}}
			caller, leave := context.WithTimeout(t.Context(), time.Second)
			got, err := s.fetchGradesWithSingleFlight(caller, student)
			leave()
			if err != nil || len(got.final) != 1 || got.final[0].Cj != score || d.syncCalls != i+1 {
				t.Fatalf("refresh %d: final=%+v err=%v sync=%d", i, got.final, err, d.syncCalls)
			}
			if s.reserveGradeRefresh(student, time.Now()) {
				t.Fatal("refresh was not marked while detail send was blocked")
			}
			synctest.Wait()
			select {
			case sendCtx := <-started:
				deadline, ok := sendCtx.Deadline()
				if sendCtx.Err() != nil || !ok || time.Until(deadline) != 10*time.Second {
					t.Fatal("detail send did not have its own timeout")
				}
			default:
				t.Fatal("detail send did not start")
			}
		}
	})
}

func TestDetailDispatcherCoalescesLatestSnapshotInFIFOOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var sent []domain.NeedDetailGrade
		p := detailProducerFunc(func(_ context.Context, _ string, need domain.NeedDetailGrade) error {
			sent = append(sent, need)
			<-release
			return nil
		})
		d := NewDetailDispatcher(p, zapx.NewZapLogger(zap.NewNop()))
		d.workers = 1
		d.queue = make(chan string, 2)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := d.Start(ctx)
		d.enqueue(domain.NeedDetailGrade{StudentID: "busy"})
		synctest.Wait()
		d.enqueue(domain.NeedDetailGrade{StudentID: "a"})
		d.enqueue(domain.NeedDetailGrade{StudentID: "b"})
		// 队满时仍允许覆盖同一学号，不能把它移到队尾。
		for _, id := range []string{"old", "latest"} {
			if !d.enqueue(domain.NeedDetailGrade{StudentID: "a", Grades: []model.Grade{{JxbId: id}}}) {
				t.Error("replacement rejected")
			}
		}
		close(release)
		synctest.Wait()
		cancel()
		<-done
		if len(sent) != 3 || sent[0].StudentID != "busy" || sent[1].StudentID != "a" || sent[2].StudentID != "b" ||
			len(sent[1].Grades) != 1 || sent[1].Grades[0].JxbId != "latest" {
			t.Fatalf("sent=%+v", sent)
		}
	})
}

func TestDetailDispatcherDropsWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		release := make(chan struct{})
		var calls atomic.Int32
		p := detailProducerFunc(func(context.Context, string, domain.NeedDetailGrade) error {
			calls.Add(1)
			<-release
			return nil
		})
		d := NewDetailDispatcher(p, zapx.NewZapLogger(zap.New(core)))
		d.queue = make(chan string, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := d.Start(ctx)
		defer func() {
			cancel()
			close(release)
			<-done
		}()
		for _, id := range []string{"busy1", "busy2", "pending"} {
			if !d.enqueue(domain.NeedDetailGrade{StudentID: id}) {
				t.Fatalf("unexpected drop: %s", id)
			}
			synctest.Wait()
		}
		// 所有发送都卡住时，新学号必须直接丢弃，不能另起协程等待空位。
		before := time.Now()
		if d.enqueue(domain.NeedDetailGrade{StudentID: "overflow"}) || !time.Now().Equal(before) {
			t.Fatal("full queue accepted or waited for a new student")
		}
		synctest.Wait()
		if calls.Load() != 2 || len(d.pending) != 1 || d.pending["pending"].StudentID != "pending" {
			t.Fatalf("calls=%d pending=%v", calls.Load(), d.pending)
		}
		if logs.Len() != 1 || !strings.HasPrefix(logs.All()[0].Message, saramax.LogKeySendFailed) {
			t.Fatal(logs.All())
		}
	})
}

func TestDetailDispatcherWithoutLogger(t *testing.T) {
	calls := 0
	p := detailProducerFunc(func(context.Context, string, domain.NeedDetailGrade) error {
		calls++
		if calls == 1 {
			panic("producer panic")
		}
		return errors.New("send failed")
	})
	d := NewDetailDispatcher(p, nil)
	need := domain.NeedDetailGrade{StudentID: "first"}
	d.send(t.Context(), need)
	d.send(t.Context(), need)
	if calls != 2 {
		t.Fatalf("发送次数异常: %d", calls)
	}
	d.queue = make(chan string, 1)
	if !d.enqueue(need) || d.enqueue(domain.NeedDetailGrade{StudentID: "second"}) {
		t.Fatal("队满时应拒绝新学号")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	<-d.Start(ctx)
	if d.enqueue(need) {
		t.Fatal("停机后仍接受入队")
	}
}

func TestDetailDispatcherWithoutProducer(t *testing.T) {
	need := domain.NeedDetailGrade{StudentID: "student"}
	for _, d := range []*DetailDispatcher{nil, NewDetailDispatcher(nil, nil)} {
		if d.enqueue(need) {
			t.Fatal("缺少派发器或生产者时仍接受入队")
		}
		d.send(t.Context(), need)
		ctx, cancel := context.WithCancel(t.Context())
		done := d.Start(ctx)
		if d == nil {
			select {
			case <-done:
			default:
				cancel()
				t.Fatal("空派发器应返回已关闭的通道")
			}
		}
		cancel()
		<-done
	}
}

func TestDetailDispatcherRecoversAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		var calls int
		p := detailProducerFunc(func(ctx context.Context, _ string, need domain.NeedDetailGrade) error {
			calls++
			switch need.StudentID {
			case "panic":
				panic("producer panic")
			case "failure":
				return errors.New("send failed")
			default:
				<-ctx.Done()
				return ctx.Err()
			}
		})
		d := NewDetailDispatcher(p, zapx.NewZapLogger(zap.New(core)))
		d.workers = 1
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := d.Start(ctx)
		for _, id := range []string{"panic", "failure", "sending", "pending"} {
			d.enqueue(domain.NeedDetailGrade{StudentID: id})
		}
		synctest.Wait()
		if calls != 3 {
			t.Fatalf("worker did not survive send failures: calls=%d", calls)
		}
		before := time.Now()
		cancel()
		<-done
		if !time.Now().Equal(before) || d.pending != nil || d.queue != nil {
			t.Fatal("dispatcher waited for the send timeout or retained pending snapshots")
		}
		if d.enqueue(domain.NeedDetailGrade{StudentID: "pending"}) || d.enqueue(domain.NeedDetailGrade{StudentID: "new"}) || calls != 3 {
			t.Fatal("dispatcher accepted or sent events after cancellation")
		}
		if logs.Len() != 5 {
			t.Fatalf("expected three failures and two drops: %v", logs.All())
		}
		for _, entry := range logs.All() {
			if !strings.HasPrefix(entry.Message, saramax.LogKeySendFailed) {
				t.Fatal(entry.Message)
			}
		}
	})
}

type panicOnceGradeDAO struct{ gradeSyncDAO }

func (d *panicOnceGradeDAO) FindGrades(ctx context.Context, id string, year, term int64) ([]model.Grade, error) {
	if d.syncCalls == 1 {
		panic("unexpected DAO panic")
	}
	return d.gradeSyncDAO.FindGrades(ctx, id, year, term)
}

func TestGradeSingleFlightRecoversPanicForAllWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const student = "2023212345"
		core, logs := observer.New(zap.ErrorLevel)
		d := &panicOnceGradeDAO{gradeSyncDAO{final: []model.Grade{{StudentId: student}}}}
		c := &blockingGradeCookieClient{started: make(chan context.Context, 2), release: make(chan struct{})}
		s := &gradeService{gradeDAO: d, l: zapx.NewZapLogger(zap.New(core)), userClient: c,
			proxyClient: gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}}
		results := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := s.fetchGradesWithSingleFlight(t.Context(), student)
				results <- err
			}()
		}
		synctest.Wait()
		close(c.release)
		for range 2 {
			if err := <-results; err == nil || !strings.Contains(err.Error(), "panic") {
				t.Fatalf("waiter error=%v", err)
			}
		}
		if d.syncCalls != 1 || logs.Len() != 1 || !strings.Contains(fmt.Sprint(logs.All()[0].ContextMap()["stack"]), "panicOnceGradeDAO") {
			t.Fatalf("sync=%d logs=%v", d.syncCalls, logs.All())
		}
		got, err := s.fetchGradesWithSingleFlight(t.Context(), student)
		if err != nil || len(got.final) != 1 || d.syncCalls != 2 {
			t.Fatalf("retry after panic: final=%+v err=%v sync=%d", got.final, err, d.syncCalls)
		}
	})
}

type cacheErrorGradeDAO struct {
	gradeSyncDAO
	err error
}

func (d *cacheErrorGradeDAO) FindGrades(context.Context, string, int64, int64) ([]model.Grade, error) {
	d.findCalls++
	return nil, d.err
}

func TestGradeCacheReadErrorDoesNotFetchRemote(t *testing.T) {
	for _, score := range []bool{false, true} {
		t.Run(fmt.Sprint(score), func(t *testing.T) {
			dbErr := errors.New("synthetic DB unavailable")
			d := &cacheErrorGradeDAO{err: dbErr}
			c := &blockingGradeCookieClient{started: make(chan context.Context, 2), release: make(chan struct{})}
			close(c.release)
			s := &gradeService{gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: c,
				proxyClient: gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":80}]}`}}
			var err error
			if score {
				_, err = s.GetGradeScore(context.Background(), "2023212345")
			} else {
				_, err = s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: "2023212345"})
			}
			if !gradev1.IsGetGradeError(err) || !strings.Contains(fmt.Sprintf("%+v", err), dbErr.Error()) {
				t.Fatalf("unexpected error %v", err)
			}
			if c.calls.Load() != 0 || d.syncCalls != 0 || d.findCalls != 1 {
				t.Fatalf("DB error triggered fetch: cookies=%d sync=%d find=%d", c.calls.Load(), d.syncCalls, d.findCalls)
			}
		})
	}
}

func TestGradeRefreshKeepsNotificationCandidatesSeparateFromQueries(t *testing.T) {
	const student = "2023212345"
	metadata := model.Grade{StudentId: student, JxbId: "metadata", Kcmc: "改名课程", Cj: 80, Xf: 2, Kcxzmc: "必修", ChangeVersion: 7}
	notification := model.Grade{StudentId: student, JxbId: "old-term-new-score", Kcmc: "旧学期新成绩", Xnm: 2020, Xqm: 1, Cj: 90, Xf: 3, Kcxzmc: "必修", ChangeVersion: 1, RegularGradePercent: RegularGradePercentMSG}
	unchanged := model.Grade{StudentId: student, JxbId: "unchanged", Kcmc: "未变课程", Cj: 70, Xf: 1, Kcxzmc: "必修", ChangeVersion: 2}
	for _, name := range []string{"notification candidates", "metadata only", "full grades", "full grades from empty cache", "full credit scores"} {
		t.Run(name, func(t *testing.T) {
			d := &gradeSyncDAO{
				result: dao.GradeSyncResult{Changed: []model.Grade{metadata, notification}, Notify: []model.Grade{notification}},
				final:  []model.Grade{metadata, notification, unchanged},
			}
			sent := make(chan domain.NeedDetailGrade, 2)
			s := &gradeService{snapshotVerified: true,
				gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{}, details: newTestDetailDispatcher(t, sent),
				proxyClient: gradeProxyClient{body: `{"code":0,"total":1,"data":[{"xs0101id":"2023212345","jx0404id":"class","xqmc":"2020-2021-1","zcj":0}]}`},
			}
			switch name {
			case "notification candidates":
				grades, err := s.GetUpdateScore(context.Background(), student)
				if err != nil || len(grades) != 1 || grades[0].JxbId != notification.JxbId || grades[0].Xnm != 2020 {
					t.Fatalf("GetUpdateScore() = %+v, %v", grades, err)
				}
			case "metadata only":
				d.result.Notify = nil
				grades, err := s.GetUpdateScore(context.Background(), student)
				if err != nil || len(grades) != 0 {
					t.Fatalf("metadata returned as notification: %+v, %v", grades, err)
				}
			case "full grades", "full grades from empty cache":
				d.cacheEmpty = name == "full grades from empty cache"
				grades, err := s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: student, Refresh: !d.cacheEmpty})
				if err != nil || len(grades) != 3 {
					t.Fatalf("GetGradeByTerm() = %+v, %v", grades, err)
				}
			case "full credit scores":
				d.cacheEmpty = true
				scores, err := s.GetGradeScore(context.Background(), student)
				if err != nil || len(scores) != 1 || len(scores[0].GradeScoreList) != 3 {
					t.Fatalf("GetGradeScore() = %+v, %v", scores, err)
				}
			}
			need := waitDetailEvent(t, sent)
			if d.syncCalls != 1 || len(d.synced) != 1 || d.synced[0].Cj != 0 || need.StudentID != student {
				t.Fatalf("sync calls=%d grades=%+v detail=%+v", d.syncCalls, d.synced, need)
			}
		})
	}
}

func TestInvalidNumericTotalScoreNeverReachesGradeDAO(t *testing.T) {
	for _, item := range []string{`{"zcj":{}}`, `{"zcj":1e40}`} {
		d := &gradeSyncDAO{}
		s := &gradeService{snapshotVerified: true,
			gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{},
			proxyClient: gradeProxyClient{body: `{"code":0,"data":[{"zcj":80},` + item + `]}`},
		}
		if grades, err := s.GetUpdateScore(context.Background(), "2023212345"); err == nil || len(grades) != 0 || d.syncCalls != 0 {
			t.Fatalf("invalid snapshot reached DAO: grades=%+v err=%v sync calls=%d", grades, err, d.syncCalls)
		}
	}
}

func TestGradeRefreshSkipsUnavailableScoresWithoutBlockingOtherCourses(t *testing.T) {
	for _, fields := range []string{"", `,"zcj":null`, `,"zcj":0,"zcjstr":"缓考"`, `,"zcj":"优秀"`} {
		d := &gradeSyncDAO{}
		s := &gradeService{snapshotVerified: true,
			gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{},
			proxyClient: gradeProxyClient{body: `{"code":0,"total":3,"data":[{"xs0101id":"2023212345","jx0404id":"unavailable"` + fields + `},
			{"xs0101id":"2023212345","jx0404id":"numeric","xqmc":"2020-2021-1","zcj":0},
			{"xs0101id":"2023212345","jx0404id":"graded","xqmc":"2020-2021-1","zcj":90,"zcjstr":"优秀"}]}`},
		}
		if _, err := s.GetUpdateScore(context.Background(), "2023212345"); err != nil || d.syncCalls != 1 || len(d.synced) != 2 || d.synced[0].Cj != 0 || d.synced[1].Cj != 90 {
			t.Fatalf("fields=%s err=%v calls=%d grades=%+v", fields, err, d.syncCalls, d.synced)
		}
	}
}

func TestConvertGraduateGradeSkipsUnavailableScores(t *testing.T) {
	for _, score := range []string{"", "优秀", "未发布", "1e40", "NaN", "+Inf"} {
		grades, err := ConvertGraduateGrade([]crawler.GraduatePoints{{Cj: "80", Xnm: "2020", Xqm: "3"}, {Cj: score, Xnm: "2020", Xqm: "3"}})
		if err != nil || len(grades) != 1 || grades[0].Cj != 80 {
			t.Fatalf("score %q blocked valid grades=%+v err=%v", score, grades, err)
		}
	}
	grades, err := ConvertGraduateGrade([]crawler.GraduatePoints{{Cj: "0", Xnm: "2020", Xqm: "3"}, {Cj: "89.25", Xnm: "2021", Xqm: "12"}})
	if err != nil || len(grades) != 2 || grades[0].Cj != 0 || grades[0].Xqm != 1 || grades[1].Cj != 89.25 || grades[1].Xqm != 2 {
		t.Fatalf("valid graduate scores: grades=%+v err=%v", grades, err)
	}
}

func TestActiveGradeQueryPersistsOutboxWithoutBFF(t *testing.T) {
	const student = "2023212345"
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	s := &gradeService{snapshotVerified: true, gradeDAO: dao.NewGradeDAO(db), l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{}, details: newTestDetailDispatcher(t, nil)}
	for _, score := range []int{80, 90} {
		s.proxyClient = gradeProxyClient{body: fmt.Sprintf(`{"code":0,"total":1,"data":[{"xs0101id":"%s","jx0404id":"class","xqmc":"2020-2021-1","zcj":%d}]}`, student, score)}
		if grades, err := s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: student, Refresh: true}); err != nil || len(grades) != 1 || grades[0].Cj != float32(score) {
			t.Fatal(grades, err)
		}
	}
	var count int64
	if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if grades, err := s.GetUpdateScore(context.Background(), student); err != nil || len(grades) != 0 {
		t.Fatal(grades, err)
	}
	if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestActiveGradeQueryLazilyActivatesLegacyScore(t *testing.T) {
	const student = "2023212345"
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	legacy := model.Grade{StudentId: student, JxbId: "class", Cj: 80, Jd: calcJd(80), Xnm: 2020, Xqm: 1, Kcbj: "是否辅修字段暂时缺失", ChangeVersion: 19}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	s := &gradeService{snapshotVerified: true, gradeDAO: dao.NewGradeDAO(db), l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{}, details: newTestDetailDispatcher(t, nil)}
	for i, score := range []int{80, 90, 90} {
		s.proxyClient = gradeProxyClient{body: fmt.Sprintf(`{"code":0,"total":1,"data":[{"xs0101id":"%s","jx0404id":"class","xqmc":"2020-2021-1","zcj":%d}]}`, student, score)}
		got, err := s.GetUpdateScore(context.Background(), student)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if len(got) != 1 || got[0].ScoreVersion != 1 || got[0].ChangeVersion != 20 {
				t.Fatal(got)
			}
		} else if len(got) != 0 {
			t.Fatal(got)
		}
		if i == 0 {
			stored, err := s.gradeDAO.FindGrades(context.Background(), student, 0, 0)
			if err != nil || len(stored) != 1 || stored[0].NotificationID != nil || stored[0].ScoreVersion != 0 || stored[0].ChangeVersion != 19 {
				t.Fatal(stored, err)
			}
		}
	}
	var count int64
	if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestGradeRefreshWorksWithLegacyAndOptionalNotificationConfig(t *testing.T) {
	const student = "2023212345"
	disabled, enabled := false, true
	for _, tc := range []struct {
		name              string
		cfg               *conf.ServerConf
		wantNotifications int64
	}{
		{"nil", nil, 1},
		{"legacy", &conf.ServerConf{GradeConf: &conf.GradeConf{High: 15}}, 1},
		{"poll options only", &conf.ServerConf{NotificationConf: &conf.NotificationConf{PollSeconds: 10}}, 1},
		{"enabled", &conf.ServerConf{NotificationConf: &conf.NotificationConf{SnapshotVerified: &enabled}}, 1},
		{"disabled", &conf.ServerConf{NotificationConf: &conf.NotificationConf{SnapshotVerified: &disabled}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGradeServiceTestDB(t)
			if err := dao.InitTables(db); err != nil {
				t.Fatal(err)
			}
			s := NewGradeService(dao.NewGradeDAO(db), zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, nil, newTestDetailDispatcher(t, nil), tc.cfg).(*gradeService)
			for i, score := range []int{80, 90} {
				s.proxyClient = gradeProxyClient{body: fmt.Sprintf(`{"code":0,"total":1,"data":[{"xs0101id":"%s","jx0404id":"class","xqmc":"2020-2021-1","zcj":%d}]}`, student, score)}
				// 首次缓存未命中和后续强制刷新都不依赖配置中新增字段。
				got, err := s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: student, Refresh: i != 0})
				if err != nil || len(got) != 1 || got[0].Cj != float32(score) {
					t.Fatal(got, err)
				}
			}
			var count int64
			if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != tc.wantNotifications {
				t.Fatal(count, err)
			}
		})
	}
}

func TestLegacyResponseWithoutTotalDoesNotEstablishPartialBaseline(t *testing.T) {
	const student = "2023212345"
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	s := NewGradeService(dao.NewGradeDAO(db), zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, nil, newTestDetailDispatcher(t, nil), nil).(*gradeService)
	first := `{"xs0101id":"2023212345","jx0404id":"first","xqmc":"2020-2021-1","zcj":80}`
	second := `{"xs0101id":"2023212345","jx0404id":"second","xqmc":"2020-2021-1","zcj":90}`
	for i, body := range []string{
		`{"code":0,"data":[` + first + `]}`,
		`{"code":0,"total":2,"data":[` + first + `,` + second + `]}`,
	} {
		s.proxyClient = gradeProxyClient{body: body}
		got, err := s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: student, Refresh: true})
		if err != nil || len(got) != i+1 {
			t.Fatal(got, err)
		}
		var state model.GradeSyncState
		if err := db.First(&state).Error; err != nil || (state.InitializedAt != 0) != (i == 1) {
			t.Fatal(state, err)
		}
		var count int64
		if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatal(count, err)
		}
	}
	// 已有完整基线后，即使响应不带总数，明确观察到的分数变化也不能被吞掉。
	s.proxyClient = gradeProxyClient{body: `{"code":0,"data":[` + strings.Replace(first, `"zcj":80`, `"zcj":85`, 1) + `]}`}
	got, err := s.GetUpdateScore(context.Background(), student)
	if err != nil || len(got) != 1 || got[0].Cj != 85 {
		t.Fatal(got, err)
	}
}

func TestLegacyEmptyClassAndScoreStatesDoNotBlockNewGrades(t *testing.T) {
	const student = "2023212345"
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	old := model.Grade{StudentId: student, JxbId: "旧课程20201", Kcmc: "旧课程", Xnm: 2020, Xqm: 1, Cj: 80, ChangeVersion: 3,
		RegularGradePercent: RegularGradePercentMSG, FinalGradePercent: FinalGradePercentMAG}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	sent := make(chan domain.NeedDetailGrade, 2)
	s := NewGradeService(dao.NewGradeDAO(db), zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil,
		gradeProxyClient{body: `{"code":0,"total":4,"data":[
		{"xs0101id":"2023212345","jx0404id":"","kc_mc":"旧课程","xqmc":"2020-2021-1","zcj":80},
		{"xs0101id":"2023212345","jx0404id":"new-class","kc_mc":"新课程","xqmc":"2025-2026-1","zcj":90,"zcjstr":"优秀"},
		{"xs0101id":"2023212345","jx0404id":"unpublished","zcj":0,"zcjstr":"缓考"},
		{"xs0101id":"2023212345","jx0404id":"","xqmc":"2025-2026-1","zcj":85}]}`}, newTestDetailDispatcher(t, sent), nil)
	got, err := s.GetUpdateScore(context.Background(), student)
	if err != nil || len(got) != 1 || got[0].JxbId != "new-class" {
		t.Fatal(got, err)
	}
	var stored []model.Grade
	if err := db.Find(&stored).Error; err != nil || len(stored) != 2 {
		t.Fatal(stored, err)
	}
	for _, grade := range stored {
		if grade.JxbId == old.JxbId && (grade.NotificationID != nil || grade.ScoreVersion != 0 || grade.Cj != 80) {
			t.Fatal(grade)
		}
	}
	need := waitDetailEvent(t, sent)
	if need.StudentID != student || len(need.Grades) != 1 || need.Grades[0].JxbId != "new-class" {
		t.Fatal("expected one detail event for the real class", need)
	}
	got, err = s.GetUpdateScore(context.Background(), student)
	if err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if need := waitDetailEvent(t, sent); len(need.Grades) != 1 || need.Grades[0].JxbId != "new-class" {
		t.Fatal("expected only the real class on retry", need)
	}
	var count int64
	if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestUnavailableGraduateScorePreservesCacheAndOtherNotifications(t *testing.T) {
	const student = "2023112345"
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	d := dao.NewGradeDAO(db)
	if _, err := d.SyncGrades(context.Background(), dao.GradeSnapshot{StudentID: student, SourceSystem: string(tool.XKPostgraduate), Complete: true, ObservedAt: time.Now(),
		Grades: []model.Grade{{StudentId: student, JxbId: "old", Xnm: 2020, Xqm: 1, Cj: 80}}}); err != nil {
		t.Fatal(err)
	}
	s := NewGradeService(d, zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil,
		gradeProxyClient{body: `{"totalCount":3,"items":[
		{"xh":"2023112345","jxb_id":"old","cj":"未发布"},
		{"xh":"2023112345","jxb_id":"graded","cj":"优秀"},
		{"xh":"2023112345","jxb_id":"new","xnm":"2020","xqm":"3","cj":"90"}]}`}, newTestDetailDispatcher(t, nil), nil)
	got, err := s.GetUpdateScore(context.Background(), student)
	if err != nil || len(got) != 1 || got[0].JxbId != "new" || got[0].Cj != 90 {
		t.Fatal(got, err)
	}
	stored, err := d.FindGrades(context.Background(), student, 0, 0)
	if err != nil || len(stored) != 2 {
		t.Fatal(stored, err)
	}
	for _, grade := range stored {
		if grade.JxbId == "old" && (grade.Cj != 80 || grade.ScoreVersion != 1 || grade.ChangeVersion != 1) {
			t.Fatal(grade)
		}
	}
}

func TestLegacyPseudoDetailTaskIsSkipped(t *testing.T) {
	d := &detailGradeDAO{grades: []model.Grade{{StudentId: "s", JxbId: "课程20201", Kcmc: "课程", Xnm: 2020, Xqm: 1, Cj: 80, RegularGradePercent: RegularGradePercentMSG}}}
	s := &gradeService{gradeDAO: d, l: zapx.NewZapLogger(zap.NewNop())}
	err := s.updateDetailScore(context.Background(), domain.NeedDetailGrade{StudentID: "s", Grades: d.grades}, func(context.Context, model.Grade) (crawler.Score, error) {
		t.Fatal("pseudo class ID reached detail crawler")
		return crawler.Score{}, nil
	})
	if err != nil || len(d.writes) != 0 {
		t.Fatal(err, d.writes)
	}
}

func TestUnscoredLegacyPseudoCourseDoesNotBlockNewGrade(t *testing.T) {
	for _, tc := range []struct {
		name    string
		student string
		body    string
	}{
		{"undergraduate", "2023212345", `{"code":0,"total":2,"data":[
		{"xs0101id":"2023212345","jx0404id":"","kc_mc":"旧课程","xqmc":"2020-2021-1","zcj":0,"zcjstr":"缓考"},
		{"xs0101id":"2023212345","jx0404id":"new","kc_mc":"新课程","xqmc":"2025-2026-1","zcj":90}]}`},
		{"postgraduate", "2023112345", `{"totalCount":2,"items":[
		{"xh":"2023112345","jxb_id":"","kcmc":"旧课程","xnm":"2020","xqm":"3","cj":"未发布"},
		{"xh":"2023112345","jxb_id":"new","kcmc":"新课程","xnm":"2025","xqm":"3","cj":"90"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGradeServiceTestDB(t)
			if err := dao.InitTables(db); err != nil {
				t.Fatal(err)
			}
			old := model.Grade{StudentId: tc.student, JxbId: "旧课程20201", Kcmc: "旧课程", Xnm: 2020, Xqm: 1, Cj: 80, ChangeVersion: 3}
			if err := db.Create(&old).Error; err != nil {
				t.Fatal(err)
			}
			d := dao.NewGradeDAO(db)
			s := NewGradeService(d, zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, gradeProxyClient{body: tc.body}, newTestDetailDispatcher(t, nil), nil)
			got, err := s.GetUpdateScore(context.Background(), tc.student)
			if err != nil || len(got) != 1 || got[0].JxbId != "new" {
				t.Fatal(got, err)
			}
			stored, err := d.FindGrades(context.Background(), tc.student, 0, 0)
			if err != nil || len(stored) != 2 {
				t.Fatal(stored, err)
			}
			for _, grade := range stored {
				if grade.JxbId == old.JxbId && (grade.Cj != 80 || grade.ChangeVersion != 3 || grade.NotificationID != nil) {
					t.Fatal("unavailable score changed the legacy cache", grade)
				}
			}
		})
	}
}

func TestInvalidGradeTermDoesNotBlockOtherCourses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		student string
		body    string
	}{
		{"undergraduate", "2023212345", `{"code":0,"total":2,"data":[
		{"xs0101id":"2023212345","jx0404id":"bad","kc_mc":"异常课程","xqmc":"invalid","zcj":95},
		{"xs0101id":"2023212345","jx0404id":"good","kc_mc":"正常课程","xqmc":"2025-2026-1","zcj":90}]}`},
		{"postgraduate", "2023112345", `{"totalCount":2,"items":[
		{"xh":"2023112345","jxb_id":"bad","kcmc":"异常课程","xnm":"2025","xqm":"unknown","cj":"95"},
		{"xh":"2023112345","jxb_id":"good","kcmc":"正常课程","xnm":"2025","xqm":"3","cj":"90"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGradeServiceTestDB(t)
			if err := dao.InitTables(db); err != nil {
				t.Fatal(err)
			}
			d := dao.NewGradeDAO(db)
			base := []model.Grade{
				{StudentId: tc.student, JxbId: "bad", Kcmc: "异常课程", Xnm: 2025, Xqm: 1, Cj: 80},
				{StudentId: tc.student, JxbId: "good", Kcmc: "正常课程", Xnm: 2025, Xqm: 1, Cj: 80},
			}
			if _, err := d.SyncGrades(context.Background(), dao.GradeSnapshot{StudentID: tc.student, SourceSystem: "test", Grades: base, Complete: true, ObservedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var before model.Grade
			if err := db.First(&before, "student_id = ? AND jxb_id = ?", tc.student, "bad").Error; err != nil {
				t.Fatal(err)
			}
			s := NewGradeService(d, zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, gradeProxyClient{body: tc.body}, newTestDetailDispatcher(t, nil), nil)
			got, err := s.GetUpdateScore(context.Background(), tc.student)
			if err != nil || len(got) != 1 || got[0].JxbId != "good" || got[0].Cj != 90 {
				t.Fatal("invalid term blocked valid score", got, err)
			}
			stored, err := d.FindGrades(context.Background(), tc.student, 0, 0)
			if err != nil || len(stored) != 2 {
				t.Fatal(stored, err)
			}
			for _, grade := range stored {
				if grade.JxbId == "bad" && (grade.Cj != 80 || grade.Xnm != 2025 || grade.Xqm != 1 || grade.ScoreVersion != 1 || grade.ChangeVersion != 1 || grade.NotificationIdentity() != before.NotificationIdentity()) {
					t.Fatal("invalid course overwrote the cache", grade)
				}
			}
			var issue model.GradeSyncIssue
			if err := db.First(&issue).Error; err != nil || !strings.Contains(issue.LastError, "metadata") {
				t.Fatal("invalid course was not retained for verification", issue, err)
			}
			var saved dao.GradeSnapshot
			if err := json.Unmarshal([]byte(issue.Payload), &saved); err != nil || len(saved.Invalid) != 1 || saved.Invalid[0].JxbId != "bad" || saved.Invalid[0].Cj != 95 || len(saved.Unscored) != 0 || saved.Complete {
				t.Fatal("invalid course was treated as unscored or complete", saved, err)
			}
			var count int64
			if err := db.Model(&model.GradeNotificationOutbox{}).Count(&count).Error; err != nil || count != 1 {
				t.Fatal(count, err)
			}
		})
	}
}

func TestInvalidGradeTermDoesNotInitializeNotificationBaseline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		student    string
		body       string
		invalid    string
		valid      string
		scoreField string
	}{
		{"undergraduate", "2023212345", `{"code":0,"total":2,"data":[
		{"xs0101id":"2023212345","jx0404id":"bad","xqmc":"invalid","zcj":80},
		{"xs0101id":"2023212345","jx0404id":"good","xqmc":"2025-2026-1","zcj":90}]}`, `"xqmc":"invalid"`, `"xqmc":"2025-2026-1"`, `"zcj":90`},
		{"postgraduate", "2023112345", `{"totalCount":2,"items":[
		{"xh":"2023112345","jxb_id":"bad","xnm":"2025","xqm":"unknown","cj":"80"},
		{"xh":"2023112345","jxb_id":"good","xnm":"2025","xqm":"3","cj":"90"}]}`, `"xqm":"unknown"`, `"xqm":"3"`, `"cj":"90"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGradeServiceTestDB(t)
			if err := dao.InitTables(db); err != nil {
				t.Fatal(err)
			}
			d := dao.NewGradeDAO(db)
			details := newTestDetailDispatcher(t, nil)
			refresh := func(body string) []domain.Grade {
				t.Helper()
				s := NewGradeService(d, zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil, gradeProxyClient{body: body}, details, nil)
				got, err := s.GetUpdateScore(context.Background(), tc.student)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			for range 2 {
				if got := refresh(tc.body); len(got) != 0 {
					t.Fatal("partial initial import generated notifications", got)
				}
				var state model.GradeSyncState
				if err := db.First(&state).Error; err != nil || state.InitializedAt != 0 {
					t.Fatal("invalid term initialized baseline", state, err)
				}
			}
			stored, err := d.FindGrades(context.Background(), tc.student, 0, 0)
			if err != nil || len(stored) != 1 || stored[0].JxbId != "good" {
				t.Fatal(stored, err)
			}
			repaired := strings.ReplaceAll(tc.body, tc.invalid, tc.valid)
			if got := refresh(repaired); len(got) != 0 {
				t.Fatal("repaired initial import generated historical notifications", got)
			}
			var state model.GradeSyncState
			if err := db.First(&state).Error; err != nil || state.InitializedAt == 0 {
				t.Fatal("complete import did not initialize baseline", state, err)
			}
			updated := strings.ReplaceAll(repaired, tc.scoreField, strings.ReplaceAll(tc.scoreField, "90", "95"))
			if got := refresh(updated); len(got) != 1 || got[0].JxbId != "good" || got[0].ScoreVersion != 2 {
				t.Fatal("normal notifications did not resume", got)
			}
		})
	}
}

func TestNoPublishedNumericGradesReturnsEmptyResults(t *testing.T) {
	db := newGradeServiceTestDB(t)
	if err := dao.InitTables(db); err != nil {
		t.Fatal(err)
	}
	s := NewGradeService(dao.NewGradeDAO(db), zapx.NewZapLogger(zap.NewNop()), gradeCookieClient{}, nil,
		gradeProxyClient{body: `{"code":0,"total":2,"data":[
		{"xs0101id":"2023212345","jx0404id":"pending","zcj":0,"zcjstr":"缓考"},
		{"xs0101id":"2023212345","jx0404id":"text","zcj":"优秀"}]}`}, newTestDetailDispatcher(t, nil), nil)
	grades, err := s.GetGradeByTerm(context.Background(), &domain.GetGradeByTermReq{StudentID: "2023212345", Refresh: true})
	if err != nil || len(grades) != 0 {
		t.Fatal(grades, err)
	}
	scores, err := s.GetGradeScore(context.Background(), "2023212345")
	if err != nil || len(scores) != 0 {
		t.Fatal(scores, err)
	}
	var count int64
	if err := db.Model(&model.Grade{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("unavailable grades were stored as zero", count, err)
	}
}

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/be-grade/domain"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-grade/repository/model"
	"github.com/asynccnu/ccnubox-be/common/bizpkg/proxy"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"go.uber.org/zap"
)

type rankTestDAO struct {
	dao.RankDAO
	stores atomic.Int32
	stored chan struct{}
}

func (d *rankTestDAO) StoreRank(context.Context, *model.Rank) error {
	d.stores.Add(1)
	if d.stored != nil {
		d.stored <- struct{}{}
	}
	return nil
}
func (d *rankTestDAO) RankExist(context.Context, string, *dao.Period) bool { return false }

type controlledRankProxy struct {
	started chan *http.Request
	release chan struct{}
	calls   atomic.Int32
}

func (p *controlledRankProxy) NewProxyClient(...proxy.Option) *proxy.HttpClient {
	return &proxy.HttpClient{Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p.calls.Add(1)
		p.started <- req
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-p.release:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"items":[{"tiptitle":"<span class='red'>3.5</span> <span class='red'>2</span>","kcmc":"fixture"}]}`)), Request: req}, nil
		}
	})}}
}

type rankWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *rankWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func newRankFixture() (*rankService, *controlledRankProxy, *rankTestDAO, func()) {
	p := &controlledRankProxy{started: make(chan *http.Request, 8), release: make(chan struct{})}
	d := &rankTestDAO{}
	s := &rankService{rankDAO: d, l: zapx.NewZapLogger(zap.NewNop()), userClient: gradeCookieClient{}, proxyClient: p}
	var once sync.Once
	return s, p, d, func() { once.Do(func() { close(p.release) }) }
}

func TestRankUpdateCoalescesSamePeriodAndIndependentCancellation(t *testing.T) {
	s, p, d, release := newRankFixture()
	defer release()
	term := &domain.GetRankByTermReq{StudentId: "student", XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 2, Refresh: true}
	type traceKey struct{}
	leader, cancel := context.WithCancel(context.WithValue(context.Background(), traceKey{}, "trace-fixture"))
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := s.GetRankByTerm(leader, term); first <- err }()
	var req *http.Request
	select {
	case req = <-p.started:
	case <-time.After(time.Second):
		t.Fatal("rank fetch did not start")
	}
	if req.Context().Value(traceKey{}) != "trace-fixture" {
		t.Fatal("outbound request lost context values")
	}
	waitCtx := &rankWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() {
		r, err := s.GetRankByTerm(waitCtx, term)
		if err == nil && (r == nil || r.Rank != "2") {
			err = errors.New("bad rank result")
		}
		second <- err
	}()
	select {
	case <-waitCtx.waiting:
	case <-p.started:
		t.Fatal("duplicate outbound rank fetch")
	case <-time.After(time.Second):
		t.Fatal("waiter did not join")
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not leave")
	}
	if req.Context().Err() != nil {
		t.Fatalf("shared HTTP request canceled: %v", req.Context().Err())
	}
	release()
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter blocked")
	}
	if p.calls.Load() != 1 || d.stores.Load() != 1 {
		t.Fatalf("calls=%d stores=%d", p.calls.Load(), d.stores.Load())
	}
}

func TestRankOutboundContextIsBounded(t *testing.T) {
	s, p, _, release := newRankFixture()
	defer release()
	term := dao.Period{XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 2}
	done := make(chan error, 1)
	go func() { _, err := s.UpdateRank(context.Background(), "student", &term); done <- err }()
	select {
	case req := <-p.started:
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 30*time.Second {
			t.Fatal("outbound rank HTTP request lacks bounded deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("rank fetch did not start")
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("rank fetch did not finish")
	}
}

func TestRankFlightKeySeparatesStudentAndFullPeriod(t *testing.T) {
	s, p, d, release := newRankFixture()
	defer release()
	base := dao.Period{XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 2}
	terms := []struct {
		student string
		term    dao.Period
	}{
		{"a", base}, {"b", base}, {"a", dao.Period{XnmBegin: 2023, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 2}},
		{"a", dao.Period{XnmBegin: 2024, XnmEnd: 2026, XqmBegin: 1, XqmEnd: 2}},
		{"a", dao.Period{XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 2, XqmEnd: 2}},
		{"a", dao.Period{XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 3}},
	}
	done := make(chan error, len(terms))
	for _, x := range terms {
		go func() { _, err := s.UpdateRank(context.Background(), x.student, &x.term); done <- err }()
	}
	for range terms {
		select {
		case <-p.started:
		case <-time.After(time.Second):
			t.Fatal("different rank requests incorrectly combined")
		}
	}
	release()
	for range terms {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("rank requests did not finish")
		}
	}
	if p.calls.Load() != int32(len(terms)) || d.stores.Load() != int32(len(terms)) {
		t.Fatalf("calls=%d stores=%d", p.calls.Load(), d.stores.Load())
	}
}

func TestRankSendHonorsContextCancellation(t *testing.T) {
	_, p, _, release := newRankFixture()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := send(ctx, "fixture-cookie", "202403", "202512", p); done <- err }()
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("HTTP request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP cancellation error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("rank HTTP request did not honor cancellation")
	}
}

func TestRankSharedFlightReturnsIndependentResponses(t *testing.T) {
	s, p, _, release := newRankFixture()
	defer release()
	term := dao.Period{XnmBegin: 2024, XnmEnd: 2025, XqmBegin: 1, XqmEnd: 2}
	type result struct {
		data *domain.GetRankByTermResp
		err  error
	}
	done := make(chan result, 2)
	run := func(ctx context.Context) { data, err := s.UpdateRank(ctx, "student", &term); done <- result{data, err} }
	go run(context.Background())
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("rank request did not start")
	}
	w := &rankWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	go run(w)
	select {
	case <-w.waiting:
	case <-p.started:
		t.Fatal("duplicate request")
	case <-time.After(time.Second):
		t.Fatal("waiter did not join")
	}
	release()
	results := make([]*domain.GetRankByTermResp, 0, 2)
	for range 2 {
		select {
		case r := <-done:
			if r.err != nil || r.data == nil || len(r.data.Include) != 1 {
				t.Fatalf("rank response=%+v error=%v", r.data, r.err)
			}
			results = append(results, r.data)
		case <-time.After(time.Second):
			t.Fatal("result missing")
		}
	}
	results[0].Rank = "changed"
	results[0].Include[0] = "changed"
	if results[1].Rank != "2" || results[1].Include[0] != "fixture" {
		t.Fatal("waiters share mutable result")
	}
}

func TestLoadRankAsyncRequestSurvivesCallerCancellationWithDeadline(t *testing.T) {
	s, p, d, release := newRankFixture()
	defer release()
	d.stored = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.LoadRank(ctx, &domain.LoadRankReq{StudentId: "student"})
	cancel()
	select {
	case req := <-p.started:
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 30*time.Second || req.Context().Err() != nil {
			t.Fatal("background rank request is canceled or unbounded")
		}
	case <-time.After(time.Second):
		t.Fatal("background request did not start")
	}
	release()
	select {
	case <-d.stored:
	case <-time.After(time.Second):
		t.Fatal("background rank result not stored")
	}
}

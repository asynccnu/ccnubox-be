package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/be-feed/domain"
	"github.com/asynccnu/ccnubox-be/be-feed/service"
	feedv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/feed/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type blockingFeedEventService struct {
	service.FeedEventService
	started chan struct{}
	release chan struct{}
}

func (s *blockingFeedEventService) PublicFeedEvent(context.Context, bool, domain.FeedEvent) (feedv1.PublishStatus, error) {
	close(s.started)
	<-s.release
	return feedv1.PublishStatus_ACCEPTED, nil
}

func TestValidatePublicFeedEventRequest(t *testing.T) {
	tests := []struct {
		name string
		req  *feedv1.PublicFeedEventReq
		code codes.Code
	}{
		{name: "nil request", code: codes.InvalidArgument},
		{name: "broadcast requires dedupe key", req: &feedv1.PublicFeedEventReq{IsAll: true, Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_MUXI}}, code: codes.InvalidArgument},
		{name: "broadcast stable key", req: &feedv1.PublicFeedEventReq{IsAll: true, Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_MUXI, DedupeKey: "announcement"}}, code: codes.OK},
		{name: "nil event", req: &feedv1.PublicFeedEventReq{StudentId: "u"}, code: codes.InvalidArgument},
		{
			name: "library requires durable metadata",
			req:  &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_LIBRARY}},
			code: codes.InvalidArgument,
		},
		{
			name: "library cannot contain credentials",
			req: &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{
				Type: feedv1.FeedEventType_LIBRARY, DedupeKey: "d", Source: "library", OccurredAt: 1,
				ExtendFields: map[string]string{"cas_token": "secret"},
			}},
			code: codes.InvalidArgument,
		},
		{
			name: "valid library event",
			req: &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{
				Type: feedv1.FeedEventType_LIBRARY, DedupeKey: "d", Source: "library", OccurredAt: 1,
				ExtendFields: map[string]string{"notification_type": "START_30"},
			}},
			code: codes.OK,
		},
		{
			name: "valid team success",
			req:  &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_LIBRARY, DedupeKey: "d", Source: "library", OccurredAt: 1, ExtendFields: map[string]string{"notification_type": "TEAM_SUCCESS", "team_id": "2102744440918429696", "on_date": "2026-09-23"}}},
			code: codes.OK,
		},
		{
			name: "team success requires team id",
			req:  &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_LIBRARY, DedupeKey: "d", Source: "library", OccurredAt: 1, ExtendFields: map[string]string{"notification_type": "TEAM_SUCCESS"}}},
			code: codes.InvalidArgument,
		},
		{
			name: "url at storage limit",
			req: &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{
				Type: feedv1.FeedEventType_GRADE, Url: strings.Repeat("a", 2047),
			}},
			code: codes.OK,
		},
		{
			name: "url exceeds storage limit",
			req: &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{
				Type: feedv1.FeedEventType_GRADE, Url: strings.Repeat("a", 2048),
			}},
			code: codes.InvalidArgument,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePublicFeedEventRequest(tt.req)
			if got := status.Code(err); got != tt.code {
				t.Fatalf("code = %v, want %v (err=%v)", got, tt.code, err)
			}
		})
	}
}

func TestAllowListConversionPreservesOptionalLibrary(t *testing.T) {
	without := convAllowListFromGRPCToDomain(&feedv1.AllowList{StudentId: "u"})
	if without.Library != nil {
		t.Fatal("absent optional library field must remain nil")
	}
	disabled := false
	with := convAllowListFromGRPCToDomain(&feedv1.AllowList{StudentId: "u", Library: &disabled})
	if with.Library == nil || *with.Library {
		t.Fatal("explicit false library field was not preserved")
	}
}

func TestPublicFeedEventWaitsForBrokerAck(t *testing.T) {
	req := &feedv1.PublicFeedEventReq{StudentId: "u", Event: &feedv1.FeedEvent{Type: feedv1.FeedEventType_GRADE}}

	feedService := &blockingFeedEventService{started: make(chan struct{}), release: make(chan struct{})}
	server := &FeedServiceServer{feedEventService: feedService, l: zapx.NewZapLogger(zap.NewNop())}
	returned := make(chan error, 1)
	go func() {
		_, err := server.PublicFeedEvent(context.Background(), req)
		returned <- err
	}()
	select {
	case <-feedService.started:
	case <-time.After(time.Second):
		t.Fatal("publish did not reach producer")
	}
	select {
	case <-returned:
		t.Fatal("publish returned before broker acknowledgement")
	default:
	}
	close(feedService.release)
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("publish did not return after acknowledgement")
	}
}

func TestInvitationRPCValidationMatchesStorage(t *testing.T) {
	for _, expiry := range []string{"2", "", "1", "-1", "bad", "9223372036854775808"} {
		event := &feedv1.FeedEvent{Type: feedv1.FeedEventType_LIBRARY, Source: "library", DedupeKey: "key", OccurredAt: 1, ExtendFields: map[string]string{"notification_type": "TEAM_INVITATION", "team_id": "123", "expires_at": expiry}}
		rpcErr := validatePublicFeedEventRequest(&feedv1.PublicFeedEventReq{StudentId: "A", Event: event})
		storageErr := domain.ValidateFeedEventForStorage(domain.FeedEvent{StudentId: "A", Type: "library", Source: event.Source, DedupeKey: event.DedupeKey, OccurredAt: event.OccurredAt, ExtendFields: event.ExtendFields})
		if (rpcErr == nil) != (storageErr == nil) || (rpcErr == nil) != (expiry == "2") {
			t.Fatalf("expiry=%q rpc=%v storage=%v", expiry, rpcErr, storageErr)
		}
	}
}

type officialListCountStub struct {
	service.MuxiOfficialMSGService
	received domain.OfficialWhiteList
}

func (s *officialListCountStub) SetOfficialWhiteList(_ context.Context, list domain.OfficialWhiteList) (int, error) {
	s.received = list
	return 17, nil
}
func TestSetOfficialWhiteListReturnsResolvedRecipientCount(t *testing.T) {
	svc := &officialListCountStub{}
	server := &FeedServiceServer{muxiOfficialMSGService: svc}
	resp, err := server.SetOfficialWhiteList(context.Background(), &feedv1.SetOfficialWhiteListReq{Strategy: "all", All: true, ExpiresAt: 12345})
	if err != nil || resp.UserCount != 17 || resp.Strategy != "all" || !svc.received.All {
		t.Fatalf("response=%+v received=%+v error=%v", resp, svc.received, err)
	}
}

type legacyRetryTriggerService struct {
	service.FeedEventService
	started  chan string
	release  chan struct{}
	finished chan struct{}
}

func (s *legacyRetryTriggerService) GetFeedEvents(_ context.Context, studentID string) ([]domain.FeedEventVO, []domain.FeedEvent, error) {
	return nil, []domain.FeedEvent{{ID: 42, StudentId: studentID}}, nil
}

func (s *legacyRetryTriggerService) RetryFeedFailEvents(_ context.Context, studentID string, events []domain.FeedEvent, _ service.PushService) []service.ErrWithData {
	defer close(s.finished)
	if len(events) == 1 && events[0].StudentId == studentID && events[0].ID == 42 {
		s.started <- studentID
	}
	<-s.release
	return nil
}

func TestGetFeedEventsDispatchesHistoricalRetryWithoutBlockingResponse(t *testing.T) {
	svc := &legacyRetryTriggerService{started: make(chan string, 1), release: make(chan struct{}), finished: make(chan struct{})}
	defer func() {
		select {
		case <-svc.release:
		default:
			close(svc.release)
		}
	}()
	server := &FeedServiceServer{feedEventService: svc, l: zapx.NewZapLogger(zap.NewNop())}
	returned := make(chan error, 1)
	go func() {
		_, err := server.GetFeedEvents(context.Background(), &feedv1.GetFeedEventsReq{StudentId: "20260001"})
		returned <- err
	}()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("historical retry blocked inbox response")
	}
	select {
	case sid := <-svc.started:
		if sid != "20260001" {
			t.Fatal("wrong retry student")
		}
	case <-time.After(time.Second):
		t.Fatal("historical retry not delegated")
	}
	close(svc.release)
	select {
	case <-svc.finished:
	case <-time.After(time.Second):
		t.Fatal("retry goroutine did not finish")
	}
}

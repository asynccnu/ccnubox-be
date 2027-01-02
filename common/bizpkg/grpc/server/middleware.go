package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	feedv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/feed/v1"
	libraryv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/library/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/errorx"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// LoggingMiddleware 返回一个日志中间件
func LoggingMiddleware(l logger.Logger) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req interface{}) (interface{}, error) {
			// 获取请求信息
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return handler(ctx, req)
			}

			// 记录请求开始时间
			start := time.Now()

			// 获取调用方信息：服务名称和方法
			operationName := tr.Operation() // 获取调用的服务名称

			endPointName := tr.Endpoint() // 获取调用的具体方法名
			reqHeader := tr.RequestHeader()
			// 执行下一个 handler
			reply, err := handler(ctx, req)

			// 计算耗时
			duration := time.Since(start)

			if err != nil {
				// 捕获错误并记录
				l.WithContext(ctx).Error("执行业务逻辑出错",
					logger.Error(err),
					logger.String("operationName", operationName),
					logger.String("endPointName", endPointName),
					logger.String("request", requestLogValue(req)),
					logger.String("reqHeader", fmt.Sprintf("%v", reqHeader)),
					logger.String("duration", duration.String()),
				)
				//这里会解包获取到存储的grpc的error,这样可以保证服务内的链路不会向外暴露
				if cause := errorx.Unwrap(err); cause != nil {
					err = cause
				}

			} else {
				// 记录常规日志
				l.WithContext(ctx).Info("请求成功",
					logger.String("operationName", operationName),
					logger.String("endPointName", endPointName),
					logger.String("request", requestLogValue(req)),
					logger.String("reqHeader", fmt.Sprintf("%v", reqHeader)),
					logger.String("duration", duration.String()),
				)
			}

			return reply, err
		}
	}
}

func HealthMiddleware(hs *health.Server) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req interface{}) (interface{}, error) {
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return handler(ctx, req)
			}
			serverName := tr.Operation()
			reply, err := handler(ctx, req)
			if err != nil {
				hs.SetServingStatus(serverName, healthpb.HealthCheckResponse_NOT_SERVING)
			}
			return reply, err
		}
	}
}

// 邀请请求含收件人列表，成功和失败均不能将其写入通用 RPC 日志。
func requestLogValue(req any) string {
	switch value := req.(type) {
	case *libraryv1.DeleteCommentReq:
		return "[REDACTED: delete comment]"
	case *libraryv1.NotifyTeamInvitationRequest:
		return "[REDACTED: team invitation]"
	case *feedv1.PublicFeedEventReq:
		if value.GetEvent().GetType() == feedv1.FeedEventType_LIBRARY && strings.EqualFold(strings.TrimSpace(value.GetEvent().GetExtendFields()["notification_type"]), "TEAM_INVITATION") {
			return "[REDACTED: team invitation feed]"
		}
	}
	return fmt.Sprintf("%v", req)
}

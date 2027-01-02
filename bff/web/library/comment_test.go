package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/asynccnu/ccnubox-be/bff/errs"
	"github.com/asynccnu/ccnubox-be/bff/web"
	"github.com/asynccnu/ccnubox-be/bff/web/ijwt"
	"github.com/asynccnu/ccnubox-be/bff/web/middleware"
	v1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/library/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type commentDeleteClient struct {
	v1.LibraryServiceClient
	req *v1.DeleteCommentReq
	err error
}

func (c *commentDeleteClient) DeleteOwnComment(_ context.Context, req *v1.DeleteCommentReq, _ ...grpc.CallOption) (*v1.Resp, error) {
	c.req = req
	if c.err != nil {
		return nil, c.err
	}
	return &v1.Resp{Message: "success"}, nil
}

type commentDeleteTestJWT struct{ ijwt.Handler }

func (commentDeleteTestJWT) JWTKey() []byte { return []byte("comment-test-key") }
func (commentDeleteTestJWT) CheckSession(*gin.Context, string) (bool, error) {
	return false, nil
}

func TestDeleteCommentHTTPUsesAuthenticatedOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	auth := commentDeleteTestJWT{}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	client := &commentDeleteClient{}
	router := gin.New()
	router.Use(middleware.NewLoggerMiddleware(zapx.NewZapLogger(zap.NewNop())).MiddlewareFunc())
	// An admin is also a regular authenticated user on this route, with no implicit override.
	NewLibraryHandler(client, map[string]struct{}{"admin": {}}).RegisterRoutes(router.Group("/api/v1"), middleware.NewLoginMiddleWare(auth, rdb).MiddlewareFunc())

	for _, tc := range []struct {
		name, user, url string
		rpcErr          error
		wantStatus      int
		wantCode        int
	}{
		{"owner", "owner", "/api/v1/library/delete_comment?id=7", nil, 200, 0},
		{"non-owner cannot spoof query", "other", "/api/v1/library/delete_comment?id=7&operator_student_id=owner&username=owner&student_id=owner", status.Error(codes.PermissionDenied, "denied"), 403, errs.DELETE_COMMENT_FORBIDDEN_ERROR_CODE},
		{"admin has no implicit override", "admin", "/api/v1/library/delete_comment?id=7&admin=true", status.Error(codes.PermissionDenied, "denied"), 403, errs.DELETE_COMMENT_FORBIDDEN_ERROR_CODE},
		{"library rejects identity", "owner", "/api/v1/library/delete_comment?id=7", status.Error(codes.Unauthenticated, "missing identity"), 401, errs.UNAUTHORIZED_ERROR_CODE},
		{"library rejects invalid id", "owner", "/api/v1/library/delete_comment?id=7", status.Error(codes.InvalidArgument, "invalid id"), 422, errs.BAD_ENTITY_ERROR_CODE},
		{"old library fails closed", "owner", "/api/v1/library/delete_comment?id=7", status.Error(codes.Unimplemented, "old library"), 500, errs.DELETE_COMMENT_ERROR_CODE},
		{"unauthenticated", "", "/api/v1/library/delete_comment?id=7", nil, 401, errs.UNAUTHORIZED_ERROR_CODE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.req = nil
			client.err = tc.rpcErr
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			if tc.user != "" {
				token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, ijwt.UserClaims{StudentId: tc.user}).SignedString(auth.JWTKey())
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var resp web.Response
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("response body: %v", err)
			}
			if rec.Code != tc.wantStatus || resp.Code != tc.wantCode {
				t.Fatalf("HTTP status=%d code=%d body=%s", rec.Code, resp.Code, rec.Body.String())
			}
			if tc.user == "" {
				if client.req != nil {
					t.Fatal("unauthenticated request reached RPC")
				}
			} else if client.req == nil || client.req.GetId() != 7 || client.req.GetOperatorStudentId() != tc.user {
				t.Fatalf("unexpected RPC request: %v", client.req)
			}
		})
	}
}

package user

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/asynccnu/ccnubox-be/bff/web/ijwt"
	"github.com/asynccnu/ccnubox-be/bff/web/middleware"
	userv1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/user/v1"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

const (
	fixtureAccessKey  = "synthetic-access-key"
	fixtureRefreshKey = "synthetic-refresh-key"
	fixtureStudent    = "20260001"
	fixturePassword   = "synthetic-password-not-real"
)

type jwtFixtureUserClient struct {
	userv1.UserServiceClient
	t *testing.T
}

func (c jwtFixtureUserClient) CheckUser(_ context.Context, req *userv1.CheckUserReq, _ ...grpc.CallOption) (*userv1.CheckUserResp, error) {
	if req.StudentId != fixtureStudent || req.Password != fixturePassword {
		c.t.Error("login credentials were not forwarded correctly to user authentication")
	}
	return &userv1.CheckUserResp{Success: true}, nil
}

func (c jwtFixtureUserClient) SaveUser(_ context.Context, req *userv1.SaveUserReq, _ ...grpc.CallOption) (*userv1.SaveUserResp, error) {
	if req.StudentId != fixtureStudent || req.Password != fixturePassword {
		c.t.Error("login credentials were not forwarded correctly to user persistence")
	}
	return &userv1.SaveUserResp{}, nil
}

type jwtFixturePreloader struct{}

func (jwtFixturePreloader) PreLoad(context.Context, string) {}

func jwtFixtureRouter(t *testing.T) (*gin.Engine, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rc.Close() })
	handler := ijwt.NewRedisJWTHandler(rc, fixtureAccessKey, fixtureRefreshKey)
	g := gin.New()
	g.Use(middleware.NewLoggerMiddleware(zapx.NewZapLogger(zap.NewNop())).MiddlewareFunc())
	login := middleware.NewLoginMiddleWare(handler, rc)
	NewUserHandler(handler, jwtFixtureUserClient{t: t}, jwtFixturePreloader{}).
		RegisterRoutes(g.Group("/api/v1"), login.MiddlewareFunc())
	return g, mr
}

func jwtFixtureRequest(g *gin.Engine, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/users/"+path, strings.NewReader(body))
	req.Header.Set("User-Agent", "fixture-agent")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	return w
}

func assertPasswordFreeToken(t *testing.T, raw, key, ssid string, lifetime time.Duration) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return []byte(key), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || token == nil || !token.Valid {
		t.Fatal("issued token did not validate")
	}
	for field := range claims {
		if strings.EqualFold(field, "password") {
			t.Fatal("issued token unexpectedly contains password field")
		}
	}
	if claims["StudentId"] != fixtureStudent || claims["UserAgent"] != "fixture-agent" {
		t.Fatal("issued token identity changed")
	}
	id, ok := claims["Ssid"].(string)
	if !ok || id == "" || (ssid != "" && id != ssid) {
		t.Fatal("issued token session changed")
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil || time.Until(exp.Time) > lifetime || time.Until(exp.Time) < lifetime-time.Minute {
		t.Fatal("issued token expiration changed")
	}
	return claims
}

func legacyJWT(t *testing.T, key, ssid string, expiration time.Time) string {
	t.Helper()
	// Old signed tokens can contain a malformed password ciphertext. This is
	// an unused unknown JSON field now, not an authentication input.
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"StudentId": fixtureStudent, "Password": "legacy-malformed-ciphertext",
		"Ssid": ssid, "UserAgent": "fixture-agent", "exp": expiration.Unix(),
	}).SignedString([]byte(key))
	if err != nil {
		t.Fatal("cannot make legacy fixture token")
	}
	return token
}

func TestLoginAndRefreshIssuePasswordFreeTokens(t *testing.T) {
	g, _ := jwtFixtureRouter(t)
	w := jwtFixtureRequest(g, http.MethodPost, "login_ccnu", "",
		`{"student_id":"20260001","password":"synthetic-password-not-real"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("login status=%d", w.Code)
	}
	access := assertPasswordFreeToken(t, w.Header().Get("x-jwt-token"), fixtureAccessKey, "", time.Hour)
	ssid := access["Ssid"].(string)
	refresh := w.Header().Get("x-refresh-token")
	assertPasswordFreeToken(t, refresh, fixtureRefreshKey, ssid, 180*24*time.Hour)
	w = jwtFixtureRequest(g, http.MethodGet, "refresh_token", refresh, "")
	if w.Code != http.StatusOK {
		t.Fatalf("refresh status=%d", w.Code)
	}
	assertPasswordFreeToken(t, w.Header().Get("x-jwt-token"), fixtureAccessKey, ssid, time.Hour)
	if w.Header().Get("x-refresh-token") != "" {
		t.Fatal("refresh issuance behavior unexpectedly changed")
	}
}

func TestLegacyJWTCompatibilityAndSessionChecks(t *testing.T) {
	g, mr := jwtFixtureRouter(t)
	const ssid = "legacy-fixture-session"
	exp := time.Now().Add(time.Hour)
	legacyRefresh := legacyJWT(t, fixtureRefreshKey, ssid, exp)
	w := jwtFixtureRequest(g, http.MethodGet, "refresh_token", legacyRefresh, "")
	if w.Code != http.StatusOK {
		t.Fatalf("legacy refresh no longer accepted: %d", w.Code)
	}
	assertPasswordFreeToken(t, w.Header().Get("x-jwt-token"), fixtureAccessKey, ssid, time.Hour)

	for name, raw := range map[string]string{
		"wrong signature": legacyJWT(t, "wrong-fixture-key", ssid, exp),
		"expired":         legacyJWT(t, fixtureRefreshKey, ssid, time.Now().Add(-time.Hour)),
	} {
		t.Run(name, func(t *testing.T) {
			w := jwtFixtureRequest(g, http.MethodGet, "refresh_token", raw, "")
			if w.Code < 400 || w.Header().Get("x-jwt-token") != "" {
				t.Fatalf("invalid legacy token was accepted: status=%d", w.Code)
			}
		})
	}

	legacyAccess := legacyJWT(t, fixtureAccessKey, ssid, exp)
	w = jwtFixtureRequest(g, http.MethodGet, "logout", legacyAccess, "")
	if w.Code != http.StatusOK || w.Header().Get("x-jwt-token") != "" {
		t.Fatalf("legacy access token could not logout: status=%d", w.Code)
	}
	if !mr.Exists("ccnubox:users:ssid:" + ssid) {
		t.Fatal("logout did not persist the session revocation marker")
	}
	w = jwtFixtureRequest(g, http.MethodGet, "refresh_token", legacyRefresh, "")
	// The existing revoked-session branch may return HTTP 200 with no token.
	// Keep response semantics out of scope; the security invariant is that
	// a revoked session cannot get a newly signed access token.
	if w.Header().Get("x-jwt-token") != "" {
		t.Fatalf("revoked legacy session received a new token: status=%d", w.Code)
	}
}

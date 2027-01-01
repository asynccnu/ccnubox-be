package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/asynccnu/ccnubox-be/bff/conf"
	"github.com/gin-gonic/gin"
)

func TestBasicAuthRejectsMissingOrEmptyConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *conf.ServerConf
		want string
	}{
		{"nil config", nil, "missing basicAuth configuration"},
		{"missing section", &conf.ServerConf{}, "missing basicAuth configuration"},
		{"empty pair", &conf.ServerConf{BasicAuth: &conf.BasicAuthConf{}}, "basicAuth.username must not be empty"},
		{"empty username", &conf.ServerConf{BasicAuth: &conf.BasicAuthConf{Password: "fixture-secret"}}, "basicAuth.username must not be empty"},
		{"empty password", &conf.ServerConf{BasicAuth: &conf.BasicAuthConf{Username: "fixture-user"}}, "basicAuth.password must not be empty"},
		{"whitespace username", &conf.ServerConf{BasicAuth: &conf.BasicAuthConf{Username: " \t", Password: "fixture-secret"}}, "basicAuth.username must not be empty"},
		{"whitespace password", &conf.ServerConf{BasicAuth: &conf.BasicAuthConf{Username: "fixture-user", Password: " \t"}}, "basicAuth.password must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if got := recover(); got != tc.want {
					t.Errorf("expected safe panic %q, got %v", tc.want, got)
				}
			}()
			NewBasicAuthMiddleware(tc.cfg)
		})
	}
}

func TestBasicAuthDirectConstructionRejectsEmptyPassword(t *testing.T) {
	defer func() {
		if got := recover(); got != "basicAuth.password must not be empty" {
			t.Errorf("expected empty password to fail closed, got %v", got)
		}
	}()
	(&BasicAuthMiddleware{Username: "fixture-user"}).MiddlewareFunc()
}

func TestBasicAuthProtectedRoute(t *testing.T) {
	const user, password = "fixture-user", " fixture-secret "
	m := NewBasicAuthMiddleware(&conf.ServerConf{BasicAuth: &conf.BasicAuthConf{Username: user, Password: password}})
	g := gin.New()
	called := 0
	g.GET("/api/v1/metrics", m.MiddlewareFunc(), func(c *gin.Context) {
		called++
		c.Status(http.StatusOK)
	})
	for _, tc := range []struct {
		name, username, password string
		send                     bool
		want                     int
	}{
		{"missing header", "", "", false, http.StatusUnauthorized},
		{"empty pair", "", "", true, http.StatusUnauthorized},
		{"empty password", user, "", true, http.StatusUnauthorized},
		{"wrong password", user, "fixture-secret", true, http.StatusUnauthorized},
		{"correct credentials", user, password, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil)
			if tc.send {
				req.SetBasicAuth(tc.username, tc.password)
			}
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d", w.Code, tc.want)
			}
			if tc.want == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing BasicAuth challenge")
			}
		})
	}
	if called != 1 {
		t.Fatalf("protected handler called %d times, want 1", called)
	}
}

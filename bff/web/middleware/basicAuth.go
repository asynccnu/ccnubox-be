package middleware

import (
	"strings"

	"github.com/asynccnu/ccnubox-be/bff/conf"
	"github.com/gin-gonic/gin"
)

type BasicAuthMiddleware struct {
	Username string
	Password string
}

func NewBasicAuthMiddleware(cfg *conf.ServerConf) *BasicAuthMiddleware {
	if cfg == nil || cfg.BasicAuth == nil {
		panic("missing basicAuth configuration")
	}
	m := &BasicAuthMiddleware{
		Username: cfg.BasicAuth.Username,
		Password: cfg.BasicAuth.Password,
	}
	m.validate()
	return m
}

func (m *BasicAuthMiddleware) validate() {
	if strings.TrimSpace(m.Username) == "" {
		panic("basicAuth.username must not be empty")
	}
	if strings.TrimSpace(m.Password) == "" {
		panic("basicAuth.password must not be empty")
	}
}

func (m *BasicAuthMiddleware) MiddlewareFunc() gin.HandlerFunc {
	// Also fail closed if callers construct the exported struct directly.
	m.validate()
	return gin.BasicAuth(gin.Accounts{m.Username: m.Password})
}

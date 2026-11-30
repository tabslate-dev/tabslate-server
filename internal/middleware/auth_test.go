package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tabslate-dev/tabslate-server/internal/auth"
	"github.com/tabslate-dev/tabslate-server/internal/authstate"
	"github.com/gin-gonic/gin"
)

func TestAuthRejectsWhenAuthorizationStateIsUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret"
	token, err := auth.SignAccessToken("user-1", secret)
	if err != nil {
		t.Fatalf("sign access token: %v", err)
	}

	router := gin.New()
	router.Use(Auth(secret, failingStateReader{}))
	reached := false
	router.GET("/protected", func(c *gin.Context) {
		reached = true
		c.Status(http.StatusNoContent)
	})

	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	if reached {
		t.Fatal("protected handler ran after authorization-state lookup failed")
	}
}

func TestAuthRejectsTokenAtRevocationWatermark(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret"
	issuedAt := time.Date(2026, time.September, 12, 8, 30, 0, 123_456_789, time.UTC)
	token, err := auth.SignAccessTokenAt("user-1", secret, issuedAt)
	if err != nil {
		t.Fatalf("sign access token: %v", err)
	}

	router := gin.New()
	router.Use(Auth(secret, staticStateReader{state: authstate.State{
		IsVerified: true,
		ValidAfter: issuedAt.UnixNano(),
	}}))
	router.GET("/protected", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusUnauthorized)
	}
}

type failingStateReader struct{}

func (failingStateReader) Get(context.Context, string) (authstate.State, error) {
	return authstate.State{}, errors.New("database unavailable")
}

type staticStateReader struct {
	state authstate.State
}

func (r staticStateReader) Get(context.Context, string) (authstate.State, error) {
	return r.state, nil
}

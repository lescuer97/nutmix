package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lescuer97/nutmix/internal/mint"
	"github.com/lescuer97/nutmix/internal/utils"
)

func TestAuthMiddlewareEnforcesCanonicalPatternsWithoutMethodRestriction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, method, path, pattern string
		patterns                    []string
		wantCode                    int
		clear                       bool
		disabled                    bool
	}{
		{name: "blind prefix", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "/v1/mint/*", patterns: nil, wantCode: http.StatusUnauthorized, clear: false, disabled: false},
		{name: "blind melt", method: http.MethodPost, path: "/v1/melt/quote/bolt11", pattern: "/v1/melt/*", patterns: nil, wantCode: http.StatusUnauthorized, clear: false, disabled: false},
		{name: "blind PUT remains protected", method: http.MethodPut, path: "/v1/mint/bolt11", pattern: "/v1/mint/*", patterns: nil, wantCode: http.StatusUnauthorized, clear: false, disabled: false},
		{name: "clear prefix", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "/v1/mint/*", patterns: nil, wantCode: http.StatusUnauthorized, clear: true, disabled: false},
		{name: "clear PUT remains protected", method: http.MethodPut, path: "/v1/mint/bolt11", pattern: "/v1/mint/*", patterns: nil, wantCode: http.StatusUnauthorized, clear: true, disabled: false},
		{name: "blind unsupported regex", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "^/v1/(mint|melt)/.*", patterns: nil, wantCode: http.StatusInternalServerError, clear: false, disabled: false},
		{name: "clear unsupported regex", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "^/v1/(mint|melt)/.*", patterns: nil, wantCode: http.StatusInternalServerError, clear: true, disabled: false},
		{name: "blind invalid after nonmatch", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: []string{"/other", ""}, wantCode: http.StatusInternalServerError, clear: false, disabled: false},
		{name: "clear invalid after nonmatch", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: []string{"/other", ""}, wantCode: http.StatusInternalServerError, clear: true, disabled: false},
		{name: "blind match before invalid", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: []string{"/v1/mint/*", ""}, wantCode: http.StatusUnauthorized, clear: false, disabled: false},
		{name: "clear match before invalid", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: []string{"/v1/mint/*", ""}, wantCode: http.StatusUnauthorized, clear: true, disabled: false},
		{name: "blind disabled invalid config", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: nil, wantCode: http.StatusOK, clear: false, disabled: true},
		{name: "clear disabled invalid config", method: http.MethodGet, path: "/v1/mint/bolt11", pattern: "", patterns: nil, wantCode: http.StatusOK, clear: true, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			config := utils.Config{MINT_REQUIRE_AUTH: !tc.disabled} //nolint:exhaustruct_v5 // auth middleware only needs auth settings
			patterns := tc.patterns
			if patterns == nil {
				patterns = []string{tc.pattern}
			}
			if tc.clear {
				config.MINT_AUTH_CLEAR_AUTH_URLS = patterns
			} else {
				config.MINT_AUTH_BLIND_AUTH_URLS = patterns
			}
			m := &mint.Mint{Config: config} //nolint:exhaustruct_v5 // handlers only access config before rejecting missing auth
			r := gin.New()
			if tc.clear {
				r.Use(ClearAuthMiddleware(m))
			} else {
				r.Use(BlindAuthMiddleware(m))
			}
			r.Handle(tc.method, tc.path, func(c *gin.Context) { called = true; c.Status(http.StatusOK) })
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if called != tc.disabled {
				t.Fatalf("handler called = %v, want %v", called, tc.disabled)
			}
		})
	}
}

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// Claude Code sends HEAD <base URL>/api/hello before its first upstream call,
// to warm the connection and check reachability, and treats a non-200 as
// "upstream unreachable". It carries no credentials.
func TestAPIHelloHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, method := range []string{http.MethodHead, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			engine := gin.New()
			engine.GET("/api/hello", apiHelloHandler)
			engine.HEAD("/api/hello", apiHelloHandler)

			req := httptest.NewRequest(method, "/api/hello", nil)
			if auth := req.Header.Get("Authorization"); auth != "" {
				t.Fatalf("probe request unexpectedly carries credentials: %q", auth)
			}

			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusOK {
				t.Fatalf("%s /api/hello status = %d, want %d", method, recorder.Code, http.StatusOK)
			}
		})
	}
}

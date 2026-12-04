package routes_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"order-service/internal/interfaces/http/handlers"
	"order-service/internal/interfaces/http/middleware"
	"order-service/internal/interfaces/http/routes"
	"order-service/tests/testutil"
)

func TestSetupOrderRoutes_NoCancelRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	orderHandler := handlers.NewOrderHandler(nil, nil, nil, nil, nil, nil)
	routes.SetupOrderRoutes(router, orderHandler, middleware.NewMiddleware())

	for _, role := range []string{"customer", "owner"} {
		req := httptest.NewRequest(http.MethodPost, "/orders/"+testutil.MustNewID().String()+"/cancel", nil)
		req.Header.Set("X-User-ID", testutil.MustNewID().String())
		req.Header.Set("X-User-Role", role)
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code, role)
	}
}

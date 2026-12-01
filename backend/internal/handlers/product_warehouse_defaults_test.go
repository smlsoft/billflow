package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"billflow/internal/config"
	"billflow/internal/repository"
	"billflow/internal/services/sml"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func TestSaveProductWarehouseDefaultsValidatesPairsAndAllowsClearing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ic/warehouses":
			fmt.Fprint(w, `{"success":true,"data":[{"code":"ST01","shelves":[{"code":"LC01"}]},{"code":"ST02","shelves":[{"code":"LC02"}]}],"meta":{"total":2,"size":200}}`)
		case "/api/v1/ic/products/warehouse-shelves/capability":
			fmt.Fprint(w, `{"success":true,"data":{"warehouse_shelves":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gateway.Close()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	logger := zap.NewNop()
	cache := sml.NewWarehouseCache(sml.NewWarehouseClient(sml.PartyConfig{BaseURL: gateway.URL}, logger), logger)
	if err := cache.RefreshNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := &CatalogHandler{cfg: &config.Config{ShopeeSMLURL: gateway.URL, ShopeeSMLDatabase: "tenant1"},
		appSettings: repository.NewAppSettingsRepo(db), warehouseCache: cache, logger: logger,
		productClient: sml.NewProductClient(gateway.URL, "", "", "", "tenant1", logger),
	}
	router := gin.New()
	router.PUT("/defaults", h.SaveProductWarehouseDefaults)
	key := h.productWarehouseDefaultsKey()
	for _, tc := range []struct {
		body   string
		want   int
		stored string
	}{
		{`{}`, 400, ""},
		{`{"warehouse_shelves":null}`, 400, ""},
		{`{"warehouse_shelves":[{"wh_code":"ST01","shelf_code":"LC02"}]}`, 400, ""},
		{`{"warehouse_shelves":[{"wh_code":"ST01","shelf_code":"LC01"},{"wh_code":"ST01 ","shelf_code":"LC01"}]}`, 400, ""},
		{`{"warehouse_shelves":[{"wh_code":"ST01","shelf_code":"LC01"},{"wh_code":"ST02","shelf_code":"LC02"}]}`, 200, `{"warehouse_shelves":[{"wh_code":"ST01","shelf_code":"LC01"},{"wh_code":"ST02","shelf_code":"LC02"}]}`},
		{`{"warehouse_shelves":[]}`, 200, `{"warehouse_shelves":[]}`},
	} {
		if tc.stored != "" {
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO app_settings").WithArgs(key, tc.stored, false, nil).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
		}
		request := httptest.NewRequest(http.MethodPut, "/defaults", strings.NewReader(tc.body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != tc.want {
			t.Fatalf("%s: got %d (%s), want %d", tc.body, response.Code, response.Body, tc.want)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	h.cfg.ShopeeSMLDatabase = "tenant2"
	if h.productWarehouseDefaultsKey() == key {
		t.Fatal("defaults must not carry over to another SML database")
	}
}

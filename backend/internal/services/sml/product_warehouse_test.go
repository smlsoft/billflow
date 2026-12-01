package sml

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCreateProductWarehouseContract(t *testing.T) {
	for _, tc := range []struct {
		name       string
		supported  bool
		configured bool
		echo       string
		wantErr    error
	}{
		{"legacy gateway blocks writes with defaults", false, true, "", ErrWarehouseDefaultsUnsupported},
		{"creates without defaults on legacy gateway", false, false, "", nil},
		{"creates with both pairs confirmed", true, true, `,"warehouse_shelves":[{"wh_code":"ST02","shelf_code":"LC02"},{"wh_code":"ST01","shelf_code":"LC01"}]`, nil},
		{"reports unconfirmed result if one pair missing", true, true, `,"warehouse_shelves":[{"wh_code":"ST01","shelf_code":"LC01"}]`, ErrProductWarehousesUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, probes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ic/products/warehouse-shelves/capability":
					probes.Add(1)
					if !tc.supported {
						http.NotFound(w, r)
						return
					}
					fmt.Fprint(w, `{"success":true,"data":{"warehouse_shelves":true}}`)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/ic/products":
					writes.Add(1)
					var in CreateProductRequest
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						t.Error(err)
					}
					if tc.configured && (len(in.WarehouseShelves) != 2 || in.WarehouseShelves[1].ShelfCode != "LC02") {
						t.Errorf("missing configured pairs: %+v", in.WarehouseShelves)
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"success":true,"data":{"code":"P01"`+tc.echo+`}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client := NewProductClient(srv.URL, "", "", "", "customer", nil)
			input := CreateProductRequest{Code: "P01", Name: "Product"}
			if tc.configured {
				input.WarehouseShelves = []ProductWarehouseShelf{{"ST01", "LC01"}, {"ST02", "LC02"}}
			}
			_, _, err := client.CreateProduct(context.Background(), input)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == ErrWarehouseDefaultsUnsupported && writes.Load() != 0 {
				t.Fatal("legacy gateway received a product write")
			}
			if tc.wantErr != ErrWarehouseDefaultsUnsupported && writes.Load() != 1 {
				t.Fatalf("expected one write, got %d", writes.Load())
			}
			if !tc.configured && probes.Load() != 0 {
				t.Fatal("legacy product creation must not depend on capability endpoint")
			}
		})
	}
}

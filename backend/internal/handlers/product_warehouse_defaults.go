package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"billflow/internal/models"
	"billflow/internal/services/sml"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type productWarehouseDefaults struct {
	WarehouseShelves []sml.ProductWarehouseShelf `json:"warehouse_shelves"`
}

func (h *CatalogHandler) productWarehouseDefaultsKey() string {
	// Distinct SML destinations can have different warehouses with the same code.
	scope := strings.TrimRight(h.cfg.ShopeeSMLURL, "/") + "\x00" + h.cfg.ShopeeSMLDatabase
	return fmt.Sprintf("sml.product_warehouse_defaults.%x", sha256.Sum256([]byte(scope)))
}

func (h *CatalogHandler) loadProductWarehouseDefaults() (productWarehouseDefaults, error) {
	settings := productWarehouseDefaults{WarehouseShelves: []sml.ProductWarehouseShelf{}}
	if h.appSettings == nil || h.cfg == nil {
		return settings, fmt.Errorf("product warehouse defaults storage is not configured")
	}
	raw, err := h.appSettings.GetValue(h.productWarehouseDefaultsKey())
	if err != nil || raw == "" {
		return settings, err
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return settings, err
	}
	return settings, normalizeProductWarehouseDefaults(&settings)
}

func normalizeProductWarehouseDefaults(settings *productWarehouseDefaults) error {
	if settings.WarehouseShelves == nil || len(settings.WarehouseShelves) > 50 {
		return fmt.Errorf("ระบุรายการคลังและพื้นที่เก็บไม่เกิน 50 คู่")
	}
	seen := make(map[sml.ProductWarehouseShelf]bool, len(settings.WarehouseShelves))
	for i := range settings.WarehouseShelves {
		pair := &settings.WarehouseShelves[i]
		pair.WHCode = strings.TrimSpace(pair.WHCode)
		pair.ShelfCode = strings.TrimSpace(pair.ShelfCode)
		for _, code := range []string{pair.WHCode, pair.ShelfCode} {
			if code == "" || len(code) > 128 || strings.IndexFunc(code, unicode.IsControl) != -1 {
				return fmt.Errorf("กรอกรหัสคลังและรหัสพื้นที่เก็บให้ถูกต้อง")
			}
		}
		if seen[*pair] {
			return fmt.Errorf("คู่คลัง %s / %s ซ้ำกัน", pair.WHCode, pair.ShelfCode)
		}
		seen[*pair] = true
	}
	return nil
}

func (h *CatalogHandler) GetProductWarehouseDefaults(c *gin.Context) {
	settings, err := h.loadProductWarehouseDefaults()
	if err != nil {
		h.productWarehouseSettingsError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, settings)
}

func (h *CatalogHandler) SaveProductWarehouseDefaults(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64*1024)
	var settings productWarehouseDefaults
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "รูปแบบการตั้งค่าคลังสินค้าไม่ถูกต้อง"})
		return
	}
	if err := normalizeProductWarehouseDefaults(&settings); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if h.appSettings == nil || h.cfg == nil || h.productClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ยังไม่ได้ตั้งค่าการเชื่อมต่อ SML"})
		return
	}
	if len(settings.WarehouseShelves) != 0 {
		if h.warehouseCache == nil || h.warehouseCache.LastSync().IsZero() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ยังไม่มีรายการคลังจาก SML กรุณาซิงก์ข้อมูลคลังและพื้นที่เก็บก่อน"})
			return
		}
		for _, pair := range settings.WarehouseShelves {
			if !h.warehouseCache.HasShelf(pair.WHCode, pair.ShelfCode) {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("ไม่พบคู่ %s / %s ในรายการ SML กรุณาซิงก์ข้อมูลคลังแล้วเลือกใหม่", pair.WHCode, pair.ShelfCode)})
				return
			}
		}
		if err := h.productClient.CheckWarehouseShelfSupport(c.Request.Context()); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		h.productWarehouseSettingsError(c, err)
		return
	}
	userID := c.GetString("user_id")
	if err := h.appSettings.UpsertMany(map[string]string{h.productWarehouseDefaultsKey(): string(raw)}, nil, userID); err != nil {
		h.productWarehouseSettingsError(c, err)
		return
	}
	if h.auditRepo != nil {
		if err := h.auditRepo.Log(models.AuditEntry{
			Action: "product_warehouse_defaults_updated", Source: "settings", UserID: &userID, Detail: settings,
		}); err != nil {
			h.logger.Warn("product_warehouse_defaults_audit_failed", zap.Error(err))
		}
	}
	c.JSON(http.StatusOK, settings)
}

func (h *CatalogHandler) productWarehouseSettingsError(c *gin.Context, err error) {
	h.logger.Error("product_warehouse_defaults_failed", zap.Error(err))
	c.JSON(http.StatusInternalServerError, gin.H{"error": "อ่านหรือบันทึกค่าคลังสินค้าไม่สำเร็จ กรุณาลองอีกครั้ง"})
}

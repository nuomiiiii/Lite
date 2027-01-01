package public

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/dbcore"
	conf "github.com/nuomiiiii/lite/pkg/config"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMjpegConcurrentOpenTypeFaceDrawingIsRaceFree(t *testing.T) {
	parsed, err := opentype.Parse(goregular.TTF)
	if err != nil {
		t.Fatalf("parse goregular font: %v", err)
	}
	sharedFace, err := opentype.NewFace(parsed, &opentype.FaceOptions{
		Size:    fontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		t.Fatalf("create opentype face: %v", err)
	}
	defer sharedFace.Close()

	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			img := image.NewRGBA(image.Rect(0, 0, 400, 120))
			for j := 0; j < 20; j++ {
				label := fmt.Sprintf("node-%d-%d", id, j)
				drawString(img, label, 10, 30, color.Black, sharedFace)
				drawCenteredString(img, "Lite Monitor "+label, 200, 60, color.Black, sharedFace)
				drawProgressBar(img, 10, 80, progressBarW, progressBarH, float64((id*7+j)%100), sharedFace)
			}
		}(i)
	}
	wg.Wait()
}

func TestMjpegCacheKeyNormalizationAndTZClamping(t *testing.T) {
	if got := normalizeMjpegLang("zh-CN"); got != "zh" {
		t.Fatalf("normalizeMjpegLang(zh-CN) = %q, want zh", got)
	}
	if got := normalizeMjpegLang("ZH_cn"); got != "zh" {
		t.Fatalf("normalizeMjpegLang(ZH_cn) = %q, want zh", got)
	}
	if got := normalizeMjpegLang("fr-FR"); got != "en" {
		t.Fatalf("normalizeMjpegLang(fr-FR) = %q, want en", got)
	}

	huge := 999999
	tiny := -999
	if got := mjpegCacheKey("de-DE", &huge, "guest"); got != "guest|en|14" {
		t.Fatalf("mjpegCacheKey(de-DE, +999999) = %q, want guest|en|14", got)
	}
	if got := mjpegCacheKey("zh_CN", &tiny, "guest"); got != "guest|zh|-12" {
		t.Fatalf("mjpegCacheKey(zh_CN, -999) = %q, want guest|zh|-12", got)
	}
	if got := mjpegCacheKey("invalid-lang-1", nil, "guest"); got != mjpegCacheKey("invalid-lang-2", nil, "guest") {
		t.Fatalf("unknown lang variants produced distinct cache keys: %q vs %q", got, mjpegCacheKey("invalid-lang-2", nil, "guest"))
	}
}

func TestResolveMjpegAuthScopeFailsClosedOnPrivateSiteDBError(t *testing.T) {
	brokenDB, err := gorm.Open(sqlite.Open("file:mjpeg_broken_scope_test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := brokenDB.DB()
	if err != nil {
		t.Fatal(err)
	}

	conf.SetDb(brokenDB)
	t.Cleanup(func() {
		conf.SetDb(dbcore.GetDBInstance())
	})
	_ = sqlDB.Close()

	scope, allowed := resolveMjpegAuthScope("", "", "")
	if scope != "guest" || allowed {
		t.Fatalf("resolveMjpegAuthScope with broken DB = (%q, %v), want (guest, false)", scope, allowed)
	}
}

func TestMjpegLiveHandlerRejectsUnauthorizedBeforeStreaming(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:mjpeg_private_site_test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conf.SetDb(db)
	t.Cleanup(func() {
		conf.SetDb(dbcore.GetDBInstance())
		_ = sqlDB.Close()
	})
	if err := conf.Set(conf.PrivateSiteKey, true); err != nil {
		t.Fatalf("enable private site: %v", err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/public/mjpeg_live", MjpegLiveHandler)

	req := httptest.NewRequest(http.MethodGet, "/api/public/mjpeg_live", nil)
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, req)

	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized mjpeg status = %d, want %d (body=%q)", resp.Code, http.StatusUnauthorized, resp.Body.String())
	}
	if ct := resp.Header().Get("Content-Type"); strings.Contains(strings.ToLower(ct), "multipart/x-mixed-replace") {
		t.Fatalf("unauthorized mjpeg set streaming Content-Type %q", ct)
	}
	if bytes.Contains(resp.Body.Bytes(), []byte("--frame")) {
		t.Fatalf("unauthorized mjpeg wrote frame bytes to response")
	}
}

package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestGzipJSONMiddleware 验证 JSON 响应在客户端支持 gzip 时压缩、不支持时不压缩，
// 且图片等二进制流不受压缩影响。
func TestGzipJSONMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gzipJSONMiddleware())
	payload := strings.Repeat("{\"Name\":\"Hello World\"},", 200) + "[]"
	r.GET("/json", func(c *gin.Context) { c.Data(200, "application/json; charset=utf-8", []byte("["+payload)) })
	r.GET("/bin", func(c *gin.Context) { c.Data(200, "image/webp", bytes.Repeat([]byte{0x01}, 4096)) })

	req := httptest.NewRequest(http.MethodGet, "/json", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	decompressed, err := io.ReadAll(gr)
	if err != nil {
		t.Fatal(err)
	}
	if string(decompressed) != "["+payload {
		t.Fatal("decompressed JSON does not match original payload")
	}

	// 不声明 gzip 时原样返回。
	req = httptest.NewRequest(http.MethodGet, "/json", nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") == "gzip" || rec.Body.String() != "["+payload {
		t.Fatal("non-gzip client received unexpected encoding")
	}

	// 二进制图片流原样直通。
	req = httptest.NewRequest(http.MethodGet, "/bin", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.Len() != 4096 {
		t.Fatalf("binary response should not be gzipped: enc=%q len=%d", rec.Header().Get("Content-Encoding"), rec.Body.Len())
	}
}

func TestAcceptsGzipQualityParsing(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"deflate, br", false},
		{"gzip", true},
		{"gzip, deflate", true},
		{"gzip;q=0.5", true},
		{"gzip; q=0.8", true},
		{"gzip;q=1.0", true},
		{"gzip;q=0", false},
		{"gzip; q=0.0", false},
		{"gzip;q=0.000", false},
		{"gzip;q=abc", false},
		{"gzip;q=0, gzip;q=0.5", true},
	}
	for _, tc := range cases {
		if got := acceptsGzip(tc.header); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

/*
 * @Description: 直链 handler 样式解析工具测试
 * @Author: 安知鱼
 *
 * 聚焦 extractLocalStyleName / isValidStyleName 两个纯函数的边界行为；
 * serveStyledLocal 依赖 gin.Context 与 ImageStyleService，留给上层集成测试覆盖。
 */
package direct_link

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/anzhiyu-c/anheyu-app/internal/infra/storage"
	"github.com/anzhiyu-c/anheyu-app/pkg/constant"
	"github.com/anzhiyu-c/anheyu-app/pkg/domain/model"
	directlinksvc "github.com/anzhiyu-c/anheyu-app/pkg/service/direct_link"
	"github.com/anzhiyu-c/anheyu-app/pkg/service/image_style"
)

type recordingStyleService struct {
	image_style.ImageStyleService
	result *image_style.StyleResult
	err    error
	req    *image_style.StyleRequest
}

func (s *recordingStyleService) Process(_ context.Context, req *image_style.StyleRequest) (*image_style.StyleResult, error) {
	s.req = req
	return s.result, s.err
}

type preparedDirectLinkService struct {
	directlinksvc.Service
	file       *model.File
	filename   string
	policy     *model.StoragePolicy
	speedLimit int64
	prepareErr error
}

func (s *preparedDirectLinkService) PrepareDownload(context.Context, string) (*model.File, string, *model.StoragePolicy, int64, error) {
	return s.file, s.filename, s.policy, s.speedLimit, s.prepareErr
}

type streamingStorageProvider struct {
	storage.IStorageProvider
	body        []byte
	streamCalls int
}

func (p *streamingStorageProvider) Stream(_ context.Context, _ *model.StoragePolicy, _ string, w io.Writer) error {
	p.streamCalls++
	_, err := w.Write(p.body)
	return err
}

func newDirectLinkHandlerForStyleTest(
	styleSvc image_style.ImageStyleService,
	provider storage.IStorageProvider,
) *DirectLinkHandler {
	file := &model.File{
		ID:        42,
		Name:      "a.jpg",
		Size:      8,
		UpdatedAt: time.Unix(1_700_000_000, 0),
		PrimaryEntity: &model.FileStorageEntity{
			Source:   sql.NullString{String: "/a.jpg", Valid: true},
			MimeType: sql.NullString{String: "image/jpeg", Valid: true},
			Etag:     sql.NullString{String: "orig-content-v1", Valid: true},
		},
	}
	policy := &model.StoragePolicy{ID: 7, Type: constant.PolicyTypeLocal}
	h := NewDirectLinkHandler(
		&preparedDirectLinkService{file: file, filename: file.Name, policy: policy},
		map[constant.StoragePolicyType]storage.IStorageProvider{constant.PolicyTypeLocal: provider},
	)
	h.SetImageStyleService(styleSvc)
	return h
}

func TestIsValidStyleName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"空字符串", "", false},
		{"单字符合法", "a", true},
		{"数字开头合法", "9thumb", true},
		{"下划线合法", "foo_bar", true},
		{"连字符合法", "foo-bar", true},
		{"混合合法", "ABC_abc-123", true},
		{"32 位边界合法", "abcdefghijklmnopqrstuvwxyz012345", true}, // 32 chars
		{"超长非法", "abcdefghijklmnopqrstuvwxyz0123456", false},   // 33 chars
		{"空格非法", "foo bar", false},
		{"点号非法", "foo.bar", false},
		{"斜杠非法", "foo/bar", false},
		{"感叹号非法", "!foo", false},
		{"查询字符非法", "foo?bar", false},
		{"中文非法", "缩略图", false},
		{"HTML 注入字符", "<script>", false},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := isValidStyleName(tc.in)
			if got != tc.want {
				t.Fatalf("isValidStyleName(%q) = %v, 期望 %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestExtractLocalStyleName(t *testing.T) {
	tests := []struct {
		name     string
		fullPath string
		filename string
		want     string
	}{
		// 基础命中
		{
			name:     "标准命中",
			fullPath: "/1776843958024851004.jpg!thumbnail",
			filename: "1776843958024851004.jpg",
			want:     "thumbnail",
		},
		{
			name:     "开头无斜杠",
			fullPath: "foo.png!thumbnail",
			filename: "foo.png",
			want:     "thumbnail",
		},
		{
			name:     "样式名含连字符",
			fullPath: "/foo.png!thumb-1",
			filename: "foo.png",
			want:     "thumb-1",
		},
		{
			name:     "样式名含下划线",
			fullPath: "/foo.png!thumb_x",
			filename: "foo.png",
			want:     "thumb_x",
		},

		// 无样式（回退原图）
		{
			name:     "路径无感叹号",
			fullPath: "/foo.jpg",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "filename 不匹配前缀",
			fullPath: "/other.jpg!thumb",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "空路径",
			fullPath: "",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "空 filename",
			fullPath: "/foo.jpg!thumb",
			filename: "",
			want:     "",
		},

		// 样式名非法 → 视为无样式，交由调用方降级
		{
			name:     "样式名含空格非法",
			fullPath: "/foo.jpg!thumb x",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "样式名含 HTML 非法",
			fullPath: "/foo.jpg!<script>",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "样式名以斜杠包含 (路径遍历)",
			fullPath: "/foo.jpg!../etc/passwd",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "样式名空 (仅尾感叹号)",
			fullPath: "/foo.jpg!",
			filename: "foo.jpg",
			want:     "",
		},
		{
			name:     "样式名超长",
			fullPath: "/foo.jpg!abcdefghijklmnopqrstuvwxyz0123456", // 33 chars
			filename: "foo.jpg",
			want:     "",
		},

		// filename 本身含感叹号（罕见但允许）
		{
			name:     "filename 含感叹号无样式",
			fullPath: "/foo!bar.jpg",
			filename: "foo!bar.jpg",
			want:     "",
		},
		{
			name:     "filename 含感叹号加样式",
			fullPath: "/foo!bar.jpg!thumbnail",
			filename: "foo!bar.jpg",
			want:     "thumbnail",
		},

		// 连续感叹号 → 第一个 `!` 后面的部分会被判为非法（因包含 `!`）
		{
			name:     "连续感叹号非法",
			fullPath: "/foo.jpg!!thumbnail",
			filename: "foo.jpg",
			want:     "",
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := extractLocalStyleName(tc.fullPath, tc.filename)
			if got != tc.want {
				t.Fatalf("extractLocalStyleName(%q, %q) = %q, 期望 %q",
					tc.fullPath, tc.filename, got, tc.want)
			}
		})
	}
}

func TestHandleDirectDownload_NoStyleUsesImageStyleService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styledBody := []byte("COMPRESSED")
	styleSvc := &recordingStyleService{
		result: &image_style.StyleResult{
			ContentType:  "image/jpeg",
			Reader:       io.NopCloser(bytes.NewReader(styledBody)),
			Size:         int64(len(styledBody)),
			StyleHash:    "style-source-v1",
			LastModified: time.Unix(1_700_000_000, 0),
		},
	}
	provider := &streamingStorageProvider{body: []byte("ORIGINAL")}
	h := newDirectLinkHandlerForStyleTest(styleSvc, provider)
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

	req := httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), styledBody) {
		t.Fatalf("无样式直链应返回压缩结果，实际 %q", rec.Body.Bytes())
	}
	if styleSvc.req == nil {
		t.Fatal("无样式直链必须调用 ImageStyleService")
	}
	if styleSvc.req.StyleName != "" {
		t.Fatalf("无样式直链传入的 StyleName 应为空，实际 %q", styleSvc.req.StyleName)
	}
	if provider.streamCalls != 0 {
		t.Fatalf("压缩成功时不应读取原图流，实际 %d 次", provider.streamCalls)
	}
}

func TestHandleDirectDownload_IfNoneMatchPreservesValidators(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{
		result: &image_style.StyleResult{
			ContentType:  "image/jpeg",
			Reader:       io.NopCloser(bytes.NewReader([]byte("COMPRESSED"))),
			StyleHash:    "style-source-v1",
			LastModified: time.Unix(1_700_000_000, 0),
		},
	}
	h := newDirectLinkHandlerForStyleTest(styleSvc, &streamingStorageProvider{})
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

	req := httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	req.Header.Set("If-None-Match", `"style-source-v1"`)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotModified {
		t.Fatalf("期望 304，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("ETag"); got != `"style-source-v1"` {
		t.Fatalf("304 ETag 期望 \"style-source-v1\"，实际 %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=604800" {
		t.Fatalf("304 Cache-Control 期望 public, max-age=604800，实际 %q", got)
	}
	if got := rec.Header().Get("Last-Modified"); got == "" {
		t.Fatal("304 Last-Modified 不应为空")
	}
}

func TestHandleDirectDownload_AutoCompressFailureFallsBackToOriginal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{err: image_style.ErrStyleProcessFailed}
	originalBody := []byte("ORIGINAL")
	provider := &streamingStorageProvider{body: originalBody}
	h := newDirectLinkHandlerForStyleTest(styleSvc, provider)
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

	// 即使 URL 带内容版本，样式处理临时失败的回退响应也不能被缓存。
	req := httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg?v=orig-content-v1", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望回退原图并返回 200，实际 %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), originalBody) {
		t.Fatalf("处理失败应回退原图，实际 %q", rec.Body.Bytes())
	}
	if provider.streamCalls != 1 {
		t.Fatalf("处理失败应读取一次原图流，实际 %d 次", provider.streamCalls)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("样式处理失败回退原图 Cache-Control 期望 no-store，实际 %q", got)
	}
	if got := rec.Header().Get("Pragma"); got != "" {
		t.Fatalf("样式处理失败回退原图不应保留 Pragma 头，实际 %q", got)
	}
	if got := rec.Header().Get("Expires"); got != "" {
		t.Fatalf("样式处理失败回退原图不应保留 Expires 头，实际 %q", got)
	}
}

func TestHandleDirectDownload_OriginalStreamOverridesNoCacheHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
	provider := &streamingStorageProvider{body: []byte("ORIGINAL")}
	h := newDirectLinkHandlerForStyleTest(styleSvc, provider)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		// 模拟 NoCacheMiddleware 为非 /api/public/ 路由写入的默认头
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate, private, max-age=0")
		c.Header("Pragma", "no-cache")
		c.Header("Expires", "0")
		c.Next()
	})
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

	req := httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("无版本号原图直链 Cache-Control 期望 no-cache，实际 %q", got)
	}
	if got := rec.Header().Get("Pragma"); got != "" {
		t.Fatalf("原图直链不应保留 Pragma 头，实际 %q", got)
	}
	if got := rec.Header().Get("Expires"); got != "" {
		t.Fatalf("原图直链不应保留 Expires 头，实际 %q", got)
	}
	if provider.streamCalls != 1 {
		t.Fatalf("样式不适用时应回退读取原图流一次，实际 %d 次", provider.streamCalls)
	}
}

func TestHandleDirectDownload_OriginalStreamConditionalRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
	provider := &streamingStorageProvider{body: []byte("ORIGINAL")}
	h := newDirectLinkHandlerForStyleTest(styleSvc, provider)
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

	// 首次请求应带 ETag / Last-Modified 并成功返回原图
	req := httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求期望 200，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("ETag"); got != `"orig-content-v1"` {
		t.Fatalf("ETag 期望 \"orig-content-v1\"，实际 %q", got)
	}
	if got := rec.Header().Get("Last-Modified"); got != "Tue, 14 Nov 2023 22:13:20 GMT" {
		t.Fatalf("Last-Modified 不符，实际 %q", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), []byte("ORIGINAL")) {
		t.Fatalf("首次请求响应体不符，实际 %q", rec.Body.Bytes())
	}

	// If-None-Match 命中 ETag（含弱标签/列表）应返回 304 且不读取文件流
	for _, header := range []string{`"orig-content-v1"`, `W/"orig-content-v1"`, `"other", "orig-content-v1"`, `*`} {
		req = httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
		req.Header.Set("If-None-Match", header)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match=%q 期望 304，实际 %d", header, rec.Code)
		}
		if rec.Header().Get("ETag") != `"orig-content-v1"` {
			t.Fatalf("304 响应 ETag 缺失，实际 %q", rec.Header().Get("ETag"))
		}
	}
	if provider.streamCalls != 1 {
		t.Fatalf("ETag 命中时不应再读取原图流，累计读取 %d 次", provider.streamCalls)
	}

	// If-None-Match 不匹配时应忽略 If-Modified-Since 并返回 200
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	req.Header.Set("If-None-Match", `"stale"`)
	req.Header.Set("If-Modified-Since", "Tue, 14 Nov 2023 22:13:20 GMT")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ETag 不匹配期望 200，实际 %d", rec.Code)
	}

	// If-Modified-Since 不早于 Last-Modified 时返回 304
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	req.Header.Set("If-Modified-Since", "Tue, 14 Nov 2023 22:13:20 GMT")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-Modified-Since 命中期望 304，实际 %d", rec.Code)
	}
	// If-Modified-Since 早于 Last-Modified 时返回 200
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	req.Header.Set("If-Modified-Since", "Tue, 14 Nov 2023 22:13:19 GMT")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("If-Modified-Since 过期期望 200，实际 %d", rec.Code)
	}

	// 非法 If-Modified-Since 忽略校验，返回 200
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/a.jpg", nil)
	req.Header.Set("If-Modified-Since", "not-a-date")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("非法 If-Modified-Since 期望 200，实际 %d", rec.Code)
	}
}

func TestLocalFileETag(t *testing.T) {
	updatedAt := time.Unix(1_700_000_000, 0)
	withHash := &model.File{
		ID:        7,
		Size:      123,
		UpdatedAt: updatedAt,
		PrimaryEntity: &model.FileStorageEntity{
			Etag: sql.NullString{String: "W/\"content-hash\"", Valid: true},
		},
	}
	if got := localFileETag(withHash); got != `"content-hash"` {
		t.Fatalf("应优先使用存储实体 ETag 并移除弱标签前缀，实际 %q", got)
	}

	fallback := &model.File{ID: 7, Size: 123, UpdatedAt: updatedAt}
	if got := localFileETag(fallback); got == "" || got[0] != '"' || got[len(got)-1] != '"' {
		t.Fatalf("缺少实体 ETag 时应生成带引号的回退 ETag，实际 %q", got)
	}
	firstETag := localFileETag(fallback)
	secondETag := localFileETag(fallback)
	if firstETag != secondETag {
		t.Fatal("回退 ETag 应保持稳定")
	}
}

func newDirectLinkHandlerForFileTest(
	file *model.File,
	styleSvc image_style.ImageStyleService,
	provider storage.IStorageProvider,
) (*DirectLinkHandler, *preparedDirectLinkService) {
	policy := &model.StoragePolicy{ID: 7, Type: constant.PolicyTypeLocal}
	svc := &preparedDirectLinkService{file: file, filename: file.Name, policy: policy}
	h := NewDirectLinkHandler(
		svc,
		map[constant.StoragePolicyType]storage.IStorageProvider{constant.PolicyTypeLocal: provider},
	)
	h.SetImageStyleService(styleSvc)
	return h, svc
}

func TestHandleDirectDownload_ContentVersionCacheControl(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name      string
		filename  string
		url       string
		wantCache string
		wantETag  string
	}{
		{
			name:      "有效内容版本",
			filename:  "a.jpg",
			url:       "/api/f/public/a.jpg?v=content-100",
			wantCache: "public, max-age=604800",
			wantETag:  `"content-100"`,
		},
		{
			name:      "文件名版本",
			filename:  "logo.png",
			url:       "/api/f/public/logo.png?v=logo",
			wantCache: "no-cache",
			wantETag:  `"content-100"`,
		},
		{
			name:      "旧内容版本",
			filename:  "logo.png",
			url:       "/api/f/public/logo.png?v=old-hash",
			wantCache: "no-cache",
			wantETag:  `"content-100"`,
		},
		{
			name:      "无版本参数",
			filename:  "logo.png",
			url:       "/api/f/public/logo.png",
			wantCache: "no-cache",
			wantETag:  `"content-100"`,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
			provider := &streamingStorageProvider{body: []byte("ORIGINAL")}
			h, _ := newDirectLinkHandlerForFileTest(&model.File{
				ID:        42,
				Name:      tc.filename,
				Size:      8,
				UpdatedAt: time.Unix(1_700_000_000, 0),
				PrimaryEntity: &model.FileStorageEntity{
					ID:       100,
					Source:   sql.NullString{String: "/" + tc.filename, Valid: true},
					MimeType: sql.NullString{String: "image/jpeg", Valid: true},
					Etag:     sql.NullString{String: "content-100", Valid: true},
				},
			}, styleSvc, provider)
			router := gin.New()
			router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("Cache-Control 期望 %q，实际 %q", tc.wantCache, got)
			}
			if got := rec.Header().Get("ETag"); got != tc.wantETag {
				t.Fatalf("ETag 期望 %q，实际 %q", tc.wantETag, got)
			}
		})
	}
}

func TestHandleDirectDownload_SameNameReplacementWithFilenameVersionReloads(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
	provider := &streamingStorageProvider{body: []byte("ORIGINAL-V1")}
	file := &model.File{
		ID:        42,
		Name:      "logo.png",
		Size:      11,
		UpdatedAt: time.Unix(1_700_000_000, 0),
		PrimaryEntity: &model.FileStorageEntity{
			ID:       100,
			Source:   sql.NullString{String: "/logo.png", Valid: true},
			MimeType: sql.NullString{String: "image/png", Valid: true},
			Etag:     sql.NullString{String: "content-100", Valid: true},
		},
	}
	h, svc := newDirectLinkHandlerForFileTest(file, styleSvc, provider)
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)
	const filenameVersionURL = "/api/f/public/logo.png?v=logo"

	req := httptest.NewRequest(http.MethodGet, filenameVersionURL, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求期望 200，实际 %d", rec.Code)
	}
	oldETag := rec.Header().Get("ETag")
	if oldETag != `"content-100"` {
		t.Fatalf("首次响应 ETag 不符，实际 %q", oldETag)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("文件名版本首次请求 Cache-Control 期望 no-cache，实际 %q", got)
	}

	// 同址替换图片：文件名与 ?v=logo URL 均保持不变，但物理实体与 ETag 已更新。
	provider.body = []byte("NEW-CONTENT-V2")
	svc.file = &model.File{
		ID:        42,
		Name:      "logo.png",
		Size:      int64(len(provider.body)),
		UpdatedAt: time.Unix(1_700_000_100, 0),
		PrimaryEntity: &model.FileStorageEntity{
			ID:       101,
			Source:   sql.NullString{String: "/logo.png", Valid: true},
			MimeType: sql.NullString{String: "image/png", Valid: true},
			Etag:     sql.NullString{String: "content-200", Valid: true},
		},
	}

	req = httptest.NewRequest(http.MethodGet, filenameVersionURL, nil)
	req.Header.Set("If-None-Match", oldETag)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("沿用 ?v=logo 并携带旧 ETag 期望 200 并返回新内容，实际 %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), provider.body) {
		t.Fatalf("同名替换后应返回新内容，实际 %q", rec.Body.Bytes())
	}
	if got := rec.Header().Get("ETag"); got != `"content-200"` {
		t.Fatalf("同名替换后 ETag 应更新为 \"content-200\"，实际 %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("同名替换后沿用 ?v=logo Cache-Control 期望 no-cache，实际 %q", got)
	}
	if provider.streamCalls != 2 {
		t.Fatalf("同名替换后应重新读取原图流，实际累计 %d 次", provider.streamCalls)
	}

	// 替换后仍携带旧内容版本号，也不能命中长缓存，应重验并返回新内容。
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/logo.png?v=content-100", nil)
	req.Header.Set("If-None-Match", oldETag)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("旧内容版本在替换后请求期望 200，实际 %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), provider.body) {
		t.Fatalf("旧内容版本在替换后应返回新内容，实际 %q", rec.Body.Bytes())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("旧内容版本在替换后 Cache-Control 期望 no-cache，实际 %q", got)
	}
	if provider.streamCalls != 3 {
		t.Fatalf("旧内容版本在替换后应重新读取原图流，实际累计 %d 次", provider.streamCalls)
	}

	// 与新内容匹配的版本号可以长缓存。
	req = httptest.NewRequest(http.MethodGet, "/api/f/public/logo.png?v=content-200", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("替换后有效内容版本请求期望 200，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=604800" {
		t.Fatalf("替换后有效内容版本 Cache-Control 期望 public, max-age=604800，实际 %q", got)
	}
}

func TestHandleDirectDownload_NonImageAttachmentUsesNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte("%PDF-1.4")
	for _, url := range []string{"/api/f/public/doc.pdf", "/api/f/public/doc.pdf?v=1"} {
		t.Run(url, func(t *testing.T) {
			styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
			provider := &streamingStorageProvider{body: body}
			h, _ := newDirectLinkHandlerForFileTest(&model.File{
				ID:        43,
				Name:      "doc.pdf",
				Size:      int64(len(body)),
				UpdatedAt: time.Unix(1_700_000_000, 0),
				PrimaryEntity: &model.FileStorageEntity{
					ID:       200,
					Source:   sql.NullString{String: "/doc.pdf", Valid: true},
					MimeType: sql.NullString{String: "application/pdf", Valid: true},
					Etag:     sql.NullString{String: "pdf-v1", Valid: true},
				},
			}, styleSvc, provider)
			router := gin.New()
			router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d", rec.Code)
			}
			if !bytes.Equal(rec.Body.Bytes(), body) {
				t.Fatalf("附件响应体不符，实际 %q", rec.Body.Bytes())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("普通附件 Cache-Control 期望 no-store，实际 %q", got)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
				t.Fatalf("普通附件 Content-Type 期望 application/pdf，实际 %q", got)
			}
		})
	}
}

func TestHandleDirectDownload_OldETagAfterSameURLReplacementReturnsNewContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	styleSvc := &recordingStyleService{err: image_style.ErrStyleNotApplicable}
	provider := &streamingStorageProvider{body: []byte("ORIGINAL-V1")}
	file := &model.File{
		ID:        42,
		Name:      "a.jpg",
		Size:      11,
		UpdatedAt: time.Unix(1_700_000_000, 0),
		PrimaryEntity: &model.FileStorageEntity{
			ID:       100,
			Source:   sql.NullString{String: "/a.jpg", Valid: true},
			MimeType: sql.NullString{String: "image/jpeg", Valid: true},
			Etag:     sql.NullString{String: "orig-content-v1", Valid: true},
		},
	}
	h, svc := newDirectLinkHandlerForFileTest(file, styleSvc, provider)
	router := gin.New()
	router.GET("/api/f/:publicID/*filename", h.HandleDirectDownload)
	const url = "/api/f/public/a.jpg"

	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求期望 200，实际 %d", rec.Code)
	}
	oldETag := rec.Header().Get("ETag")
	if oldETag != `"orig-content-v1"` {
		t.Fatalf("首次响应 ETag 不符，实际 %q", oldETag)
	}

	// 同址替换文件内容：直链 URL 不变，但物理实体与 ETag 已更新。
	provider.body = []byte("NEW-CONTENT-V2")
	svc.file = &model.File{
		ID:        42,
		Name:      "a.jpg",
		Size:      int64(len(provider.body)),
		UpdatedAt: time.Unix(1_700_000_100, 0),
		PrimaryEntity: &model.FileStorageEntity{
			ID:       101,
			Source:   sql.NullString{String: "/a.jpg", Valid: true},
			MimeType: sql.NullString{String: "image/jpeg", Valid: true},
			Etag:     sql.NullString{String: "orig-content-v2", Valid: true},
		},
	}

	req = httptest.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("If-None-Match", oldETag)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("携带旧 ETag 请求期望 200 并返回新内容，实际 %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), provider.body) {
		t.Fatalf("同址替换后应返回新内容，实际 %q", rec.Body.Bytes())
	}
	if got := rec.Header().Get("ETag"); got != `"orig-content-v2"` {
		t.Fatalf("同址替换后 ETag 应更新为 \"orig-content-v2\"，实际 %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("无版本号原图 Cache-Control 期望 no-cache，实际 %q", got)
	}
	if provider.streamCalls != 2 {
		t.Fatalf("同址替换后应重新读取原图流，实际累计 %d 次", provider.streamCalls)
	}
}

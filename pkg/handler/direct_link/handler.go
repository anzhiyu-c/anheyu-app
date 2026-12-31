package direct_link

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/anzhiyu-c/anheyu-app/internal/infra/storage"
	"github.com/anzhiyu-c/anheyu-app/internal/pkg/auth"
	"github.com/anzhiyu-c/anheyu-app/internal/pkg/utils"
	"github.com/anzhiyu-c/anheyu-app/pkg/constant"
	"github.com/anzhiyu-c/anheyu-app/pkg/domain/model"
	"github.com/anzhiyu-c/anheyu-app/pkg/idgen"
	"github.com/anzhiyu-c/anheyu-app/pkg/response"
	"github.com/anzhiyu-c/anheyu-app/pkg/service/direct_link"
	"github.com/anzhiyu-c/anheyu-app/pkg/service/image_style"
)

// getContentTypeFromFilename 根据文件名推断正确的 Content-Type
// 如果数据库中的 MimeType 为空或无效，使用此函数来推断
func getContentTypeFromFilename(filename string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))

	// MIME 类型映射表
	mimeTypes := map[string]string{
		// 图片
		"svg":  "image/svg+xml",
		"png":  "image/png",
		"jpg":  "image/jpeg",
		"jpeg": "image/jpeg",
		"gif":  "image/gif",
		"webp": "image/webp",
		"bmp":  "image/bmp",
		"ico":  "image/x-icon",
		"avif": "image/avif",
		// 其他常见类型
		"pdf":  "application/pdf",
		"json": "application/json",
		"xml":  "application/xml",
		"txt":  "text/plain",
		"html": "text/html",
		"css":  "text/css",
		"js":   "application/javascript",
	}

	if mimeType, ok := mimeTypes[ext]; ok {
		return mimeType
	}

	// 默认返回 application/octet-stream
	return "application/octet-stream"
}

// DirectLinkHandler 负责处理直链相关的HTTP请求。
type DirectLinkHandler struct {
	//修正 #1: 将这里的字段类型从 *direct_link.Service (结构体指针)
	// 修改为 direct_link.Service (接口)。
	svc              direct_link.Service
	storageProviders map[constant.StoragePolicyType]storage.IStorageProvider
	// styleSvc 可选；非 nil 时，本地策略的 HandleDirectDownload 会把图片请求交给
	// ImageStyleService 判断命名样式、动态参数、默认样式或自动压缩。
	// 未注入或样式不适用时，走原有流式下载逻辑（不影响云存储 302 路径）。
	styleSvc image_style.ImageStyleService
}

// NewDirectLinkHandler 是 DirectLinkHandler 的构造函数。
func NewDirectLinkHandler(
	svc direct_link.Service,
	providers map[constant.StoragePolicyType]storage.IStorageProvider,
) *DirectLinkHandler {
	return &DirectLinkHandler{
		svc:              svc,
		storageProviders: providers,
	}
}

// SetImageStyleService 注入图片样式服务（可选）。
// 注入后，本地策略的图片直链（包括无样式后缀请求）会委托给
// ImageStyleService 判定并走缓存 + 处理流程；不适用时回退原图。
func (h *DirectLinkHandler) SetImageStyleService(svc image_style.ImageStyleService) {
	h.styleSvc = svc
}

// CreateDirectLinksRequest 定义了创建多个直链的请求体。
type CreateDirectLinksRequest struct {
	FileIDs []string `json:"file_ids" binding:"required,min=1"`
}

// DirectLinkResponseItem 定义了响应体中数组元素的结构
type DirectLinkResponseItem struct {
	Link    string `json:"link"`
	FileURL string `json:"file_url"`
}

// GetOrCreateDirectLinks 获取或创建文件直链
// @Summary      获取或创建文件直链
// @Description  为一个或多个文件生成公开的直接下载链接
// @Tags         直链管理
// @Security     BearerAuth
// @Accept       json
// @Produce      json
// @Param        body  body  CreateDirectLinksRequest  true  "文件ID列表"
// @Success      200  {object}  response.Response{data=[]DirectLinkResponseItem}  "获取成功"
// @Failure      400  {object}  response.Response  "请求参数无效"
// @Failure      500  {object}  response.Response  "获取失败"
// @Router       /direct-links [post]
func (h *DirectLinkHandler) GetOrCreateDirectLinks(c *gin.Context) {
	var req CreateDirectLinksRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, http.StatusBadRequest, "无效的请求参数")
		return
	}

	claimsValue, _ := c.Get(auth.ClaimsKey)
	claims := claimsValue.(*auth.CustomClaims)

	userGroupID, _, _ := idgen.DecodePublicID(claims.UserGroupID)

	dbFileIDs := make([]uint, 0, len(req.FileIDs))
	publicToDBIDMap := make(map[string]uint)
	for _, pid := range req.FileIDs {
		dbID, entityType, err := idgen.DecodePublicID(pid)
		if err == nil && entityType == idgen.EntityTypeFile {
			dbFileIDs = append(dbFileIDs, dbID)
			publicToDBIDMap[pid] = dbID
		}
	}

	if len(dbFileIDs) == 0 {
		response.Fail(c, http.StatusBadRequest, "未提供任何有效的文件ID")
		return
	}

	resultsMap, err := h.svc.GetOrCreateDirectLinks(c.Request.Context(), userGroupID, dbFileIDs)
	if err != nil {
		response.Fail(c, http.StatusInternalServerError, err.Error())
		return
	}

	finalResult := make([]DirectLinkResponseItem, 0, len(resultsMap))
	for _, publicID := range req.FileIDs {
		dbID := publicToDBIDMap[publicID]
		if result, ok := resultsMap[dbID]; ok {
			finalResult = append(finalResult, DirectLinkResponseItem{
				Link:    result.URL,
				FileURL: result.VirtualURI,
			})
		}
	}

	response.Success(c, finalResult, "直链获取成功")
}

// HandleDirectDownload 处理公开的直链下载请求。
// @Summary      直链下载
// @Description  通过直链ID下载文件（无需认证）
// @Tags         直链管理
// @Produce      octet-stream
// @Param        publicID  path  string  true   "直链公共ID"
// @Param        filename  path  string  false  "文件名（可选）"
// @Success      200  {file}    file  "文件内容"
// @Success      302  {string}  string  "重定向到云存储下载链接"
// @Failure      404  {object}  response.Response  "直链未找到"
// @Failure      500  {object}  response.Response  "下载失败"
// @Router       /f/{publicID}/{filename} [get]
func (h *DirectLinkHandler) HandleDirectDownload(c *gin.Context) {
	publicID := c.Param("publicID")

	file, filename, policy, speedLimit, err := h.svc.PrepareDownload(c.Request.Context(), publicID)
	if err != nil {
		response.Fail(c, http.StatusNotFound, err.Error())
		return
	}

	provider, ok := h.storageProviders[policy.Type]
	if !ok {
		log.Printf("错误：找不到类型为 '%s' 的存储提供者", policy.Type)
		response.Fail(c, http.StatusInternalServerError, "存储提供者不可用")
		return
	}

	if policy.Type == constant.PolicyTypeLocal {
		// 本地存储：先判断是否为图片样式请求。
		// 路径形如 `/filename!styleName` 时走命名样式；
		// 无样式时也交给 ImageStyleService 判定默认样式/自动压缩是否适用。
		styleFallbackFailed := false
		if h.styleSvc != nil {
			styleName := extractLocalStyleName(c.Param("filename"), filename)
			handled, failed := h.serveStyledLocal(c, file, policy, filename, styleName)
			if handled {
				return
			}
			styleFallbackFailed = failed
		}

		h.serveOriginalLocal(c, file, policy, provider, filename, speedLimit, styleFallbackFailed)
	} else {
		// 云存储：重定向到直接下载链接
		// 获取请求中的查询参数（用于图片处理，如 ?imageMogr2/format/avif）
		queryParams := c.Request.URL.RawQuery

		// 提取URL路径中的样式分隔符（如果有）
		// URL格式：/api/f/:publicID/filename 或 /api/f/:publicID/filename/StyleName
		fullPath := c.Param("filename") // 可能包含 /filename 或 /filename/StyleName
		styleSeparator := h.extractStyleSeparatorFromPath(fullPath, filename, policy)

		// 如果从路径中提取到样式分隔符，需要拼接到queryParams中
		if styleSeparator != "" {
			log.Printf("[直链下载] 从URL路径中提取到样式分隔符: %s", styleSeparator)
			// 将样式分隔符作为路径参数传递（不是查询参数）
			// 对于腾讯云COS和阿里云OSS，样式分隔符应该追加到URL路径末尾
			if queryParams != "" {
				queryParams = styleSeparator + "?" + queryParams
			} else {
				queryParams = styleSeparator
			}
		}

		options := storage.DownloadURLOptions{
			ExpiresIn:   3600,
			QueryParams: queryParams,
		}
		downloadURL, err := provider.GetDownloadURL(c.Request.Context(), policy, file.PrimaryEntity.Source.String, options)
		if err != nil {
			log.Printf("获取云存储下载链接失败 [FileID: %d]: %v", file.ID, err)
			response.Fail(c, http.StatusInternalServerError, "获取下载链接失败")
			return
		}

		log.Printf("[直链下载] 重定向到云存储URL: %s", downloadURL)
		// 302重定向到云存储的直接下载链接
		c.Redirect(http.StatusFound, downloadURL)
	}
}

// serveOriginalLocal 流式返回本地原文件，支持条件缓存校验（ETag / If-Modified-Since）。
//
// 缓存策略按响应类型与 URL 是否带当前内容的版本标识分级：
//   - 普通附件（非 image/*）与样式处理临时失败时的回退：no-store；
//   - ?v=... 与当前文件 ETag 一致的原图：public, max-age=604800；
//   - 无版本参数，或版本号无法确认随内容变化（文件名、旧版本等）的原图：
//     no-cache，每次复用前通过 ETag / Last-Modified 重验。
func (h *DirectLinkHandler) serveOriginalLocal(
	c *gin.Context,
	file *model.File,
	policy *model.StoragePolicy,
	provider storage.IStorageProvider,
	filename string,
	speedLimit int64,
	styleFallbackFailed bool,
) {
	// 确定 Content-Type：优先使用数据库中的 MimeType，如果为空或无效则根据文件扩展名推断
	contentType := file.PrimaryEntity.MimeType.String
	if contentType == "" || contentType == "text/plain" {
		// 如果 MimeType 为空或是 text/plain，根据文件扩展名推断
		contentType = getContentTypeFromFilename(filename)
	}

	cacheControl := "no-store"
	if !styleFallbackFailed && strings.HasPrefix(strings.ToLower(contentType), "image/") {
		if hasMatchingContentVersion(c, file) {
			// 版本号与当前文件内容标识一致，可确认内容变化会换 URL，安全长缓存。
			cacheControl = "public, max-age=604800"
		} else {
			// 无版本号或版本号无法确认内容版本的原图可能同址替换，缓存但强制重验。
			cacheControl = "no-cache"
		}
	}
	// 清除全局防缓存中间件留下的 Pragma / Expires，避免干扰上面按场景设置的 Cache-Control。
	c.Header("Cache-Control", cacheControl)
	c.Writer.Header().Del("Pragma")
	c.Writer.Header().Del("Expires")

	// 条件请求校验：ETag 优先于 If-Modified-Since，命中时直接 304 避免重复传输原图。
	etag := localFileETag(file)
	c.Header("ETag", etag)
	lastModified := file.UpdatedAt
	if !lastModified.IsZero() {
		c.Header("Last-Modified", lastModified.UTC().Format(http.TimeFormat))
	}
	if image_style.MatchesIfNoneMatch(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}
	if c.GetHeader("If-None-Match") == "" && isNotModifiedSince(c.GetHeader("If-Modified-Since"), lastModified) {
		c.Status(http.StatusNotModified)
		return
	}

	encodedFileName := url.QueryEscape(filename)
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", encodedFileName))

	c.Header("Content-Type", contentType)
	c.Header("Content-Length", fmt.Sprintf("%d", file.Size))

	throttledWriter := utils.NewThrottledWriter(c.Writer, speedLimit, c.Request.Context())

	err := provider.Stream(c.Request.Context(), policy, file.PrimaryEntity.Source.String, throttledWriter)
	if err != nil {
		log.Printf("下载文件 [FileID: %d] 时流式传输失败: %v", file.ID, err)
	}
}

// hasMatchingContentVersion 判断直链 URL 的 ?v=... 是否是当前文件的内容版本。
// 仅当版本号与当前文件的 ETag 规范化后完全一致时，才能确认它随内容变化、
// 且对应当前内容，允许长缓存；文件名主名（如 ?v=logo）、旧版本号等无法确认
// 内容唯一性，必须继续使用 no-cache 并通过 ETag / Last-Modified 重验。
func hasMatchingContentVersion(c *gin.Context, file *model.File) bool {
	version := normalizeVersionToken(c.Query("v"))
	if version == "" || file == nil {
		return false
	}
	current := normalizeVersionToken(localFileETag(file))
	return current != "" && version == current
}

// normalizeVersionToken 去掉版本标识两端空白、弱标签前缀与包裹引号，
// 使 ?v=content-hash 能与 ETag "content-hash" / W/"content-hash" 对齐。
func normalizeVersionToken(raw string) string {
	token := strings.TrimSpace(raw)
	token = strings.TrimPrefix(token, "W/")
	token = strings.Trim(token, `"`)
	return strings.TrimSpace(token)
}

// localFileETag 返回本地原图直链的 ETag；优先使用存储实体记录的内容哈希，
// 取不到时退化为文件 ID/物理实体 ID/大小/更新时间的组合值。
func localFileETag(file *model.File) string {
	if file.PrimaryEntity != nil && file.PrimaryEntity.Etag.Valid {
		if tag := strings.TrimSpace(file.PrimaryEntity.Etag.String); tag != "" {
			tag = strings.TrimPrefix(tag, "W/")
			tag = strings.Trim(tag, `"`)
			if tag != "" {
				return `"` + tag + `"`
			}
		}
	}
	entityID := uint64(0)
	if file.PrimaryEntityID.Valid {
		entityID = file.PrimaryEntityID.Uint64
	} else if file.PrimaryEntity != nil {
		entityID = uint64(file.PrimaryEntity.ID)
	}
	updated := int64(0)
	if !file.UpdatedAt.IsZero() {
		updated = file.UpdatedAt.UnixNano()
	}
	return fmt.Sprintf(`"%x-%x-%x-%x"`, file.ID, entityID, file.Size, updated)
}

// isNotModifiedSince 判断 If-Modified-Since 是否命中（HTTP-date 精度为秒）。
func isNotModifiedSince(headerValue string, lastModified time.Time) bool {
	if headerValue == "" || lastModified.IsZero() {
		return false
	}
	since, err := http.ParseTime(headerValue)
	if err != nil {
		return false
	}
	return !lastModified.Truncate(time.Second).After(since)
}

// extractLocalStyleName 从路径中分离出本地策略适用的命名样式。
//
// 入参 fullPath 形如 "/1776843958024851004.jpg!thumbnail"；
// filename 为 PrepareDownload 拿到的纯文件名 "1776843958024851004.jpg"。
// 本地策略仅识别 "!styleName" 一种形式（与 Plan B Phase 1 Task 1.13 的
// ResolveUploadURLSuffix 默认分隔符保持一致）。
//
// 返回值：
//   - 命中时返回 styleName（不含 "!"）
//   - 路径不含 "!" 或 "!" 之前不是文件名 / styleName 非法字符 → ""（调用方按"无样式"处理）
//
// 样式名字符集与长度必须与 Phase 4 admin validator 的正则 `^[a-zA-Z0-9_-]{1,32}$`
// 保持一致，避免非法字符进入 Matcher 产生日志噪音。
func extractLocalStyleName(fullPath, filename string) string {
	fullPath = strings.TrimPrefix(fullPath, "/")
	if fullPath == "" || filename == "" {
		return ""
	}
	if !strings.HasPrefix(fullPath, filename+"!") {
		return ""
	}
	style := strings.TrimPrefix(fullPath, filename+"!")
	if !isValidStyleName(style) {
		return ""
	}
	return style
}

// isValidStyleName 对应 `^[a-zA-Z0-9_-]{1,32}$`。
// 抽成独立函数一是便于单测覆盖，二是未来若有其它位置复用（如动态参数解析）可直接调用。
func isValidStyleName(s string) bool {
	if l := len(s); l == 0 || l > 32 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// serveStyledLocal 为本地存储策略的图片样式请求提供服务。
// handled 为 true 表示已写出响应；handled 为 false 表示需要回退到原图流式输出
// （如 styleSvc 未注入、样式不适用、处理失败等）。
// styleFailed 为 true 表示样式处理临时失败（ErrStyleProcessFailed 或未知错误），
// 调用方必须对这类回退响应使用 no-store，避免临时失败结果被长期缓存。
func (h *DirectLinkHandler) serveStyledLocal(
	c *gin.Context,
	file *model.File,
	policy *model.StoragePolicy,
	filename string,
	styleName string,
) (handled bool, styleFailed bool) {
	if h.styleSvc == nil {
		return false, false
	}

	req := &image_style.StyleRequest{
		Policy:      policy,
		File:        file,
		Filename:    filename,
		StyleName:   styleName,
		DynamicOpts: c.Request.URL.Query(),
	}

	result, err := h.styleSvc.Process(c.Request.Context(), req)
	if err != nil {
		// 样式不适用或处理失败：回退到原图流式下载，而不是直接失败。
		// ErrStyleNotFound 语义上样式名不存在，按 Plan 规范也应该回落，而非 404。
		if errors.Is(err, image_style.ErrStyleNotApplicable) ||
			errors.Is(err, image_style.ErrStyleNotFound) {
			log.Printf("[直链下载] 样式 %s 无法应用到 file=%d，回退原图: %v", styleName, file.ID, err)
			return false, false
		}
		if errors.Is(err, image_style.ErrStyleProcessFailed) {
			log.Printf("[直链下载] 样式 %s 处理失败 file=%d，临时回退原图: %v", styleName, file.ID, err)
			return false, true
		}
		log.Printf("[直链下载] 样式处理未知错误 file=%d style=%s，临时回退原图: %v", file.ID, styleName, err)
		return false, true
	}
	defer result.Reader.Close()

	etag := `"` + result.StyleHash + `"`
	c.Header("Content-Type", result.ContentType)
	c.Header("ETag", etag)
	// 样式产物是幂等的（由原图版本 + style_hash 决定），缓存 7 天与 /api/image 接口保持一致。
	c.Header("Cache-Control", "public, max-age=604800")
	c.Writer.Header().Del("Pragma")
	c.Writer.Header().Del("Expires")
	if !result.LastModified.IsZero() {
		c.Header("Last-Modified", result.LastModified.UTC().Format(http.TimeFormat))
	}
	if result.Size > 0 {
		c.Header("Content-Length", fmt.Sprintf("%d", result.Size))
	}

	// If-None-Match 命中 → 304
	if image_style.MatchesIfNoneMatch(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return true, false
	}

	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, result.Reader); err != nil {
		log.Printf("[直链下载] 写响应失败 file=%d style=%s: %v", file.ID, styleName, err)
	}
	return true, false
}

// extractStyleSeparatorFromPath 从URL路径中提取样式分隔符
// 支持多种分隔符格式：
// - /ArticleImage  =>  /ArticleImage
// - !ArticleImage  =>  !ArticleImage
// - ?ArticleImage  =>  ?ArticleImage
// - |ArticleImage  =>  |ArticleImage
// - -ArticleImage  =>  -ArticleImage
func (h *DirectLinkHandler) extractStyleSeparatorFromPath(fullPath, filename string, policy *model.StoragePolicy) string {
	// 移除开头的斜杠
	fullPath = strings.TrimPrefix(fullPath, "/")

	// 如果路径就是文件名本身，说明没有样式分隔符
	if fullPath == filename {
		return ""
	}

	// 检查是否是支持样式分隔符的存储类型
	if policy.Type != constant.PolicyTypeTencentCOS && policy.Type != constant.PolicyTypeAliOSS && policy.Type != constant.PolicyTypeQiniu {
		return ""
	}

	// 检查路径是否以文件名开头
	if !strings.HasPrefix(fullPath, filename) {
		return ""
	}

	// 提取文件名后面的部分作为样式分隔符
	styleSeparator := strings.TrimPrefix(fullPath, filename)

	// 支持的分隔符字符
	validSeparatorChars := []string{"/", "!", "?", "|", "-"}

	// 检查样式分隔符是否以有效字符开头
	if styleSeparator != "" {
		for _, validChar := range validSeparatorChars {
			if strings.HasPrefix(styleSeparator, validChar) {
				log.Printf("[直链下载] 从路径中提取到样式分隔符: %s (fullPath=%s, filename=%s)", styleSeparator, fullPath, filename)
				return styleSeparator
			}
		}
		log.Printf("[直链下载] 警告：检测到无效的样式分隔符格式: %s", styleSeparator)
	}

	return ""
}

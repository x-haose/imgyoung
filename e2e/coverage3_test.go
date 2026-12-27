//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	neturl "net/url"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/x-haose/imgyoung/api"
)

// uploadWithRepeatedTags 发起带重复同名 tags 字段的表单上传,覆盖数组型 multipart 字段契约。
// @param inst 运行中的服务实例
// @param token 上传 Token 明文
// @param filename 文件名
// @param payload 图片字节
// @param tags 多个 tags 字段值
// @param extra 额外单值表单字段
// @return 已解码图片短 ID
func uploadWithRepeatedTags(t *testing.T, inst *instance, token, filename string, payload []byte,
	tags []string, extra map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, tag := range tags {
		if err := w.WriteField("tags", tag); err != nil {
			t.Fatalf("写 tags 表单字段: %v", err)
		}
	}
	for k, v := range extra {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("写表单字段 %s: %v", k, err)
		}
	}
	fw, err := w.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("创建文件字段: %v", err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatalf("写文件内容: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭 multipart: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, inst.baseURL+"/api/upload", &buf)
	if err != nil {
		t.Fatalf("构造上传请求: %v", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := newClient(t).Do(req)
	if err != nil {
		t.Fatalf("发送上传请求: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("带标签上传状态码 = %d, 期望 200; body=%s", resp.StatusCode, raw)
	}
	var out struct {
		ID string `json:"id"` // 图片短 ID
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析上传响应: %v; body=%s", err, raw)
	}
	return out.ID
}

// TestOpenAPIDocumentAndHealthcheckCLI 覆盖内嵌 OpenAPI 文档端点、单段 /o/ 对象键契约校验与 -healthcheck 探活退出码。
func TestOpenAPIDocumentAndHealthcheckCLI(t *testing.T) {
	t.Parallel()
	env := s3Setup(t, nil)
	inst, cred := env.inst, env.cred

	resp, err := newClient(t).Get(inst.baseURL + "/api/openapi.yaml")
	if err != nil {
		t.Fatalf("请求 OpenAPI 文档: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(raw, api.OpenAPI) {
		t.Fatalf("GET /api/openapi.yaml 状态码 = %d 字节长度 = %d, 期望 200 且与内嵌文档一致", resp.StatusCode, len(raw))
	}

	// 单段对象键 /o/{user_id}/{key} 走契约校验器核对 GET 与 HEAD。
	payload := pngBytes(t)
	if _, err := newS3Client(t, cred).PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(cred.Bucket),
		Key:    aws.String("root-single.png"),
		Body:   bytes.NewReader(payload),
	}); err != nil {
		t.Fatalf("S3 上传单段对象键失败: %v", err)
	}
	singlePath := objectPath(inst, cred, "root-single.png")
	if got := fetchBytes(t, inst, singlePath); !bytes.Equal(got, payload) {
		t.Fatal("单段 /o/ 路径取回字节不一致")
	}
	headReq, err := http.NewRequest(http.MethodHead, inst.baseURL+singlePath, nil)
	if err != nil {
		t.Fatalf("构造 HEAD 请求: %v", err)
	}
	headResp, err := newClient(t).Do(headReq)
	if err != nil {
		t.Fatalf("发送 HEAD 请求: %v", err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD %s 状态码 = %d, 期望 200", singlePath, headResp.StatusCode)
	}

	// -healthcheck 命中存活实例退出码为 0,指向无人监听的环回端口退出码非 0。
	u, err := neturl.Parse(inst.baseURL)
	if err != nil {
		t.Fatalf("解析实例地址: %v", err)
	}
	okCmd := exec.Command(binPath, "-healthcheck")
	okCmd.Env = serverEnv(inst.dataDir, u.Host)
	if out, err := okCmd.CombinedOutput(); err != nil {
		t.Fatalf("存活实例 -healthcheck 失败: %v\n%s", err, out)
	}
	failCmd := exec.Command(binPath, "-healthcheck")
	failCmd.Env = serverEnv(inst.dataDir, "127.0.0.1:1")
	if err := failCmd.Run(); err == nil {
		t.Fatal("不可达端口 -healthcheck 期望返回非零退出码,实际成功退出")
	}
}

// TestAdminTokenRotateDeleteAndURLUpload 覆盖 Token 轮转、失效记录删除守卫与后台会话 URL 转存端点。
func TestAdminTokenRotateDeleteAndURLUpload(t *testing.T) {
	t.Parallel()
	inst := startInstance(t, nil)
	admin, csrf := adminSession(t, inst)
	oldID, oldPlain := issueToken(t, inst, admin, csrf, "ci-bot")

	tokenURL := fmt.Sprintf("%s/api/admin/tokens/%d", inst.baseURL, oldID)

	// 仍有效的 Token 直接删除返回 409。
	delActive := adminReq(t, admin, csrf, http.MethodDelete, tokenURL, "")
	_ = delActive.Body.Close()
	if delActive.StatusCode != http.StatusConflict {
		t.Fatalf("删除有效 Token 状态码 = %d, 期望 409", delActive.StatusCode)
	}

	// 轮转签发同名新 Token 并作废旧 Token;旧记录已失效可直接删除。
	rotResp := adminReq(t, admin, csrf, http.MethodPost, tokenURL+"/rotate", "")
	rotRaw, _ := io.ReadAll(rotResp.Body)
	_ = rotResp.Body.Close()
	var rotated struct {
		ID    int64  `json:"id"`    // 新 Token 记录主键
		Name  string `json:"name"`  // 用途名
		Token string `json:"token"` // 新明文
	}
	if rotResp.StatusCode != http.StatusOK || json.Unmarshal(rotRaw, &rotated) != nil ||
		rotated.Name != "ci-bot" || !strings.HasPrefix(rotated.Token, "imgy_") {
		t.Fatalf("轮转 Token 响应异常: %d %s", rotResp.StatusCode, rotRaw)
	}
	oldUp := upload(t, inst, oldPlain, "old.png", pngBytes(t), nil, nil)
	_ = oldUp.Body.Close()
	if oldUp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("轮转后旧 Token 上传状态码 = %d, 期望 401", oldUp.StatusCode)
	}
	newUp := upload(t, inst, rotated.Token, "new.png", pngBytes(t), nil, nil)
	_ = newUp.Body.Close()
	if newUp.StatusCode != http.StatusOK {
		t.Fatalf("轮转后新 Token 上传状态码 = %d, 期望 200", newUp.StatusCode)
	}
	delOld := adminReq(t, admin, csrf, http.MethodDelete, tokenURL, "")
	_ = delOld.Body.Close()
	if delOld.StatusCode != http.StatusNoContent {
		t.Fatalf("删除已轮转作废的旧 Token 状态码 = %d, 期望 204", delOld.StatusCode)
	}

	// 后台会话 URL 转存端点:SSRF 环回地址拒绝 400;命中同一用户幂等键直接返回已有结果。
	ssrfResp := adminReq(t, admin, csrf, http.MethodPost, inst.baseURL+"/api/admin/upload/url",
		`{"url":"http://127.0.0.1:1/a.png","tags":["panel"]}`)
	_ = ssrfResp.Body.Close()
	if ssrfResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("后台 URL 转存环回地址状态码 = %d, 期望 400", ssrfResp.StatusCode)
	}
	idemKey := "admin-url-idem"
	firstID, _ := mustUpload(t, inst, pngBytes(t), nil, map[string]string{"Idempotency-Key": idemKey})
	idemReq, err := http.NewRequest(http.MethodPost, inst.baseURL+"/api/admin/upload/url",
		strings.NewReader(`{"url":"http://127.0.0.1:1/a.png"}`))
	if err != nil {
		t.Fatalf("构造后台幂等 URL 转存请求: %v", err)
	}
	idemReq.Header.Set("Content-Type", "application/json")
	idemReq.Header.Set("X-CSRF-Token", csrf)
	idemReq.Header.Set("Idempotency-Key", idemKey)
	idemResp, err := admin.Do(idemReq)
	if err != nil {
		t.Fatalf("发送后台幂等 URL 转存请求: %v", err)
	}
	idemRaw, _ := io.ReadAll(idemResp.Body)
	_ = idemResp.Body.Close()
	var idemOut struct {
		ID string `json:"id"` // 命中的图片短 ID
	}
	if idemResp.StatusCode != http.StatusOK || json.Unmarshal(idemRaw, &idemOut) != nil || idemOut.ID != firstID {
		t.Fatalf("后台 URL 转存幂等命中异常: %d %s, 期望 id=%s", idemResp.StatusCode, idemRaw, firstID)
	}
}

// TestAdminUserUpdateResetPasswordAndRefererCRUD 覆盖用户全量更新、重置密码使会话失效及防盗链规则查询与删除。
func TestAdminUserUpdateResetPasswordAndRefererCRUD(t *testing.T) {
	t.Parallel()
	inst := startInstance(t, nil)
	admin, csrf := adminSession(t, inst)
	daveID := createUser(t, inst, admin, csrf, "dave", "dave-secret-1", 0)
	daveClient, daveCSRF := loginSession(t, inst, "dave", "dave-secret-1")

	// 更新用户配额与默认有效期,并校验内置管理员不可被降权或禁用。
	upd := adminReq(t, admin, csrf, http.MethodPut, inst.baseURL+"/api/admin/users/"+daveID,
		`{"name":"dave-renamed","role":"user","quota_bytes":1048576,"default_ttl_hours":24,"disabled":false}`)
	_ = upd.Body.Close()
	if upd.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT /api/admin/users/{id} 状态码 = %d, 期望 204", upd.StatusCode)
	}
	protect := adminReq(t, admin, csrf, http.MethodPut, inst.baseURL+"/api/admin/users/default",
		`{"name":"admin","role":"user","quota_bytes":0,"default_ttl_hours":null,"disabled":true}`)
	_ = protect.Body.Close()
	if protect.StatusCode != http.StatusForbidden {
		t.Fatalf("降权内置管理员状态码 = %d, 期望 403", protect.StatusCode)
	}

	// 重置用户密码后该用户的在途会话立即失效,新密码可登录。
	rst := adminReq(t, admin, csrf, http.MethodPost, inst.baseURL+"/api/admin/users/"+daveID+"/password",
		`{"password":"dave-new-pass-2"}`)
	_ = rst.Body.Close()
	if rst.StatusCode != http.StatusNoContent {
		t.Fatalf("重置用户密码状态码 = %d, 期望 204", rst.StatusCode)
	}
	meAfter := adminReq(t, daveClient, daveCSRF, http.MethodGet, inst.baseURL+"/api/admin/me", "")
	_ = meAfter.Body.Close()
	if meAfter.StatusCode != http.StatusUnauthorized {
		t.Fatalf("重置密码后旧会话 GET /me 状态码 = %d, 期望 401", meAfter.StatusCode)
	}
	if code := postLogin(t, newClient(t), inst.baseURL, "dave-renamed", "dave-new-pass-2"); code != http.StatusOK {
		t.Fatalf("改名与重置密码后登录状态码 = %d, 期望 200", code)
	}

	// 防盗链白名单新增 → 查询 → 删除闭环,删除后外部 Referer 恢复放行。
	addResp := adminReq(t, admin, csrf, http.MethodPost, inst.baseURL+"/api/admin/referer-whitelist",
		`{"pattern":"allowed.example.com"}`)
	addRaw, _ := io.ReadAll(addResp.Body)
	_ = addResp.Body.Close()
	var rule struct {
		ID      int64  `json:"id"`      // 规则主键
		Pattern string `json:"pattern"` // 域名规则
	}
	if addResp.StatusCode != http.StatusCreated || json.Unmarshal(addRaw, &rule) != nil {
		t.Fatalf("新增防盗链规则失败: %d %s", addResp.StatusCode, addRaw)
	}
	listResp := adminReq(t, admin, csrf, http.MethodGet, inst.baseURL+"/api/admin/referer-whitelist", "")
	listRaw, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || !strings.Contains(string(listRaw), `"allowed.example.com"`) {
		t.Fatalf("防盗链列表异常: %d %s", listResp.StatusCode, listRaw)
	}
	_, imgURL := mustUpload(t, inst, pngBytes(t), nil, nil)
	blocked := fetch(t, inst, imgURL, "https://other.example.org/page")
	_ = blocked.Body.Close()
	if blocked.StatusCode != http.StatusForbidden {
		t.Fatalf("删除规则前外部 Referer 状态码 = %d, 期望 403", blocked.StatusCode)
	}
	delResp := adminReq(t, admin, csrf, http.MethodDelete,
		fmt.Sprintf("%s/api/admin/referer-whitelist/%d", inst.baseURL, rule.ID), "")
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("删除防盗链规则状态码 = %d, 期望 204", delResp.StatusCode)
	}
	allowed := fetch(t, inst, imgURL, "https://other.example.org/page")
	_ = allowed.Body.Close()
	if allowed.StatusCode != http.StatusOK {
		t.Fatalf("清空防盗链规则后外部 Referer 状态码 = %d, 期望 200", allowed.StatusCode)
	}
}

// TestUploadTagsFiltersSortBatchPatchAndDelete 覆盖上传挂标签、多用户标签视野、列表筛选排序与通配符转义、
// 批量属性修改与批量删除。
func TestUploadTagsFiltersSortBatchPatchAndDelete(t *testing.T) {
	t.Parallel()
	inst := startInstance(t, map[string]any{"cleanup_sweep_seconds": 3600})
	admin, adminCSRF := adminSession(t, inst)
	bobID := createUser(t, inst, admin, adminCSRF, "bob", "bob-secret-1", 0)
	bob, bobCSRF := loginSession(t, inst, "bob", "bob-secret-1")
	_, bobToken := issueToken(t, inst, bob, bobCSRF, "bob-cli")

	// 上传直接挂多个 tags(含首尾空白与重复),并创建带 tags 的导入任务。
	smallID := uploadWithRepeatedTags(t, inst, inst.token, "a_100%.png", pngBytes(t),
		[]string{" release ", "v06", "release"}, nil)
	bigID := uploadWithRepeatedTags(t, inst, bobToken, "ab100x.jpg", procJPEG(320, 240, 0),
		[]string{"bob-only"}, map[string]string{"private": "true"})
	expiredID, expiredURL := mustUpload(t, inst, pngBytes(t), map[string]string{"ttl": "1"}, nil)
	waitUntil(t, 10*time.Second, "短有效期测试图到期", func() bool {
		r := fetch(t, inst, expiredURL, "")
		_ = r.Body.Close()
		return r.StatusCode == http.StatusNotFound
	})

	imp := importAPI{t: t, inst: inst, client: admin, csrf: adminCSRF}
	impJob := imp.create(`{"mode":"images","urls":["http://127.0.0.1:1/x.png"],"tags":["batch-imp"]}`)
	impStatus, impRaw := imp.call(http.MethodGet, "/"+impJob.ID, "")
	if impStatus != http.StatusOK || !strings.Contains(string(impRaw), `"batch-imp"`) {
		t.Fatalf("导入任务详情未保留 tags: %d %s", impStatus, impRaw)
	}

	// 管理员标签清单默认聚合全站,也可按 user_id 过滤;普通用户带 user_id 仍只见本人标签。
	allTagsResp := adminReq(t, admin, adminCSRF, http.MethodGet, inst.baseURL+"/api/admin/tags", "")
	allTagsRaw, _ := io.ReadAll(allTagsResp.Body)
	_ = allTagsResp.Body.Close()
	if allTagsResp.StatusCode != http.StatusOK || !strings.Contains(string(allTagsRaw), `"release"`) ||
		!strings.Contains(string(allTagsRaw), `"bob-only"`) {
		t.Fatalf("管理员全站标签清单异常: %d %s", allTagsResp.StatusCode, allTagsRaw)
	}
	bobScopedResp := adminReq(t, admin, adminCSRF, http.MethodGet,
		inst.baseURL+"/api/admin/tags?user_id="+neturl.QueryEscape(bobID), "")
	bobScopedRaw, _ := io.ReadAll(bobScopedResp.Body)
	_ = bobScopedResp.Body.Close()
	if bobScopedResp.StatusCode != http.StatusOK || strings.Contains(string(bobScopedRaw), `"release"`) ||
		!strings.Contains(string(bobScopedRaw), `"bob-only"`) {
		t.Fatalf("管理员按 user_id 筛选标签异常: %d %s", bobScopedResp.StatusCode, bobScopedRaw)
	}
	bobSelfResp := adminReq(t, bob, bobCSRF, http.MethodGet, inst.baseURL+"/api/admin/tags?user_id=default", "")
	bobSelfRaw, _ := io.ReadAll(bobSelfResp.Body)
	_ = bobSelfResp.Body.Close()
	if bobSelfResp.StatusCode != http.StatusOK || strings.Contains(string(bobSelfRaw), `"release"`) {
		t.Fatalf("普通用户跨 user_id 查询标签泄露他人标签: %d %s", bobSelfResp.StatusCode, bobSelfRaw)
	}

	// 图片列表:search 转义 _ 与 %,private 过滤,以及 sort=size 降序。
	searchResp := adminReq(t, admin, adminCSRF, http.MethodGet,
		inst.baseURL+"/api/admin/images?search="+neturl.QueryEscape("a_100%"), "")
	var searchList struct {
		Items []struct {
			ID string `json:"id"` // 图片短 ID
		} `json:"items"` // 当前页列表
		Total int64 `json:"total"` // 命中总数
	}
	if err := json.NewDecoder(searchResp.Body).Decode(&searchList); err != nil {
		t.Fatalf("解析搜索列表失败: %v", err)
	}
	_ = searchResp.Body.Close()
	if searchList.Total != 1 || searchList.Items[0].ID != smallID {
		t.Fatalf("含 _ 与 %% 的字面搜索结果异常: %+v, 期望仅命中 %s", searchList, smallID)
	}

	privSortResp := adminReq(t, admin, adminCSRF, http.MethodGet,
		inst.baseURL+"/api/admin/images?private=true&sort=size", "")
	var privList struct {
		Items []struct {
			ID string `json:"id"` // 图片短 ID
		} `json:"items"` // 当前页列表
		Total int64 `json:"total"` // 命中总数
	}
	if err := json.NewDecoder(privSortResp.Body).Decode(&privList); err != nil {
		t.Fatalf("解析私有图排序列表失败: %v", err)
	}
	_ = privSortResp.Body.Close()
	if privList.Total != 1 || privList.Items[0].ID != bigID {
		t.Fatalf("private=true&sort=size 结果异常: %+v, 期望仅命中 %s", privList, bigID)
	}

	// batch-patch:普通用户携带 cleanup_exempt 整单 403;管理员批量更新逐张容错。
	forbidResp := adminReq(t, bob, bobCSRF, http.MethodPost, inst.baseURL+"/api/admin/images/batch-patch",
		fmt.Sprintf(`{"ids":[%q],"cleanup_exempt":true}`, bigID))
	_ = forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户 batch-patch 携带 cleanup_exempt 状态码 = %d, 期望 403", forbidResp.StatusCode)
	}
	patchBody := fmt.Sprintf(`{"ids":[%q,%q,"missing-id"],"ttl_hours":24,"private":true,"cleanup_exempt":true}`,
		smallID, expiredID)
	patchResp := adminReq(t, admin, adminCSRF, http.MethodPost, inst.baseURL+"/api/admin/images/batch-patch", patchBody)
	patchRaw, _ := io.ReadAll(patchResp.Body)
	_ = patchResp.Body.Close()
	var patchOut struct {
		Updated int `json:"updated"` // 成功修改数
		Failed  []struct {
			ID   string `json:"id"`   // 失败图片 ID
			Code string `json:"code"` // 错误码
		} `json:"failed"` // 失败明细
	}
	if patchResp.StatusCode != http.StatusOK || json.Unmarshal(patchRaw, &patchOut) != nil ||
		patchOut.Updated != 1 || len(patchOut.Failed) != 2 {
		t.Fatalf("batch-patch 响应异常: %d %s", patchResp.StatusCode, patchRaw)
	}
	gotDetail := getImage(t, inst, admin, adminCSRF, smallID)
	if !gotDetail.CleanupExempt || gotDetail.TTLSeconds == nil || *gotDetail.TTLSeconds != 86400 {
		t.Fatalf("batch-patch 后图片详情未生效: %+v", gotDetail)
	}

	// batch-delete:逐张删除并核对标签清单自动收敛。
	delBody := fmt.Sprintf(`{"ids":[%q,%q,"missing-id"]}`, smallID, bigID)
	delResp := adminReq(t, admin, adminCSRF, http.MethodPost, inst.baseURL+"/api/admin/images/batch-delete", delBody)
	delRaw, _ := io.ReadAll(delResp.Body)
	_ = delResp.Body.Close()
	var delOut struct {
		Deleted int `json:"deleted"` // 成功删除数
		Failed  []struct {
			ID   string `json:"id"`   // 失败图片 ID
			Code string `json:"code"` // 错误码
		} `json:"failed"` // 失败明细
	}
	if delResp.StatusCode != http.StatusOK || json.Unmarshal(delRaw, &delOut) != nil ||
		delOut.Deleted != 2 || len(delOut.Failed) != 1 || delOut.Failed[0].ID != "missing-id" {
		t.Fatalf("batch-delete 响应异常: %d %s", delResp.StatusCode, delRaw)
	}
	afterTagsResp := adminReq(t, admin, adminCSRF, http.MethodGet, inst.baseURL+"/api/admin/tags", "")
	var afterTags struct {
		Items []struct {
			Name string `json:"name"` // 标签名
		} `json:"items"` // 在用标签
	}
	if err := json.NewDecoder(afterTagsResp.Body).Decode(&afterTags); err != nil {
		t.Fatalf("解析删除后标签清单失败: %v", err)
	}
	_ = afterTagsResp.Body.Close()
	if !reflect.DeepEqual(len(afterTags.Items), 0) {
		t.Fatalf("全部带标签图片删除后在用标签应为空,得 %+v", afterTags.Items)
	}
}

// TestVariantETagTracksQualityConfig 衍生图编码质量热更新后 ETag 随之变化,携带旧 If-None-Match 不误回 304。
func TestVariantETagTracksQualityConfig(t *testing.T) {
	t.Parallel()
	inst := startInstance(t, map[string]any{
		"process_widths":       []int{320},
		"process_formats":      []string{"webp"},
		"process_quality_webp": 82,
	})
	_, url := mustUpload(t, inst, procJPEG(640, 480, 0), nil, nil)

	r1, _ := procGet(t, inst, url+"?w=320&format=webp", nil)
	etag1 := r1.Header.Get("ETag")
	if r1.StatusCode != http.StatusOK || etag1 == "" {
		t.Fatalf("首次获取衍生图状态码 = %d ETag = %q", r1.StatusCode, etag1)
	}

	configure(t, inst, map[string]any{"process_quality_webp": 55})
	r2, _ := procGet(t, inst, url+"?w=320&format=webp", map[string]string{"If-None-Match": etag1})
	etag2 := r2.Header.Get("ETag")
	if r2.StatusCode != http.StatusOK || etag2 == "" || etag2 == etag1 {
		t.Fatalf("调整编码质量后应回 200 新 ETag: status=%d etag1=%q etag2=%q", r2.StatusCode, etag1, etag2)
	}

	r3, _ := procGet(t, inst, url+"?w=320&format=webp", map[string]string{"If-None-Match": etag2})
	if r3.StatusCode != http.StatusNotModified {
		t.Fatalf("新 ETag 命中状态码 = %d, 期望 304", r3.StatusCode)
	}
}

package router_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/x-haose/imgyoung/internal/core/testenv"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
)

// multipartWithTags 构造携带 file 与多组字段的 multipart 请求体。
func multipartWithTags(t *testing.T, filename string, payload []byte, fields map[string]string,
	tagValues []string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("写入字段 %s: %v", k, err)
		}
	}
	for _, tv := range tagValues {
		if err := w.WriteField("tags", tv); err != nil {
			t.Fatalf("写入 tags 字段: %v", err)
		}
	}
	fw, err := w.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("创建 file 段: %v", err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatalf("写入 file 内容: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭 multipart: %v", err)
	}
	return &buf, w.FormDataContentType()
}

// postMultipartUpload 向数据面或后台上传端点发送 multipart 请求并返回状态码与响应字节。
func postMultipartUpload(t *testing.T, client *http.Client, url, authToken, csrf, contentType string,
	body io.Reader) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		t.Fatalf("构造请求: %v", err)
	}
	req.Header.Set("Content-Type", contentType)
	if authToken != "" {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("发送请求: %v", err)
	}
	defer closeBody(t, resp)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应: %v", err)
	}
	return resp.StatusCode, raw
}

// fetchAdminJSON 以会话客户端请求管理接口并返回状态码与响应原文。
func fetchAdminJSON(t *testing.T, client *http.Client, csrf, method, url, body string) (int, []byte) {
	t.Helper()
	resp := adminReq(t, client, csrf, method, url, body)
	defer closeBody(t, resp)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应 %s %s: %v", method, url, err)
	}
	return resp.StatusCode, raw
}

// sizedPNG 生成指定尺寸与像素图案的 PNG,使压缩后字节大小可区分。
func sizedPNG(t *testing.T, side int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, side, side))
	for y := 0; y < side; y++ {
		for x := 0; x < side; x++ {
			m.Set(x, y, color.RGBA{R: uint8((x*37 + y*13) % 251), G: uint8((x ^ y) % 253), B: uint8(y % 241), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatalf("编码 PNG: %v", err)
	}
	return buf.Bytes()
}

// TestUploadMultipartWithTags 验证数据面与后台表单上传携带 tags 的归一去重、校验与防洪上限。
func TestUploadMultipartWithTags(t *testing.T) {
	ts := newTestServer(t, nil)
	admin, csrf := adminSession(t, ts)

	// 重复标签达到 25 段但去重后仅 2 个合法标签,允许通过。
	dups := make([]string, 25)
	for i := range dups {
		if i%2 == 0 {
			dups[i] = " cover "
		} else {
			dups[i] = "featured"
		}
	}
	body, ct := multipartWithTags(t, "a.png", pngBytes(t), nil, dups)
	code, raw := postMultipartUpload(t, ts.Client(), ts.URL+"/api/upload", testToken, "", ct, body)
	if code != http.StatusOK {
		t.Fatalf("数据面表单上传带标签状态码 = %d, body=%s", code, raw)
	}
	var up struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &up); err != nil {
		t.Fatalf("解析上传响应: %v", err)
	}
	dCode, dRaw := fetchAdminJSON(t, admin, csrf, http.MethodGet, ts.URL+"/api/admin/images/"+up.ID, "")
	var detail struct {
		Tags []string `json:"tags"`
	}
	if dCode != http.StatusOK || json.Unmarshal(dRaw, &detail) != nil {
		t.Fatalf("读取详情: %d %s", dCode, dRaw)
	}
	if !reflect.DeepEqual(detail.Tags, []string{"cover", "featured"}) {
		t.Fatalf("上传落库标签 = %v, 期望 [cover featured]", detail.Tags)
	}

	// 后台会话表单上传同样支持 tags。
	sBody, sCT := multipartWithTags(t, "b.png", pngBytes(t), nil, []string{"dashboard"})
	sCode, sRaw := postMultipartUpload(t, admin, ts.URL+"/api/admin/upload", "", csrf, sCT, sBody)
	if sCode != http.StatusOK {
		t.Fatalf("后台表单上传带标签状态码 = %d, body=%s", sCode, sRaw)
	}

	// 非法标签名 -> 400 tag_invalid;去重后 >20 个 -> 400 tag_too_many;超过 128 段防洪上限 -> 400 tag_too_many。
	badBody, badCT := multipartWithTags(t, "c.png", pngBytes(t), nil, []string{"   "})
	bCode, bRaw := postMultipartUpload(t, ts.Client(), ts.URL+"/api/upload", testToken, "", badCT, badBody)
	if bCode != http.StatusBadRequest || !strings.Contains(string(bRaw), "tag_invalid") {
		t.Fatalf("空白标签响应 = %d %s, 期望 400 tag_invalid", bCode, bRaw)
	}

	twentyOne := make([]string, 21)
	for i := range twentyOne {
		twentyOne[i] = fmt.Sprintf("t-%d", i)
	}
	mBody, mCT := multipartWithTags(t, "d.png", pngBytes(t), nil, twentyOne)
	mCode, mRaw := postMultipartUpload(t, ts.Client(), ts.URL+"/api/upload", testToken, "", mCT, mBody)
	if mCode != http.StatusBadRequest || !strings.Contains(string(mRaw), "tag_too_many") {
		t.Fatalf("21 个标签响应 = %d %s, 期望 400 tag_too_many", mCode, mRaw)
	}

	flood := make([]string, 130)
	for i := range flood {
		flood[i] = "same"
	}
	fBody, fCT := multipartWithTags(t, "e.png", pngBytes(t), nil, flood)
	fCode, fRaw := postMultipartUpload(t, ts.Client(), ts.URL+"/api/upload", testToken, "", fCT, fBody)
	if fCode != http.StatusBadRequest || !strings.Contains(string(fRaw), "tag_too_many") {
		t.Fatalf("防洪超限响应 = %d %s, 期望 400 tag_too_many", fCode, fRaw)
	}
}

// TestImagePatchAndBatchPatch 验证单图原子修改、未知字段拒绝与批量修改接口的权限、逐张容错及逐图审计留痕。
func TestImagePatchAndBatchPatch(t *testing.T) {
	var env testEnv
	ts := newTestServer(t, func(_ *testConfig, e testEnv) {
		env = e
		if err := e.Queries.CreateUser(t.Context(), sqlc.CreateUserParams{
			ID: "u-bob", Name: "bob", Role: "user", PasswordHash: testenv.PasswordHash(t, "bob-pass-123"),
		}); err != nil {
			t.Fatalf("创建普通用户: %v", err)
		}
	})
	admin, adminCSRF := adminSession(t, ts)
	bob, bobCSRF := loginAs(t, ts, "bob", "bob-pass-123")

	uploadFor := func(client *http.Client, csrf, name string) string {
		b, ct := multipartWithTags(t, name, pngBytes(t), nil, nil)
		code, raw := postMultipartUpload(t, client, ts.URL+"/api/admin/upload", "", csrf, ct, b)
		if code != http.StatusOK {
			t.Fatalf("上传 %s 失败: %d %s", name, code, raw)
		}
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("解析上传响应: %v", err)
		}
		return out.ID
	}

	adminImg := uploadFor(admin, adminCSRF, "admin.png")
	bobLive := uploadFor(bob, bobCSRF, "bob-live.png")
	bobExpired := uploadFor(bob, bobCSRF, "bob-expired.png")
	past := sqlc.TimeText(time.Now().Add(-time.Hour))
	if _, err := env.Conn.ExecContext(t.Context(),
		"UPDATE images SET expire_at = ? WHERE id = ?", past, bobExpired); err != nil {
		t.Fatalf("置到期时刻: %v", err)
	}

	// 单图 PATCH:拒绝未知字段;已到期图同时改 ttl_hours 与 tags 时整事务回滚且不写审计。
	uCode, uRaw := fetchAdminJSON(t, admin, adminCSRF, http.MethodPatch,
		ts.URL+"/api/admin/images/"+adminImg, `{"private":true,"unknown":1}`)
	if uCode != http.StatusBadRequest || !strings.Contains(string(uRaw), "image_patch_invalid") {
		t.Fatalf("单图 PATCH 未知字段 = %d %s, 期望 400 image_patch_invalid", uCode, uRaw)
	}
	eCode, _ := fetchAdminJSON(t, bob, bobCSRF, http.MethodPatch,
		ts.URL+"/api/admin/images/"+bobExpired, `{"ttl_hours":2,"tags":["leaked"]}`)
	if eCode != http.StatusConflict {
		t.Fatalf("已到期图改有效期 = %d, 期望 409", eCode)
	}
	_, expDetailRaw := fetchAdminJSON(t, bob, bobCSRF, http.MethodGet, ts.URL+"/api/admin/images/"+bobExpired, "")
	if strings.Contains(string(expDetailRaw), `"leaked"`) {
		t.Fatalf("已到期图 PATCH 失败后标签未回滚: %s", expDetailRaw)
	}

	// 批量 PATCH 校验:未知字段、空 ids、无修改项、普通用户携带 cleanup_exempt。
	for name, tc := range map[string]struct {
		client *http.Client
		csrf   string
		body   string
		status int
		code   string
	}{
		"未知字段": {
			admin, adminCSRF, `{"ids":["` + adminImg + `"],"tags":["x"]}`, http.StatusBadRequest, "invalid_body",
		},
		"空 ids": {
			admin, adminCSRF, `{"ids":[],"private":true}`, http.StatusBadRequest, "batch_ids_invalid",
		},
		"无修改项": {
			admin, adminCSRF, `{"ids":["` + adminImg + `"]}`, http.StatusBadRequest, "image_patch_invalid",
		},
		"ttl 越界": {
			admin, adminCSRF, `{"ids":["` + adminImg + `"],"ttl_hours":-1}`,
			http.StatusBadRequest, "image_patch_invalid",
		},
		"普通用户豁免": {
			bob, bobCSRF, `{"ids":["` + bobLive + `"],"cleanup_exempt":true}`,
			http.StatusForbidden, "cleanup_exempt_admin_only",
		},
	} {
		code, raw := fetchAdminJSON(t, tc.client, tc.csrf, http.MethodPost,
			ts.URL+"/api/admin/images/batch-patch", tc.body)
		if code != tc.status || !strings.Contains(string(raw), tc.code) {
			t.Fatalf("%s: status=%d body=%s, 期望 %d %s", name, code, raw, tc.status, tc.code)
		}
	}

	// 普通用户批量修改 [自己正常图, 自己已到期图, 管理员图, 不存在图]。
	batchBody := fmt.Sprintf(`{"ids":[%q,%q,%q,"no-such-id"],"ttl_hours":3,"private":true}`,
		bobLive, bobExpired, adminImg)
	bCode, bRaw := fetchAdminJSON(t, bob, bobCSRF, http.MethodPost, ts.URL+"/api/admin/images/batch-patch", batchBody)
	if bCode != http.StatusOK {
		t.Fatalf("batch-patch 状态码 = %d, body=%s", bCode, bRaw)
	}
	var res struct {
		Updated int `json:"updated"`
		Failed  []struct {
			ID   string `json:"id"`
			Code string `json:"code"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(bRaw, &res); err != nil {
		t.Fatalf("解析 batch-patch 响应: %v", err)
	}
	if res.Updated != 1 || len(res.Failed) != 3 {
		t.Fatalf("batch-patch 结果 = %+v, 期望 updated=1 failed=3", res)
	}
	gotCodes := map[string]string{}
	for _, f := range res.Failed {
		gotCodes[f.ID] = f.Code
	}
	if gotCodes[bobExpired] != "image_expired" || gotCodes[adminImg] != "image_not_found" ||
		gotCodes["no-such-id"] != "image_not_found" {
		t.Fatalf("batch-patch 失败明细 = %v", gotCodes)
	}

	// 成功修改的图应写入 target=bobLive 的单图审计记录。
	aCode, aRaw := fetchAdminJSON(t, admin, adminCSRF, http.MethodGet,
		ts.URL+"/api/admin/audit?action=image.update&target="+bobLive, "")
	var auditList struct {
		Total int64 `json:"total"`
	}
	if aCode != http.StatusOK || json.Unmarshal(aRaw, &auditList) != nil || auditList.Total != 1 {
		t.Fatalf("单图审计查询 = %d %s, 期望 total=1", aCode, aRaw)
	}
}

// TestImageListFiltersSortAndLikeEscape 验证图片列表 private 过滤、sort 四种排序与 search 通配符字面转义。
func TestImageListFiltersSortAndLikeEscape(t *testing.T) {
	var env testEnv
	ts := newTestServer(t, func(_ *testConfig, e testEnv) { env = e })
	admin, csrf := adminSession(t, ts)

	mustUp := func(fileName string, data []byte, fields map[string]string) string {
		b, ct := multipartWithTags(t, fileName, data, fields, nil)
		code, raw := postMultipartUpload(t, admin, ts.URL+"/api/admin/upload", "", csrf, ct, b)
		if code != http.StatusOK {
			t.Fatalf("上传 %s 失败: %d %s", fileName, code, raw)
		}
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("解析上传响应: %v", err)
		}
		return out.ID
	}

	idUnder := mustUp("IMG_2026.png", sizedPNG(t, 8), map[string]string{"private": "true", "ttl": "7200"})
	idPlain := mustUp("IMGX2026.png", sizedPNG(t, 32), map[string]string{"ttl": "3600"})
	idPct := mustUp("100%_raw.png", sizedPNG(t, 16), nil)
	idSlash := mustUp(`dir\1000_raw.png`, sizedPNG(t, 4), nil)

	// 调整 created_at 与 access_count 使各维度排序顺序严格唯一。
	updates := []struct {
		id      string
		created string
		access  int
	}{
		{idUnder, "2026-10-01 00:00:01", 5},
		{idPlain, "2026-10-01 00:00:02", 20},
		{idPct, "2026-10-01 00:00:03", 1},
		{idSlash, "2026-10-01 00:00:04", 10},
	}
	for _, u := range updates {
		if _, err := env.Conn.ExecContext(t.Context(),
			"UPDATE images SET created_at = ?, access_count = ? WHERE id = ?", u.created, u.access, u.id); err != nil {
			t.Fatalf("预置排序列: %v", err)
		}
	}

	listIDs := func(query string) []string {
		code, raw := fetchAdminJSON(t, admin, csrf, http.MethodGet, ts.URL+"/api/admin/images?"+query, "")
		if code != http.StatusOK {
			t.Fatalf("查询 ?%s 状态码 = %d, body=%s", query, code, raw)
		}
		var out struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("解析列表响应: %v", err)
		}
		if out.Total != len(out.Items) {
			t.Fatalf("?%s total=%d 与 items 长度 %d 不一致", query, out.Total, len(out.Items))
		}
		ids := make([]string, 0, len(out.Items))
		for _, item := range out.Items {
			ids = append(ids, item.ID)
		}
		return ids
	}

	// private 过滤。
	if got := listIDs("private=true"); !reflect.DeepEqual(got, []string{idUnder}) {
		t.Fatalf("private=true = %v, 期望 [%s]", got, idUnder)
	}
	if got := listIDs("private=false"); len(got) != 3 {
		t.Fatalf("private=false 条数 = %d, 期望 3", len(got))
	}

	// LIKE 通配符转义:IMG_2026 不命中 IMGX2026;100% 不命中 1000;反斜杠精确命中。
	if got := listIDs("search=" + neturl.QueryEscape("IMG_2026")); !reflect.DeepEqual(got, []string{idUnder}) {
		t.Fatalf("search=IMG_2026 = %v, 期望仅 [%s]", got, idUnder)
	}
	if got := listIDs("search=" + neturl.QueryEscape("100%")); !reflect.DeepEqual(got, []string{idPct}) {
		t.Fatalf("search=100%% = %v, 期望仅 [%s]", got, idPct)
	}
	if got := listIDs("search=" + neturl.QueryEscape(`\`)); !reflect.DeepEqual(got, []string{idSlash}) {
		t.Fatalf("search=\\ = %v, 期望仅 [%s]", got, idSlash)
	}

	// 四种排序维度。
	if got := listIDs("sort=created_at"); !reflect.DeepEqual(got, []string{idSlash, idPct, idPlain, idUnder}) {
		t.Fatalf("sort=created_at = %v", got)
	}
	if got := listIDs("sort=size"); !reflect.DeepEqual(got, []string{idPlain, idPct, idUnder, idSlash}) {
		t.Fatalf("sort=size = %v", got)
	}
	if got := listIDs("sort=access_count"); !reflect.DeepEqual(got, []string{idPlain, idSlash, idUnder, idPct}) {
		t.Fatalf("sort=access_count = %v", got)
	}
	// expire_at:即将到期优先(1h -> 2h),永久图排在后面并按 created_at DESC。
	if got := listIDs("sort=expire_at"); !reflect.DeepEqual(got, []string{idPlain, idUnder, idSlash, idPct}) {
		t.Fatalf("sort=expire_at = %v", got)
	}

	// 非法 private / sort 查询参数回 400 query_param_invalid。
	for _, bad := range []string{"private=1", "private=maybe", "sort=name"} {
		code, raw := fetchAdminJSON(t, admin, csrf, http.MethodGet, ts.URL+"/api/admin/images?"+bad, "")
		if code != http.StatusBadRequest || !strings.Contains(string(raw), "query_param_invalid") {
			t.Fatalf("非法查询 ?%s = %d %s, 期望 400 query_param_invalid", bad, code, raw)
		}
	}
}

// TestAdminTagsScopeAndExportStream 验证管理员全站/按用户标签聚合视野、元数据流式导出及管理接口未知字段拒绝。
func TestAdminTagsScopeAndExportStream(t *testing.T) {
	var env testEnv
	ts := newTestServer(t, func(_ *testConfig, e testEnv) {
		env = e
		if err := e.Queries.CreateUser(t.Context(), sqlc.CreateUserParams{
			ID: "u-alice", Name: "alice", Role: "user", PasswordHash: testenv.PasswordHash(t, "alice-pass-1"),
		}); err != nil {
			t.Fatalf("建用户 alice: %v", err)
		}
	})
	admin, adminCSRF := adminSession(t, ts)
	alice, aliceCSRF := loginAs(t, ts, "alice", "alice-pass-1")

	upTagged := func(client *http.Client, csrf string, tagNames []string) {
		b, ct := multipartWithTags(t, "t.png", pngBytes(t), nil, tagNames)
		code, raw := postMultipartUpload(t, client, ts.URL+"/api/admin/upload", "", csrf, ct, b)
		if code != http.StatusOK {
			t.Fatalf("上传失败: %d %s", code, raw)
		}
	}
	upTagged(admin, adminCSRF, []string{"shared", "admin-only"})
	upTagged(alice, aliceCSRF, []string{"shared", "alice-only"})
	upTagged(alice, aliceCSRF, nil)

	type tagEntry struct {
		Name       string `json:"name"`
		ImageCount int64  `json:"image_count"`
	}
	getTags := func(client *http.Client, csrf, query string) []tagEntry {
		code, raw := fetchAdminJSON(t, client, csrf, http.MethodGet, ts.URL+"/api/admin/tags"+query, "")
		if code != http.StatusOK {
			t.Fatalf("查询标签 %s = %d %s", query, code, raw)
		}
		var out struct {
			Items []tagEntry `json:"items"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("解析标签列表: %v", err)
		}
		return out.Items
	}

	// 普通用户忽略 user_id,只看到自己的标签。
	wantAlice := []tagEntry{{Name: "alice-only", ImageCount: 1}, {Name: "shared", ImageCount: 1}}
	if got := getTags(alice, aliceCSRF, "?user_id="+sqlc.DefaultUserID); !reflect.DeepEqual(got, wantAlice) {
		t.Fatalf("普通用户带 user_id 标签 = %v, 期望 %v", got, wantAlice)
	}
	// 管理员缺省看全站同名聚合计数,带 user_id 只看指定用户。
	wantAll := []tagEntry{
		{Name: "admin-only", ImageCount: 1},
		{Name: "alice-only", ImageCount: 1},
		{Name: "shared", ImageCount: 2},
	}
	if got := getTags(admin, adminCSRF, ""); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("管理员全站标签 = %v, 期望 %v", got, wantAll)
	}
	if got := getTags(admin, adminCSRF, "?user_id=u-alice"); !reflect.DeepEqual(got, wantAlice) {
		t.Fatalf("管理员按用户查标签 = %v, 期望 %v", got, wantAlice)
	}

	// 流式元数据导出:覆盖六个分区、无标签图片的 tags 为空数组 []、响应头带附件名。
	expResp := adminReq(t, admin, adminCSRF, http.MethodGet, ts.URL+"/api/admin/export", "")
	expRaw, err := io.ReadAll(expResp.Body)
	closeBody(t, expResp)
	if err != nil || expResp.StatusCode != http.StatusOK {
		t.Fatalf("导出失败: status=%d err=%v body=%s", expResp.StatusCode, err, expRaw)
	}
	if cd := expResp.Header.Get("Content-Disposition"); !strings.Contains(cd, "imgyoung-export.json") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if strings.Contains(string(expRaw), `"tags":null`) {
		t.Fatalf("无标签图片的导出 tags 不得为 null: %s", expRaw)
	}
	var bundle struct {
		Users        []json.RawMessage `json:"users"`
		Channels     []json.RawMessage `json:"channels"`
		Tokens       []json.RawMessage `json:"tokens"`
		Images       []json.RawMessage `json:"images"`
		Blobs        []json.RawMessage `json:"blobs"`
		BlobChannels []json.RawMessage `json:"blob_channels"`
	}
	if err := json.Unmarshal(expRaw, &bundle); err != nil {
		t.Fatalf("流式导出 JSON 非法: %v\n%s", err, expRaw)
	}
	if len(bundle.Users) != 2 || len(bundle.Channels) != 1 || len(bundle.Tokens) != 1 ||
		len(bundle.Images) != 3 || len(bundle.Blobs) == 0 || len(bundle.BlobChannels) == 0 {
		t.Fatalf("流式导出各分区条数异常: users=%d channels=%d tokens=%d images=%d blobs=%d bc=%d",
			len(bundle.Users), len(bundle.Channels), len(bundle.Tokens),
			len(bundle.Images), len(bundle.Blobs), len(bundle.BlobChannels))
	}

	// 各管理写接口未知字段与超大请求体拒绝。
	verifyStrictRequests(t, ts, admin, adminCSRF, env.Conn)
}

// verifyStrictRequests 验证登录、改密、签发 Token、签名链接及运营配置的未知字段与体积限制,以及导出故障 500 信封。
func verifyStrictRequests(t *testing.T, ts *httptest.Server, admin *http.Client, csrf string, conn *sql.DB) {
	t.Helper()
	loginResp, err := ts.Client().Post(ts.URL+"/api/admin/auth/login", "application/json",
		strings.NewReader(`{"name":"admin","password":"x","extra":1}`))
	if err != nil {
		t.Fatalf("发送登录请求: %v", err)
	}
	closeBody(t, loginResp)
	if loginResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("登录未知字段状态码 = %d, 期望 400", loginResp.StatusCode)
	}

	for name, req := range map[string]struct {
		method string
		path   string
		body   string
	}{
		"改密未知字段":      {http.MethodPut, "/api/admin/me/password", `{"old_password":"a","new_password":"b","x":1}`},
		"签发Token未知字段": {http.MethodPost, "/api/admin/tokens", `{"name":"ci","extra":true}`},
		"签名链接未知字段":    {http.MethodPost, "/api/admin/images/any/signed-url", `{"ttl_seconds":60,"extra":1}`},
		"配置请求体超上限":    {http.MethodPut, "/api/admin/config", `{"base_url":"` + strings.Repeat("a", 20<<10) + `"}`},
	} {
		code, _ := fetchAdminJSON(t, admin, csrf, req.method, ts.URL+req.path, req.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s 状态码 = %d, 期望 400", name, code)
		}
	}

	// 数据库故障在导出落响应头之前发生时,必须回标准 500 JSON 错误信封。
	if _, err := conn.ExecContext(t.Context(), "DROP TABLE image_tags"); err != nil {
		t.Fatalf("删除 image_tags 模拟查询故障: %v", err)
	}
	code, raw := fetchAdminJSON(t, admin, csrf, http.MethodGet, ts.URL+"/api/admin/export", "")
	if code != http.StatusInternalServerError || !strings.Contains(string(raw), `"internal"`) {
		t.Fatalf("表损坏后导出响应 = %d %s, 期望 500 internal 信封", code, raw)
	}
}

// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"open123go/internal/config"
)

// TestProfilesUpsertDelete 验证连接配置书签的增 / 查 / 删与持久化。
// 通过 isolateHome 把 HOME 与 USERPROFILE 一起重定向到临时目录，避免污染真实
// ~/.123go/config.json（Windows 上 os.UserHomeDir 读 USERPROFILE，只设 HOME 会照旧落到真实目录）。
// 经由 a.Handler() 的真实路由，确保 {name} 路径参数被正确解析。
func TestProfilesUpsertDelete(t *testing.T) {
	isolateHome(t)
	a := &App{cfg: &config.Config{}, clip: NewClipboard()}
	h := a.Handler()

	do := func(method, target string, body []byte) *httptest.ResponseRecorder {
		var r *http.Request
		if body != nil {
			r = httptest.NewRequest(method, target, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	type listResp struct {
		Profiles []config.Profile `json:"profiles"`
	}
	var lr listResp

	// 初始为空
	if rec := do(http.MethodGet, "/api/profiles", nil); rec.Code != http.StatusOK {
		t.Fatalf("list 状态码 %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	} else if len(lr.Profiles) != 0 {
		t.Fatalf("初始 profiles 应为空，实际 %d", len(lr.Profiles))
	}

	// upsert 第一个
	p1 := config.Profile{Name: "web1", Host: "10.0.0.1", Port: 22, User: "root", AuthType: "password", Password: "secret"}
	b1, _ := json.Marshal(p1)
	if rec := do(http.MethodPost, "/api/profiles", b1); rec.Code != http.StatusOK {
		t.Fatalf("upsert 状态码 %d: %s", rec.Code, rec.Body.String())
	}

	// upsert 第二个
	p2 := config.Profile{Name: "db1", Host: "10.0.0.2", Port: 22, User: "admin", AuthType: "key", PrivateKey: "KEY"}
	b2, _ := json.Marshal(p2)
	if rec := do(http.MethodPost, "/api/profiles", b2); rec.Code != http.StatusOK {
		t.Fatalf("upsert2 状态码 %d", rec.Code)
	}

	// 覆盖 web1（同 name 应更新而非新增）
	p1.Port = 2222
	b1, _ = json.Marshal(p1)
	if rec := do(http.MethodPost, "/api/profiles", b1); rec.Code != http.StatusOK {
		t.Fatalf("upsert-覆盖 状态码 %d", rec.Code)
	}

	// list 应只有 2 条，且 web1 端口已更新
	if rec := do(http.MethodGet, "/api/profiles", nil); rec.Code != http.StatusOK {
		t.Fatalf("list2 状态码 %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	} else if len(lr.Profiles) != 2 {
		t.Fatalf("期望 2 条，实际 %d: %+v", len(lr.Profiles), lr.Profiles)
	}
	foundWeb1 := false
	for _, p := range lr.Profiles {
		if p.Name == "web1" && p.Port == 2222 {
			foundWeb1 = true
		}
	}
	if !foundWeb1 {
		t.Fatalf("web1 覆盖更新未生效: %+v", lr.Profiles)
	}

	// 删除 web1
	if rec := do(http.MethodDelete, "/api/profiles/web1", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/profiles", nil); rec.Code != http.StatusOK {
		t.Fatalf("list3 状态码 %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	} else if len(lr.Profiles) != 1 || lr.Profiles[0].Name != "db1" {
		t.Fatalf("删除后期望仅剩 db1，实际 %+v", lr.Profiles)
	}

	// 删除不存在 → 404
	if rec := do(http.MethodDelete, "/api/profiles/nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("删除不存在应 404，实际 %d", rec.Code)
	}
}

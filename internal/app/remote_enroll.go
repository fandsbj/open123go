// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"open123go/internal/config"
	"open123go/internal/netx"
	"open123go/internal/rdcli/signal"
)

// 用「设备凭据」激活本机：向信令服务换一份可单独吊销的凭据并落盘。
//
// 两条激活路径（详见 docs/远程协助使用说明.md §注册模型）：
//  1. 自助注册（推荐）：本机已配置共享口令（rdcli.auth），用它在首次使用时自助换取凭据，
//     管理员只需把共享口令分发一次，无需为每台机器签发一次性注册码、也无需重启服务；
//  2. 注册码注册：open 模式下无共享口令，用管理员签发的一次性注册码激活。
//
// 为什么由 Go 侧转发而不是前端直接打信令服务：
//  1. 信令地址可能带路径前缀、可能只有内网可达，由后端统一用它已有的配置与超时策略；
//  2. 凭据是"长期有效的凭证"，不该在浏览器上下文里流转（虽然本地页面风险低，
//     但没必要多一条暴露路径）；
//  3. 落盘加密由 Go 侧统一走 internal/secret，前端碰不到明文存储细节。
//
// 这个设计取代了原先"把同一串口令手抄到三处"与"每台机器都要找管理员要一次性码"两种麻烦：
// 共享口令是管理员分发的唯一密钥，客户端自己生成设备 ID、用它自助拿凭据。

// handleRemoteEnroll POST /api/remote/enroll
//
//	请求 A（自助注册，推荐）：{"self":true}
//	        有共享口令时，用共享口令自助换取本机设备凭据，无需注册码。
//	请求 B（注册码注册，open 模式）：{"code":"ABCD-EFGH-IJKL-MNPQ"}
//	        无共享口令、服务端为 open 模式时，用管理员签发的一次性注册码激活。
//
//	响应：{"ok":true,"auth_source":"device","credential_id":"…","device_id":"…"}
//
// 失败一律返回 400/502 + 可操作文案（口令不对、服务端没开注册、信令不可达三种分开）。
func (a *App) handleRemoteEnroll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
		Self bool   `json:"self"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	code := strings.TrimSpace(body.Code)

	a.profilesMu.Lock()
	base := strings.TrimRight(strings.TrimSpace(a.cfg.Rdcli.SignalURL), "/")
	auth := strings.TrimSpace(a.cfg.Rdcli.Auth)
	haveToken := strings.TrimSpace(a.cfg.Rdcli.AuthToken) != ""
	a.profilesMu.Unlock()
	if base == "" {
		httpError(w, http.StatusBadRequest, "未配置信令地址（rdcli.signal_url），无法激活")
		return
	}

	// 已持有设备凭据且非强制重注册：避免重复激活白白消耗注册码 / 重新签发凭据。
	if haveToken && !body.Self {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"auth_source": a.rdcliAuthSource(),
			"device_id":   a.cfg.Rdcli.DeviceID,
			"hint":        "本机已持有设备凭据，无需重复激活。",
		})
		return
	}

	// 自助注册：明确点了 self，或「没填注册码但已配置共享口令」→ 用共享口令自助换取凭据。
	if body.Self || (code == "" && auth != "") {
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		if err := a.ensureEnrolled(ctx); err != nil {
			status, msg, hint := enrollError(err)
			writeJSON(w, status, map[string]any{"ok": false, "error": msg, "hint": hint})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"auth_source": a.rdcliAuthSource(),
			"device_id":   a.cfg.Rdcli.DeviceID,
			"hint":        "已用共享口令自助注册本机设备凭据，下次开始共享或连接时生效。",
		})
		return
	}

	// 旧路径：用一次性注册码激活（open 模式 / 没有共享口令时）。
	if code == "" {
		httpError(w, http.StatusBadRequest,
			"请填写注册码（服务端日志里那串 ABCD-EFGH-IJKL-MNPQ）；或先在「共享口令」填入与 123go-relay -auth 相同的口令后保存，即可免注册码自助注册")
		return
	}

	deviceID := a.ensureDeviceID()
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	// 激活请求本身用**当前已有**凭据做 Authorization（服务端 /api/enroll 不校验，
	// 带上无害）；注册码走请求体。
	cli := signal.NewClient(base, a.rdcliCredential())
	cli.HTTP = netx.NewClient(10 * time.Second)
	res, err := cli.Enroll(ctx, code, deviceID, a.deviceLabel())
	if err != nil {
		status, msg, hint := enrollError(err)
		writeJSON(w, status, map[string]any{"ok": false, "error": msg, "hint": hint})
		return
	}

	a.profilesMu.Lock()
	a.cfg.Rdcli.AuthToken = res.Credential
	a.cfg.Rdcli.DeviceID = deviceID
	saveErr := a.cfg.Save()
	a.profilesMu.Unlock()
	if saveErr != nil {
		// 凭据换到了但存不下来：必须明说，否则用户重启后莫名又要激活，
		// 而服务端那边注册码已经作废、无法重试。
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":    false,
			"error": "凭据已签发但保存失败: " + saveErr.Error(),
			"hint":  "检查配置目录是否可写（" + config.Path() + "）；本机下次启动会自动重新注册。",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"auth_source":   a.rdcliAuthSource(),
		"credential_id": res.CredentialID,
		"device_id":     deviceID,
		"hint":          "已保存设备凭据，下次开始共享或连接时生效。",
	})
}

// ErrNeedSharedPassword 本机既没有设备凭据、也没配共享口令，且未登录账户（无法用账户令牌），
// 而服务端要求鉴权。仅出现在「未对接账户服务端」的旧式手动部署里——正常账户集成场景下，
// 登录门禁会拦住未登录用户、登录后又能自动用账户令牌，因此该错误不会触发。
// 前端据此提示用户去「⚙ 中继设置」填共享口令或用注册码激活，而不是弹出口令输入框（那样既不
// 安全也不合理：账户本就是 HTTPS 申请的，凭据应由账户体系自动下发）。
var ErrNeedSharedPassword = errors.New("服务端要求鉴权，但本机尚未配置任何凭据：请在「远程协助 → ⚙ 中继设置」里填入与 123go-relay -auth 相同的共享口令后保存，或用管理员签发的一次性注册码激活（登录 123go 账户后本提示不会再出现）")

// ensureEnrolled 确保本机已持有可用的设备凭据。
//
// 优先级（详见 docs/远程协助使用说明.md §注册模型）：
//  1. 已有设备凭据（AuthToken）→ 直接可用；
//  2. 已登录账户 → 用账户令牌（JWT，HTTPS 签发）直接鉴权，无需手抄共享口令；
//  3. 服务端不要求鉴权（open 模式）→ 无需凭据，直接放行；
//  4. 已配置共享口令 → 用共享口令自助换取一份本机设备凭据（"每个客户端自己生成 ID 拿凭据"）；
//  5. 都没有 → 报错，提示去「⚙ 中继设置」配置共享口令或用注册码。
//
// 关键修正（对应「两套鉴权打通」的落地）：旧实现只用本机手抄的共享口令（rdcli.auth）去探活与注册，
// 一旦该口令为空（账户集成部署下 relay 用 require_account + jwt_secret、根本不设 -auth），
// 已登录用户也会被误报「未配置共享口令」。现改为统一走 rdcliCredential()（账户 JWT 优先），
// 登录后凭据自动就绪——账户中心注册/登录一次，远程协助的信令与中继凭据自动到位。
func (a *App) ensureEnrolled(ctx context.Context) error {
	a.profilesMu.Lock()
	token := strings.TrimSpace(a.cfg.Rdcli.AuthToken)
	base := strings.TrimRight(a.cfg.Rdcli.SignalURL, "/")
	a.profilesMu.Unlock()
	if token != "" {
		return nil
	}
	if base == "" {
		return errors.New("未配置信令地址（rdcli.signal_url），无法注册")
	}

	// 实际用于鉴权的凭据：账户 JWT（登录后由 123go-server 签发）优先，其次设备凭据，最后共享口令。
	// 登录账户后这一段即可自动取用——账户令牌由 HTTPS 登录签发，无需（也不应）让用户手抄共享口令。
	cred := a.rdcliCredential()
	if cred == "" {
		return ErrNeedSharedPassword
	}

	// 探活：若本凭据已被服务端接受（open 模式放行，或凭据有效），直接放行，无需再注册。
	// 登录账户后本机已持有账户令牌，探活即通过，彻底避免「未配置共享口令」这类因未手抄口令而生的报错。
	probe := signal.NewClient(base, cred)
	probe.HTTP = netx.NewClient(5 * time.Second)
	if _, verr := probe.Verify(ctx); verr == nil {
		return nil
	}

	// 否则（both/shared 模式下需要把口令换成可吊销的设备凭据）：用当前凭据自助换取一份本机设备凭据，
	// 后续会话改用设备凭据，即便账户令牌过期也不影响已激活设备。
	deviceID := a.ensureDeviceID()
	cli := signal.NewClient(base, cred)
	cli.HTTP = netx.NewClient(10 * time.Second)
	res, err := cli.SelfEnroll(ctx, deviceID, a.deviceLabel())
	if err != nil {
		return fmt.Errorf("自助注册失败: %w", err)
	}

	a.profilesMu.Lock()
	a.cfg.Rdcli.AuthToken = res.Credential
	a.cfg.Rdcli.DeviceID = deviceID
	saveErr := a.cfg.Save()
	a.profilesMu.Unlock()
	if saveErr != nil {
		// 凭据换到了但存不下来：必须明说。下次启动 ensureEnrolled 会再次自助注册（幂等覆盖）。
		return fmt.Errorf("凭据已签发但保存失败: %w（请检查配置目录是否可写：%s；本机下次启动会自动重新注册）",
			saveErr, config.Path())
	}
	log.Printf("[rdcli] 已用账户令牌/共享口令自助注册本机设备凭据（ID %s）", res.CredentialID)
	return nil
}

// enrollError 把激活失败翻译成「状态码 + 错误 + 怎么做」。
//
// 三类失败的处置完全不同，不能都塞一句"激活失败"：
//   - 口令不对 / 注册码无效：去核对共享口令或取最新注册码；
//   - 服务端没开注册：启用凭据存储（state_file）或改用共享口令；
//   - 网络不可达：查地址/安全组，跟凭据无关。
func enrollError(err error) (int, string, string) {
	switch {
	case errors.Is(err, signal.ErrEnrollCodeInvalid):
		return http.StatusBadRequest,
			"注册码无效或已被使用",
			"注册码是一次性的：换过凭据就作废。请到服务端日志里取最新那串（或让管理员执行 sign-out/重签）。"
	case errors.Is(err, signal.ErrEnrollDisabled):
		return http.StatusBadRequest,
			"该服务端未启用注册（state_file 为 none）",
			"两种办法：① 让管理员在服务端配置里启用凭据存储（state_file 指向一个文件）后重启；" +
				"② 继续用「共享口令」——填与服务端 -auth 相同的口令，即可自助注册。"
	case errors.Is(err, signal.ErrAuthMismatch):
		return http.StatusBadRequest,
			"共享口令不正确或未携带",
			"自助注册需要「共享口令」与服务端 123go-relay -auth 完全相同；请核对后重新保存。"
	default:
		return http.StatusBadGateway,
			"无法连接信令服务: " + err.Error(),
			"核对信令地址与端口、服务端是否已启动、安全组/防火墙是否放行；" +
				"若走 nginx 路径前缀反代，确认前缀与 location 完全一致。"
	}
}
